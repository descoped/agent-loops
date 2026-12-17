package agentloops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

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
func ClaimRun(ctx context.Context, store StateStore, key, runID string, ttl time.Duration, now func() time.Time) (Claim, error) {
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
	ver, err := store.Save(ctx, Document{Key: stateKey, Content: raw})
	if err == nil {
		return Claim{Key: stateKey, RunID: runID, Version: ver, ExpiresAt: expiresAt}, nil
	}
	if !errors.Is(err, ErrVersionConflict) {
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
	ver, err = store.Save(ctx, Document{Key: stateKey, Content: raw, Version: existingDoc.Version})
	if err != nil {
		if errors.Is(err, ErrVersionConflict) {
			return Claim{}, ErrClaimed
		}
		return Claim{}, err
	}
	return Claim{Key: stateKey, RunID: runID, Version: ver, ExpiresAt: expiresAt}, nil
}
