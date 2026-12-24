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

func TestReleasedClaimCanBeRetriedAndCompletedClaimCannot(t *testing.T) {
	st := store.NewMemoryStateStore()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	c1, err := lifecycle.ClaimRun(context.Background(), st, "job", "run-1", time.Hour, clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.ClaimRun(context.Background(), st, "job", "run-2", time.Hour, clock); !errors.Is(err, lifecycle.ErrClaimed) || errors.Is(err, lifecycle.ErrCompleted) {
		t.Fatalf("claim held by another run: got %v, want ErrClaimed and not ErrCompleted", err)
	}
	// An interrupted run has a cancelled context and must still release its claim.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := lifecycle.ReleaseRun(cancelled, st, c1); err != nil {
		t.Fatalf("ReleaseRun: %v", err)
	}
	c2, err := lifecycle.ClaimRun(context.Background(), st, "job", "run-2", time.Hour, clock)
	if err != nil {
		t.Fatalf("retry after release: %v", err)
	}
	// run-1 no longer holds the key and cannot end run-2's claim.
	if err := lifecycle.CompleteRun(context.Background(), st, c1); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("CompleteRun with a lost claim: got %v, want ErrVersionConflict", err)
	}
	if err := lifecycle.CompleteRun(context.Background(), st, c2); err != nil {
		t.Fatalf("CompleteRun: %v", err)
	}
	now = now.Add(48 * time.Hour)
	if _, err := lifecycle.ClaimRun(context.Background(), st, "job", "run-3", time.Hour, clock); !errors.Is(err, lifecycle.ErrCompleted) || !errors.Is(err, lifecycle.ErrClaimed) {
		t.Fatalf("completed key after its ttl: got %v, want ErrCompleted", err)
	}
	if err := lifecycle.ReleaseRun(context.Background(), st, lifecycle.Claim{}); err == nil {
		t.Fatal("expected an error for a claim that ClaimRun did not return")
	}
}

// lossyStore reports every Save as failed. With commit set, the save took effect and only the response was lost.
type lossyStore struct {
	agentloops.StateStore
	commit bool
}

func (s lossyStore) Save(ctx context.Context, doc agentloops.Document) (string, error) {
	if s.commit {
		if _, err := s.StateStore.Save(ctx, doc); err != nil {
			return "", err
		}
	}
	return "", errors.New("connection reset")
}

func TestClaimSurvivesLostSaveResponse(t *testing.T) {
	ctx, st := context.Background(), store.NewMemoryStateStore()
	if _, err := lifecycle.ClaimRun(ctx, lossyStore{st, false}, "job", "run-1", time.Hour, nil); err == nil {
		t.Fatal("a claim that was not saved must fail")
	}
	claim, err := lifecycle.ClaimRun(ctx, lossyStore{st, true}, "job", "run-1", time.Hour, nil)
	if err != nil {
		t.Fatalf("ClaimRun after a lost response: %v", err)
	}
	if err := lifecycle.CompleteRun(ctx, lossyStore{st, true}, claim); err != nil {
		t.Fatalf("CompleteRun after a lost response: %v", err)
	}
	if _, err := lifecycle.ClaimRun(ctx, st, "job", "run-2", time.Hour, nil); !errors.Is(err, lifecycle.ErrCompleted) {
		t.Fatalf("got %v, want ErrCompleted", err)
	}
}
