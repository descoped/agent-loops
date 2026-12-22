package lifecycle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	agentloops "github.com/descoped/agent-loops"
)

// ApprovalCheckpoint pins an artifact digest and state version across an
// asynchronous human approval boundary.
type ApprovalCheckpoint struct {
	RunID          string            `json:"run_id"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	ArtifactHash   string            `json:"artifact_hash"`
	StateKey       string            `json:"state_key"`
	StateVersion   string            `json:"state_version"`
	CreatedAt      time.Time         `json:"created_at"`
	ExpiresAt      time.Time         `json:"expires_at"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

// HashArtifact computes the SHA-256 hex digest of a serialized Artifact.
func HashArtifact(a agentloops.Artifact) string {
	raw, _ := json.Marshal(a)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// CheckResume verifies that cp has not expired, state has not drifted, and
// approvedArtifactHash matches cp.ArtifactHash.
func CheckResume(now time.Time, cp ApprovalCheckpoint, currentStateVersion, approvedArtifactHash string) error {
	if cp.ArtifactHash == "" || cp.StateVersion == "" {
		return errors.New("checkpoint missing artifact_hash or state_version")
	}
	if cp.ExpiresAt.IsZero() {
		return errors.New("checkpoint missing expires_at")
	}
	if !now.Before(cp.ExpiresAt) {
		return ErrCheckpointExpired
	}
	if currentStateVersion != cp.StateVersion {
		return ErrCheckpointDrift
	}
	if approvedArtifactHash != cp.ArtifactHash {
		return ErrArtifactMismatch
	}
	return nil
}
