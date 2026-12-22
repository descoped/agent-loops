package lifecycle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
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

// HashArtifact computes the SHA-256 hex digest of a serialized Artifact,
// also folding in any attached Artifact.Media blocks so approval checkpoints
// detect swapped visual or PDF attachments.
func HashArtifact(a agentloops.Artifact) string {
	raw, _ := json.Marshal(a)
	h := sha256.New()
	_, _ = h.Write(raw)
	for _, mb := range a.Media {
		_, _ = h.Write([]byte{0})
		var src llmclient.MediaSource
		switch m := mb.(type) {
		case llmclient.ImageBlock:
			_, _ = h.Write([]byte("image:"))
			src = m.Source
		case llmclient.DocumentBlock:
			_, _ = h.Write([]byte("document:"))
			if m.Filename != nil {
				_, _ = h.Write([]byte(*m.Filename))
			}
			_, _ = h.Write([]byte(":"))
			src = m.Source
		}
		switch s := src.(type) {
		case llmclient.Base64Source:
			_, _ = h.Write([]byte("b64:" + s.MediaType + ":" + s.Data))
		case llmclient.URLSource:
			_, _ = h.Write([]byte("url:" + s.URL))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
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
