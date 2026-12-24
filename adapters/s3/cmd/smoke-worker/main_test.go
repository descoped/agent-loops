package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	agentloops "github.com/descoped/agent-loops"
)

// memS3 is an in-memory client that supports create-only writes.
type memS3 struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (m *memS3) GetObject(_ context.Context, in *awss3.GetObjectInput, _ ...func(*awss3.Options)) (*awss3.GetObjectOutput, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objs[aws.ToString(in.Key)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey"}
	}
	return &awss3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data)), ETag: aws.String(strconv.Itoa(len(data)))}, nil
}

func (m *memS3) PutObject(_ context.Context, in *awss3.PutObjectInput, _ ...func(*awss3.Options)) (*awss3.PutObjectOutput, error) {
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := aws.ToString(in.Key)
	if _, exists := m.objs[key]; exists && aws.ToString(in.IfNoneMatch) == "*" {
		return nil, &smithy.GenericAPIError{Code: "PreconditionFailed"}
	}
	m.objs[key] = data
	return &awss3.PutObjectOutput{ETag: aws.String(strconv.Itoa(len(data)))}, nil
}

func (m *memS3) ListObjectsV2(context.Context, *awss3.ListObjectsV2Input, ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error) {
	return nil, errors.New("not used by the worker")
}

func (m *memS3) count(prefix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for key := range m.objs {
		if strings.HasPrefix(key, prefix) {
			n++
		}
	}
	return n
}

func newTestWorker(t *testing.T) (*memS3, *worker) {
	t.Helper()
	m := &memS3{objs: map[string][]byte{}}
	w, err := newWorker(m, "bucket", "smoke")
	if err != nil {
		t.Fatalf("newWorker: %v", err)
	}
	return m, w
}

func TestCompletedRunWritesToS3AndDuplicateShortCircuits(t *testing.T) {
	m, w := newTestWorker(t)
	out, err := w.handle(context.Background(), "run-1", event{RunKey: "key-1"})
	if err != nil || out.StopReason != agentloops.StopCompleted || out.Tokens != 54 {
		t.Fatalf("first run = %+v, err=%v", out, err)
	}
	for _, prefix := range []string{"smoke/state/", "smoke/facts/", "smoke/traces/"} {
		if m.count(prefix) != 1 {
			t.Errorf("expected 1 object under %s, got %d", prefix, m.count(prefix))
		}
	}
	dup, err := w.handle(context.Background(), "run-2", event{RunKey: "key-1"})
	if err != nil || dup.StopReason != agentloops.StopShortCircuited || dup.Tokens != 0 || !strings.Contains(dup.Detail, "completed") {
		t.Fatalf("duplicate = %+v, err=%v", dup, err)
	}
}

func TestKillSwitchStopsRun(t *testing.T) {
	m, w := newTestWorker(t)
	m.objs["smoke/control/KILLSWITCH"] = []byte("maintenance")
	out, err := w.handle(context.Background(), "run-1", event{RunKey: "key-1"})
	if err != nil || out.StopReason != agentloops.StopKillSwitched || out.Tokens != 0 {
		t.Fatalf("run = %+v, err=%v", out, err)
	}
	delete(m.objs, "smoke/control/KILLSWITCH")
	out, err = w.handle(context.Background(), "run-2", event{RunKey: "key-1"})
	if err != nil || out.StopReason != agentloops.StopCompleted {
		t.Fatalf("retry after the switch was cleared = %+v, err=%v", out, err)
	}
}

func TestInterruptDuringDelayFlushesTrace(t *testing.T) {
	m, w := newTestWorker(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	time.AfterFunc(50*time.Millisecond, func() { cancel(agentloops.ErrInterrupted) })
	out, err := w.handle(ctx, "run-1", event{RunKey: "key-1", Delay: agentloops.Duration(time.Minute)})
	if err != nil || out.StopReason != agentloops.StopInterrupted || out.StopReason.ExitCode() != 6 {
		t.Fatalf("run = %+v, err=%v", out, err)
	}
	if m.count("smoke/traces/") != 1 {
		t.Fatal("expected the trace to be flushed after the interrupt")
	}
	out, err = w.handle(context.Background(), "run-2", event{RunKey: "key-1"})
	if err != nil || out.StopReason != agentloops.StopCompleted {
		t.Fatalf("retry of the interrupted run = %+v, err=%v", out, err)
	}
}

func TestRunKeyIsRequired(t *testing.T) {
	_, w := newTestWorker(t)
	if _, err := w.handle(context.Background(), "run-1", event{}); err == nil {
		t.Fatal("expected an error without run_key")
	}
}

func TestIdleConnectionsAreNotReused(t *testing.T) {
	t.Setenv("AGENT_LOOPS_S3_BUCKET", "b")
	t.Setenv("AWS_REGION", "us-east-1")
	w, err := newWorkerFromEnv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hc, ok := w.client.(*awss3.Client).Options().HTTPClient.(*awshttp.BuildableClient)
	if !ok || hc.GetTransport().IdleConnTimeout != idleConnTimeout {
		t.Fatalf("the S3 client does not limit idle connections to %s", idleConnTimeout)
	}
}

// slowS3 becomes slow when the run is interrupted: trace writes hang until their timeout, and saves take 2.9 s.
type slowS3 struct {
	*memS3
	interrupted context.Context
}

func (s slowS3) PutObject(ctx context.Context, in *awss3.PutObjectInput, opts ...func(*awss3.Options)) (*awss3.PutObjectOutput, error) {
	if s.interrupted.Err() != nil {
		wait := 2900 * time.Millisecond
		if strings.Contains(aws.ToString(in.Key), "/traces/") {
			wait = time.Hour
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.memS3.PutObject(ctx, in, opts...)
}

func TestRunMayUseTheFullLambdaTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, w := newTestWorker(t)
		done := make(chan result, 1)
		go func() {
			out, err := w.handle(context.Background(), "run-1", event{RunKey: "key-1", Delay: agentloops.Duration(29 * time.Minute)})
			if err != nil {
				t.Errorf("long run: %v", err)
			}
			done <- out
		}()
		time.Sleep(28 * time.Minute)
		dup, err := w.handle(context.Background(), "run-2", event{RunKey: "key-1"})
		if err != nil || dup.StopReason != agentloops.StopShortCircuited {
			t.Errorf("second run during the long run = %+v, err=%v", dup, err)
		}
		if out := <-done; out.StopReason != agentloops.StopCompleted {
			t.Errorf("long run = %+v", out)
		}
	})
}

func TestInterruptedRunReleasesItsClaimBeforeTheLambdaDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &memS3{objs: map[string][]byte{}}
		deadline := time.Now().Add(time.Minute)
		ctx, cancel := context.WithDeadlineCause(context.Background(), deadline.Add(-shutdownMargin), agentloops.ErrInterrupted)
		defer cancel()
		w, err := newWorker(slowS3{m, ctx}, "bucket", "smoke")
		if err != nil {
			t.Fatal(err)
		}
		out, err := w.handle(ctx, "run-1", event{RunKey: "key-1", Delay: agentloops.Duration(time.Hour)})
		if err != nil || out.StopReason != agentloops.StopInterrupted {
			t.Fatalf("run = %+v, err=%v", out, err)
		}
		if left := time.Until(deadline); left <= 0 {
			t.Fatalf("the clean-up ended %s after the Lambda deadline", -left)
		} else {
			t.Logf("clean-up took %s, %s left", shutdownMargin-left, left)
		}
		if w, err = newWorker(m, "bucket", "smoke"); err != nil {
			t.Fatal(err)
		}
		if out, err = w.handle(context.Background(), "run-2", event{RunKey: "key-1"}); err != nil || out.StopReason != agentloops.StopCompleted {
			t.Fatalf("retry = %+v, err=%v", out, err)
		}
	})
}
