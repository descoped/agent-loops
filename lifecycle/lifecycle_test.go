package lifecycle_test

import (
	"context"
	"errors"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	"github.com/descoped/agent-loops/store"
	llmclient "github.com/descoped/llm-client/go"
)

func TestClaimRunAndCheckpoint(t *testing.T) {
	st := store.NewMemoryStateStore()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	c1, err := lifecycle.ClaimRun(context.Background(), st, "weekly-digest", "run-1", time.Minute, clock)
	if err != nil || c1.RunID != "run-1" {
		t.Fatalf("initial ClaimRun failed: %+v err=%v", c1, err)
	}
	if _, err := lifecycle.ClaimRun(context.Background(), st, "weekly-digest", "run-2", time.Minute, clock); !errors.Is(err, lifecycle.ErrClaimed) {
		t.Fatalf("expected ErrClaimed for active lease, got %v", err)
	}
	// Advance clock past TTL -> takeover succeeds.
	now = now.Add(2 * time.Minute)
	c2, err := lifecycle.ClaimRun(context.Background(), st, "weekly-digest", "run-2", time.Minute, clock)
	if err != nil || c2.RunID != "run-2" {
		t.Fatalf("expired takeover failed: %+v err=%v", c2, err)
	}

	art := agentloops.Artifact{Format: "markdown", Content: "# Digest", Citations: []string{"sha-1"}}
	h := lifecycle.HashArtifact(art)
	cp := lifecycle.ApprovalCheckpoint{
		RunID:        "run-2",
		ArtifactHash: h,
		StateKey:     "state.md",
		StateVersion: "v1",
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
	}
	if err := lifecycle.CheckResume(now.Add(10*time.Minute), cp, "v1", h); err != nil {
		t.Fatalf("CheckResume valid failed: %v", err)
	}
	if err := lifecycle.CheckResume(now.Add(2*time.Hour), cp, "v1", h); !errors.Is(err, lifecycle.ErrCheckpointExpired) {
		t.Fatalf("expected ErrCheckpointExpired, got %v", err)
	}
	if err := lifecycle.CheckResume(now.Add(10*time.Minute), cp, "v2", h); !errors.Is(err, lifecycle.ErrCheckpointDrift) {
		t.Fatalf("expected ErrCheckpointDrift, got %v", err)
	}
	if err := lifecycle.CheckResume(now.Add(10*time.Minute), cp, "v1", "wrong"); !errors.Is(err, lifecycle.ErrArtifactMismatch) {
		t.Fatalf("expected ErrArtifactMismatch, got %v", err)
	}
	cpNoExp := cp
	cpNoExp.ExpiresAt = time.Time{}
	if err := lifecycle.CheckResume(now, cpNoExp, "v1", h); err == nil {
		t.Fatal("expected error when checkpoint has zero ExpiresAt")
	}

	// Swapped Artifact.Media changes HashArtifact and fails CheckResume.
	artImg1 := art
	artImg1.Media = []llmclient.MediaBlock{llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: "AAAA"}}}
	artImg2 := art
	artImg2.Media = []llmclient.MediaBlock{llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: "image/png", Data: "BBBB"}}}
	h1, h2 := lifecycle.HashArtifact(artImg1), lifecycle.HashArtifact(artImg2)
	if h1 == h || h1 == h2 {
		t.Fatalf("HashArtifact must cover Artifact.Media: text=%s img1=%s img2=%s", h, h1, h2)
	}
	cpMedia := cp
	cpMedia.ArtifactHash = h1
	if err := lifecycle.CheckResume(now.Add(10*time.Minute), cpMedia, "v1", h2); !errors.Is(err, lifecycle.ErrArtifactMismatch) {
		t.Fatalf("expected ErrArtifactMismatch for swapped media, got %v", err)
	}
}
