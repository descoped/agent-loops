// Package lifecycle provides host-side run coordination primitives built on top
// of agentloops.StateStore and agentloops.Artifact: idempotent run claiming
// (ClaimRun, CompleteRun, ReleaseRun) and human-approval resume validation (ApprovalCheckpoint/CheckResume).
package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentloops "github.com/descoped/agent-loops"
)

var (
	// ErrClaimed is returned by ClaimRun when another run holds the key and may still be working on it.
	ErrClaimed = errors.New("run already claimed")
	// ErrCompleted is returned by ClaimRun when a run with the key has completed. It is also an ErrClaimed.
	ErrCompleted = fmt.Errorf("%w: completed", ErrClaimed)
	// ErrCheckpointExpired is returned by CheckResume after ApprovalCheckpoint.ExpiresAt.
	ErrCheckpointExpired = errors.New("approval checkpoint expired")
	// ErrCheckpointDrift is returned by CheckResume when state version changed since checkpointing.
	ErrCheckpointDrift = errors.New("state version drifted since checkpoint")
	// ErrArtifactMismatch is returned by CheckResume when the approved artifact hash does not match.
	ErrArtifactMismatch = errors.New("approved artifact hash mismatch")
)

// Claim records an acquired CAS lease over "runs/<key>" in a StateStore.
type Claim struct {
	Key       string
	RunID     string
	Version   string
	ExpiresAt time.Time
}

type claimPayload struct {
	RunID     string    `json:"run_id"`
	ExpiresAt time.Time `json:"expires_at"`
	Completed bool      `json:"completed,omitempty"`
}

const endClaimTimeout = 3 * time.Second

// ClaimRun atomically claims "runs/<key>" via StateStore CAS before any LLM work starts.
// It returns ErrCompleted when a run with the key has completed, and ErrClaimed when another run holds the key.
//
// Call CompleteRun or ReleaseRun at the end of the run. If the process is killed first, the claim blocks the key until
// it expires: set a ttl slightly above the maximum run duration, and do not treat ErrClaimed as completion.
func ClaimRun(ctx context.Context, store agentloops.StateStore, key, runID string, ttl time.Duration, now func() time.Time) (Claim, error) {
	key, runID = strings.TrimSpace(key), strings.TrimSpace(runID)
	if store == nil || key == "" || runID == "" || ttl <= 0 {
		return Claim{}, errors.New("claim requires store, key, run_id, and positive ttl")
	}
	if now == nil {
		now = time.Now
	}
	stateKey := "runs/" + key
	expiresAt := now().UTC().Add(ttl)
	raw, err := json.Marshal(claimPayload{RunID: runID, ExpiresAt: expiresAt})
	if err != nil {
		return Claim{}, fmt.Errorf("marshal claim: %w", err)
	}
	ver, err := saveClaim(ctx, store, agentloops.Document{Key: stateKey, Content: raw})
	if err == nil {
		return Claim{Key: stateKey, RunID: runID, Version: ver, ExpiresAt: expiresAt}, nil
	}
	if !errors.Is(err, agentloops.ErrVersionConflict) {
		return Claim{}, err
	}
	existingDoc, err := store.Load(ctx, stateKey)
	if err != nil {
		return Claim{}, err
	}
	var existing claimPayload
	if err := json.Unmarshal(existingDoc.Content, &existing); err != nil {
		return Claim{}, fmt.Errorf("decode claim %q: %w", stateKey, err)
	}
	if existing.Completed {
		return Claim{}, ErrCompleted
	}
	if now().UTC().Before(existing.ExpiresAt) {
		return Claim{}, ErrClaimed
	}
	ver, err = saveClaim(ctx, store, agentloops.Document{Key: stateKey, Content: raw, Version: existingDoc.Version})
	if err != nil {
		if errors.Is(err, agentloops.ErrVersionConflict) {
			return Claim{}, ErrClaimed
		}
		return Claim{}, err
	}
	return Claim{Key: stateKey, RunID: runID, Version: ver, ExpiresAt: expiresAt}, nil
}

// CompleteRun marks the claim's key as completed permanently: every later ClaimRun returns ErrCompleted. Call it after the
// run's results are saved. To run a completed key again, delete its document "runs/<key>" from the store.
func CompleteRun(ctx context.Context, store agentloops.StateStore, claim Claim) error {
	return endClaim(ctx, store, claim, claimPayload{RunID: claim.RunID, ExpiresAt: claim.ExpiresAt, Completed: true})
}

// ReleaseRun releases the claim, and a retry can claim the key immediately. Call it for an incomplete run: interrupted,
// halted by the kill switch, over budget or failed.
func ReleaseRun(ctx context.Context, store agentloops.StateStore, claim Claim) error {
	return endClaim(ctx, store, claim, claimPayload{RunID: claim.RunID})
}

// endClaim also works after ctx was cancelled, because an interrupted run must still release its claim. It returns
// ErrVersionConflict when the claim expired and another run took it over.
func endClaim(ctx context.Context, store agentloops.StateStore, claim Claim, payload claimPayload) error {
	if store == nil || claim.Key == "" || claim.Version == "" {
		return errors.New("ending a claim requires store and a claim from ClaimRun")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal claim: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endClaimTimeout)
	defer cancel()
	if _, err := saveClaim(ctx, store, agentloops.Document{Key: claim.Key, Content: raw, Version: claim.Version}); err != nil {
		return fmt.Errorf("end claim %q: %w", claim.Key, err)
	}
	return nil
}

// saveClaim saves doc. After an ambiguous error, such as a lost response, it loads the key: matching content, which
// includes the run ID, confirms the save.
func saveClaim(ctx context.Context, store agentloops.StateStore, doc agentloops.Document) (string, error) {
	ver, err := store.Save(ctx, doc)
	if err == nil || errors.Is(err, agentloops.ErrVersionConflict) {
		return ver, err
	}
	if saved, loadErr := store.Load(ctx, doc.Key); loadErr == nil && bytes.Equal(saved.Content, doc.Content) {
		return saved.Version, nil
	}
	return "", err
}
