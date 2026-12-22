//go:build integration

package s3

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
)

func newIntegrationClient(t *testing.T) (*awss3.Client, string, string) {
	t.Helper()

	bucket := strings.TrimSpace(os.Getenv("AGENT_LOOPS_S3_TEST_BUCKET"))
	if bucket == "" {
		t.Skip("set AGENT_LOOPS_S3_TEST_BUCKET to run live S3/R2 integration tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var loadOpts []func(*awsconfig.LoadOptions) error
	if region := strings.TrimSpace(os.Getenv("AGENT_LOOPS_S3_TEST_REGION")); region != "" {
		loadOpts = append(loadOpts, awsconfig.WithRegion(region))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		t.Fatalf("LoadDefaultConfig: %v", err)
	}

	endpoint := strings.TrimSpace(os.Getenv("AGENT_LOOPS_S3_TEST_ENDPOINT"))
	pathStyle := strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_LOOPS_S3_TEST_PATH_STYLE")), "true")

	client := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		// Strict single-attempt retries prevent a lost HTTP response on a succeeded
		// conditional PutObject from retrying into a false 412 conflict.
		o.RetryMaxAttempts = 1
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		if pathStyle {
			o.UsePathStyle = true
		}
	})

	basePrefix := strings.Trim(strings.TrimSpace(os.Getenv("AGENT_LOOPS_S3_TEST_PREFIX")), "/")
	if basePrefix == "" {
		basePrefix = "agent-loops-it"
	}
	prefix := basePrefix
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_LOOPS_S3_TEST_EXACT_PREFIX")), "true") {
		var nonce [6]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			t.Fatalf("rand.Read: %v", err)
		}
		prefix = basePrefix + "/" + hex.EncodeToString(nonce[:])
	}

	t.Cleanup(func() {
		cleanupPrefix(t, client, bucket, prefix)
	})
	return client, bucket, prefix
}

func cleanupPrefix(t *testing.T, client *awss3.Client, bucket, prefix string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var token *string
	for {
		out, err := client.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{
			Bucket:            aws.String(bucket),
			Prefix:            aws.String(prefix + "/"),
			ContinuationToken: token,
		})
		if err != nil {
			t.Logf("cleanup ListObjectsV2(%s/%s): %v", bucket, prefix, err)
			return
		}
		if len(out.Contents) > 0 {
			objs := make([]types.ObjectIdentifier, 0, len(out.Contents))
			for _, obj := range out.Contents {
				if obj.Key != nil {
					objs = append(objs, types.ObjectIdentifier{Key: obj.Key})
				}
			}
			_, delErr := client.DeleteObjects(ctx, &awss3.DeleteObjectsInput{
				Bucket: aws.String(bucket),
				Delete: &types.Delete{Objects: objs, Quiet: aws.Bool(true)},
			})
			if delErr != nil {
				for _, oi := range objs {
					_, _ = client.DeleteObject(ctx, &awss3.DeleteObjectInput{
						Bucket: aws.String(bucket),
						Key:    oi.Key,
					})
				}
			}
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			return
		}
		token = out.NextContinuationToken
	}
}

func TestIntegrationStateStoreClaimAndCheckpoint(t *testing.T) {
	client, bucket, prefix := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	st, err := NewStateStore(client, bucket, WithPrefix(prefix))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	// Missing key -> ErrNotFound.
	if _, err := st.Load(ctx, "missing/doc"); !errors.Is(err, agentloops.ErrNotFound) {
		t.Fatalf("Load missing = %v, want ErrNotFound", err)
	}

	// Create (Version == "") + duplicate create conflict + CAS update + stale conflict.
	v1, err := st.Save(ctx, agentloops.Document{Key: "cas/doc", Content: []byte(`{"step":1}`)})
	if err != nil || v1 == "" {
		t.Fatalf("Save create: ver=%q err=%v", v1, err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "cas/doc", Content: []byte(`{"step":0}`)}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("duplicate create = %v, want ErrVersionConflict", err)
	}
	doc, err := st.Load(ctx, "cas/doc")
	if err != nil || string(doc.Content) != `{"step":1}` || doc.Version != v1 {
		t.Fatalf("Load after create: doc=%+v err=%v", doc, err)
	}
	v2, err := st.Save(ctx, agentloops.Document{Key: "cas/doc", Content: []byte(`{"step":2}`), Version: v1})
	if err != nil || v2 == "" || v2 == v1 {
		t.Fatalf("CAS update: v2=%q v1=%q err=%v", v2, v1, err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "cas/doc", Content: []byte(`{"step":3}`), Version: v1}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("stale CAS update = %v, want ErrVersionConflict", err)
	}

	// Concurrent ClaimRun contention: 10 racers -> strictly 1 winner, 9 ErrClaimed.
	const racers = 10
	var wins, claimed atomic.Int32
	var wg sync.WaitGroup
	errCh := make(chan error, racers)
	for i := range racers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, cerr := lifecycle.ClaimRun(ctx, st, "concurrent-run", fmt.Sprintf("run-%d", id), 5*time.Minute, nil)
			switch {
			case cerr == nil:
				wins.Add(1)
			case errors.Is(cerr, lifecycle.ErrClaimed):
				claimed.Add(1)
			default:
				errCh <- cerr
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for cerr := range errCh {
		t.Fatalf("unexpected ClaimRun error: %v", cerr)
	}
	if wins.Load() != 1 || claimed.Load() != racers-1 {
		t.Fatalf("ClaimRun race: wins=%d claimed=%d, want 1 and %d", wins.Load(), claimed.Load(), racers-1)
	}

	// ApprovalCheckpoint + CheckResume (tamper detection + state drift).
	art := agentloops.Artifact{Format: "markdown", Content: "# Weekly Release Notes"}
	artHash := lifecycle.HashArtifact(art)
	cp := lifecycle.ApprovalCheckpoint{
		RunID:        "run-approval-1",
		ArtifactHash: artHash,
		StateKey:     "cas/doc",
		StateVersion: v2,
		CreatedAt:    time.Now().UTC(),
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}
	rawCP, _ := json.Marshal(cp)
	if _, err := st.Save(ctx, agentloops.Document{Key: "checkpoints/run-approval-1", Content: rawCP}); err != nil {
		t.Fatalf("Save checkpoint: %v", err)
	}
	loadedDoc, err := st.Load(ctx, "checkpoints/run-approval-1")
	if err != nil {
		t.Fatalf("Load checkpoint: %v", err)
	}
	var loadedCP lifecycle.ApprovalCheckpoint
	if err := json.Unmarshal(loadedDoc.Content, &loadedCP); err != nil {
		t.Fatalf("unmarshal checkpoint: %v", err)
	}
	if err := lifecycle.CheckResume(time.Now().UTC(), loadedCP, v2, artHash); err != nil {
		t.Fatalf("valid CheckResume: %v", err)
	}
	tamperedHash := lifecycle.HashArtifact(agentloops.Artifact{Format: "markdown", Content: "# Tampered"})
	if err := lifecycle.CheckResume(time.Now().UTC(), loadedCP, v2, tamperedHash); !errors.Is(err, lifecycle.ErrArtifactMismatch) {
		t.Fatalf("tampered CheckResume = %v, want ErrArtifactMismatch", err)
	}
	if err := lifecycle.CheckResume(time.Now().UTC(), loadedCP, v1, artHash); !errors.Is(err, lifecycle.ErrCheckpointDrift) {
		t.Fatalf("drifted state CheckResume = %v, want ErrCheckpointDrift", err)
	}
}

func TestIntegrationKillSwitchFactsAndTraceSink(t *testing.T) {
	client, bucket, prefix := newIntegrationClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. KillSwitch: absent sentinel -> running.
	ks, err := NewKillSwitch(client, bucket, DefaultKillSwitchKey, WithPrefix(prefix))
	if err != nil {
		t.Fatalf("NewKillSwitch: %v", err)
	}
	st, err := ks.Check(ctx)
	if err != nil || st.Halted {
		t.Fatalf("absent KillSwitch = (%+v, err=%v), want Halted=false", st, err)
	}

	sentinelKey := joinPrefix(prefix, DefaultKillSwitchKey)
	if strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_LOOPS_S3_TEST_SKIP_KILLSWITCH_WRITE")), "true") {
		// Restricted Agent IAM role verification: PutObject on sentinel MUST be denied with AccessDenied.
		_, putErr := client.PutObject(ctx, &awss3.PutObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(sentinelKey),
			Body:   bytes.NewReader([]byte("should be denied")),
		})
		if putErr == nil {
			t.Fatal("restricted agent role succeeded in writing control/KILLSWITCH; IAM policy is too permissive")
		}
		apiErr, ok := errors.AsType[smithy.APIError](putErr)
		if !ok || apiErr.ErrorCode() != "AccessDenied" {
			t.Fatalf("restricted agent PutObject error = %v, want smithy APIError with code AccessDenied", putErr)
		}
	} else {
		_, err := client.PutObject(ctx, &awss3.PutObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(sentinelKey),
			Body:   bytes.NewReader([]byte("maintenance pause")),
		})
		if err != nil {
			t.Fatalf("PutObject killswitch: %v", err)
		}
		st, err = ks.Check(ctx)
		if err != nil || !st.Halted || st.Reason != "maintenance pause" {
			t.Fatalf("active KillSwitch = (%+v, err=%v), want Halted=true Reason=%q", st, err, "maintenance pause")
		}
		_, err = client.DeleteObject(ctx, &awss3.DeleteObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(sentinelKey),
		})
		if err != nil {
			t.Fatalf("DeleteObject killswitch: %v", err)
		}
		st, err = ks.Check(ctx)
		if err != nil || st.Halted {
			t.Fatalf("cleared KillSwitch = (%+v, err=%v), want Halted=false", st, err)
		}
	}

	// 2. FactStore: sharded append + Query ordering.
	fs, err := NewFactStore(client, bucket, WithPrefix(prefix))
	if err != nil {
		t.Fatalf("NewFactStore: %v", err)
	}
	baseTime := time.Now().UTC().Truncate(time.Second)
	for i := range 3 {
		err := fs.Append(ctx, agentloops.Fact{
			ID:         fmt.Sprintf("fact-%d", i+1),
			Subject:    "repo-a",
			Predicate:  "finding",
			Object:     fmt.Sprintf("finding %d", i+1),
			Source:     "integration",
			ObservedAt: baseTime.Add(time.Duration(i) * time.Second),
		})
		if err != nil {
			t.Fatalf("FactStore.Append(%d): %v", i+1, err)
		}
	}
	facts, err := fs.Query(ctx, agentloops.FactQuery{Subject: "repo-a"})
	if err != nil {
		t.Fatalf("FactStore.Query: %v", err)
	}
	if len(facts) != 3 {
		t.Fatalf("FactStore.Query returned %d facts, want 3", len(facts))
	}

	// 3. TraceSink: multi-segment flush + Close + JSONL read-back.
	sink, err := NewTraceSink(client, bucket, "run-trace-1", WithPrefix(prefix), WithSegmentEvents(2))
	if err != nil {
		t.Fatalf("NewTraceSink: %v", err)
	}
	for i := range 3 {
		if err := sink.Emit(ctx, agentloops.TraceEvent{
			RunID:     "run-trace-1",
			TurnIndex: i,
			Kind:      agentloops.TraceTurnEnd,
			Timestamp: baseTime.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("TraceSink.Emit(%d): %v", i, err)
		}
	}
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("TraceSink.Close: %v", err)
	}

	listed, err := client.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(joinPrefix(prefix, "traces/")),
	})
	if err != nil {
		t.Fatalf("ListObjectsV2 traces: %v", err)
	}
	var traceKeys []string
	for _, obj := range listed.Contents {
		k := aws.ToString(obj.Key)
		if strings.Contains(k, "/run-trace-1/") {
			traceKeys = append(traceKeys, k)
		}
	}
	if len(traceKeys) < 2 {
		t.Fatalf("expected >= 2 flushed trace segments for run-trace-1, got %d (%v)", len(traceKeys), traceKeys)
	}

	totalEvents := 0
	for _, key := range traceKeys {
		getOut, err := client.GetObject(ctx, &awss3.GetObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(key),
		})
		if err != nil {
			t.Fatalf("GetObject trace segment %s: %v", key, err)
		}
		raw, readErr := io.ReadAll(getOut.Body)
		_ = getOut.Body.Close()
		if readErr != nil {
			t.Fatalf("ReadAll trace segment: %v", readErr)
		}
		sc := bufio.NewScanner(bytes.NewReader(raw))
		for sc.Scan() {
			var ev agentloops.TraceEvent
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				t.Fatalf("unmarshal trace event: %v", err)
			}
			totalEvents++
		}
	}
	if totalEvents != 3 {
		t.Fatalf("decoded %d trace events across segments, want 3", totalEvents)
	}
}
