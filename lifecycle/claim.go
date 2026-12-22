// Package lifecycle provides host-side run coordination primitives built on top
// of agentloops.StateStore and agentloops.Artifact: idempotent run claiming
// (ClaimRun) and human-approval resume validation (ApprovalCheckpoint/CheckResume).
package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentloops "github.com/descoped/agent-loops"
)

var (
	// ErrClaimed is returned by ClaimRun when another active lease holds the key.
	ErrClaimed = errors.New("run already claimed")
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
}

// ClaimRun atomically claims "runs/<key>" via StateStore CAS before any LLM work starts.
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
	ver, err := store.Save(ctx, agentloops.Document{Key: stateKey, Content: raw})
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
	if now().UTC().Before(existing.ExpiresAt) {
		return Claim{}, ErrClaimed
	}
	ver, err = store.Save(ctx, agentloops.Document{Key: stateKey, Content: raw, Version: existingDoc.Version})
	if err != nil {
		if errors.Is(err, agentloops.ErrVersionConflict) {
			return Claim{}, ErrClaimed
		}
		return Claim{}, err
	}
	return Claim{Key: stateKey, RunID: runID, Version: ver, ExpiresAt: expiresAt}, nil
}
