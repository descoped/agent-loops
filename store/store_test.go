package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	"github.com/descoped/agent-loops/store"
)

func TestMemoryStateStore(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStateStore()

	if _, err := st.Load(ctx, "missing"); !errors.Is(err, agentloops.ErrNotFound) {
		t.Fatalf("Load missing got %v, want ErrNotFound", err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "  ", Content: []byte("x")}); err == nil {
		t.Fatal("expected error for blank key")
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "k", Content: []byte("x"), Version: "stale"}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("Save with version on absent key got %v, want ErrVersionConflict", err)
	}

	input := []byte("hello world")
	v1, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: input})
	if err != nil || v1 == "" {
		t.Fatalf("initial Save failed: v1=%q err=%v", v1, err)
	}
	// Mutating caller slice must not mutate stored copy.
	input[0] = 'X'

	if _, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("dup")}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("duplicate create got %v, want ErrVersionConflict", err)
	}

	doc, err := st.Load(ctx, "doc/a")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if string(doc.Content) != "hello world" || doc.Version != v1 {
		t.Fatalf("unexpected doc: %+v", doc)
	}
	// Mutating loaded slice must not mutate stored copy.
	doc.Content[0] = 'Y'
	doc2, err := st.Load(ctx, "doc/a")
	if err != nil || string(doc2.Content) != "hello world" {
		t.Fatalf("Load defensive copy failed: %+v err=%v", doc2, err)
	}

	if _, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("v2"), Version: "wrong"}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("CAS mismatch got %v, want ErrVersionConflict", err)
	}
	v2, err := st.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("v2"), Version: v1})
	if err != nil || v2 == "" || v2 == v1 {
		t.Fatalf("CAS update failed: v2=%q v1=%q err=%v", v2, v1, err)
	}

	// Deterministic version for identical content.
	st2 := store.NewMemoryStateStore()
	v2Other, err := st2.Save(ctx, agentloops.Document{Key: "other", Content: []byte("v2")})
	if err != nil || v2Other != v2 {
		t.Fatalf("expected deterministic version %q, got %q err=%v", v2, v2Other, err)
	}

	// Cancelled context is respected.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.Load(cancelCtx, "doc/a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Load cancelled got %v", err)
	}
	if _, err := st.Save(cancelCtx, agentloops.Document{Key: "doc/b", Content: []byte("x")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Save cancelled got %v", err)
	}

	// Concurrent CAS increments under -race.
	if _, err := st.Save(ctx, agentloops.Document{Key: "counter", Content: []byte("0")}); err != nil {
		t.Fatalf("init counter: %v", err)
	}
	const workers = 8
	const perWorker = 25
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				for {
					cur, err := st.Load(ctx, "counter")
					if err != nil {
						t.Errorf("Load counter: %v", err)
						return
					}
					n, err := strconv.Atoi(string(cur.Content))
					if err != nil {
						t.Errorf("parse counter: %v", err)
						return
					}
					_, err = st.Save(ctx, agentloops.Document{
						Key:     "counter",
						Content: []byte(strconv.Itoa(n + 1)),
						Version: cur.Version,
					})
					if errors.Is(err, agentloops.ErrVersionConflict) {
						continue
					}
					if err != nil {
						t.Errorf("Save counter: %v", err)
						return
					}
					break
				}
			}
		}()
	}
	wg.Wait()
	finalDoc, err := st.Load(ctx, "counter")
	if err != nil || string(finalDoc.Content) != strconv.Itoa(workers*perWorker) {
		t.Fatalf("final counter got %q err=%v, want %d", finalDoc.Content, err, workers*perWorker)
	}
}

func TestMemoryFactStore(t *testing.T) {
	ctx := context.Background()
	fs := store.NewMemoryFactStore()

	meta := map[string]string{"env": "local"}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	f1 := agentloops.Fact{ID: "f1", Subject: "Ada", Predicate: "authored", Object: "notes", Source: "src-a", ObservedAt: now, Metadata: meta}
	f2 := agentloops.Fact{ID: "f2", Subject: "Ada", Predicate: "reviewed", Object: "spec", Source: "src-b", ObservedAt: now}
	f3 := agentloops.Fact{ID: "f3", Subject: "Grace", Predicate: "authored", Object: "compiler", Source: "src-a", ObservedAt: now}

	if err := fs.Append(ctx, f1, f2, f3); err != nil {
		t.Fatalf("Append: %v", err)
	}
	meta["env"] = "mutated"

	all, err := fs.Query(ctx, agentloops.FactQuery{})
	if err != nil || len(all) != 3 {
		t.Fatalf("Query all got %d err=%v", len(all), err)
	}
	if all[0].ID != "f1" || all[1].ID != "f2" || all[2].ID != "f3" {
		t.Fatalf("expected append order, got %+v", all)
	}
	if all[0].Metadata["env"] != "local" {
		t.Fatalf("Append defensive copy failed: %+v", all[0].Metadata)
	}
	all[0].Metadata["env"] = "mutated-again"
	check, err := fs.Query(ctx, agentloops.FactQuery{IDs: []string{"f1"}})
	if err != nil || len(check) != 1 || check[0].Metadata["env"] != "local" {
		t.Fatalf("Query defensive copy failed: %+v err=%v", check, err)
	}

	bySubj, err := fs.Query(ctx, agentloops.FactQuery{Subject: "Ada"})
	if err != nil || len(bySubj) != 2 {
		t.Fatalf("Query Subject got %+v err=%v", bySubj, err)
	}
	byPredSrc, err := fs.Query(ctx, agentloops.FactQuery{Predicate: "authored", Source: "src-a"})
	if err != nil || len(byPredSrc) != 2 || byPredSrc[0].ID != "f1" || byPredSrc[1].ID != "f3" {
		t.Fatalf("Query Predicate+Source got %+v err=%v", byPredSrc, err)
	}
	limited, err := fs.Query(ctx, agentloops.FactQuery{Source: "src-a", Limit: 1})
	if err != nil || len(limited) != 1 || limited[0].ID != "f1" {
		t.Fatalf("Query Limit got %+v err=%v", limited, err)
	}

	// Concurrent append & query under -race.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = fs.Append(ctx, agentloops.Fact{ID: fmt.Sprintf("c-%d", id), Subject: "worker"})
			_, _ = fs.Query(ctx, agentloops.FactQuery{Subject: "worker"})
		}(i)
	}
	wg.Wait()
	gotWorkers, err := fs.Query(ctx, agentloops.FactQuery{Subject: "worker"})
	if err != nil || len(gotWorkers) != 8 {
		t.Fatalf("concurrent workers got %d err=%v", len(gotWorkers), err)
	}
}

func TestMemoryKillSwitchAndTraceSink(t *testing.T) {
	ctx := context.Background()
	ks := store.NewMemoryKillSwitch()

	st, err := ks.Check(ctx)
	if err != nil || st.Halted {
		t.Fatalf("initial Check got %+v err=%v", st, err)
	}
	ks.Set(true, "operator halt")
	st, err = ks.Check(ctx)
	if err != nil || !st.Halted || st.Reason != "operator halt" {
		t.Fatalf("halted Check got %+v err=%v", st, err)
	}
	boom := errors.New("backend unreachable")
	ks.SetError(boom)
	if _, err := ks.Check(ctx); !errors.Is(err, boom) {
		t.Fatalf("SetError Check got %v, want %v", err, boom)
	}
	ks.Set(false, "")
	st, err = ks.Check(ctx)
	if err != nil || st.Halted {
		t.Fatalf("reset Check got %+v err=%v", st, err)
	}

	sink := store.NewMemoryTraceSink()
	if sink.Closed() {
		t.Fatal("new sink must not be closed")
	}
	usage := &agentloops.Usage{InputTokens: 10, OutputTokens: 5}
	nestedMap := map[string]any{"inner": "orig"}
	nestedSlice := []any{"a", "b"}
	details := map[string]any{"k": "v", "nested": nestedMap, "items": nestedSlice}
	ev := agentloops.TraceEvent{
		RunID:     "run-1",
		Kind:      agentloops.TraceRunStart,
		Timestamp: time.Now().UTC(),
		Usage:     usage,
		Details:   details,
	}
	if err := sink.Emit(ctx, ev); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	usage.InputTokens = 999
	details["k"] = "mutated"
	nestedMap["inner"] = "mutated"
	nestedSlice[0] = "mutated"

	events := sink.Events()
	if len(events) != 1 || events[0].Usage.InputTokens != 10 || events[0].Details["k"] != "v" {
		t.Fatalf("TraceEvent defensive copy failed: %+v", events)
	}
	gotNested, ok := events[0].Details["nested"].(map[string]any)
	if !ok || gotNested["inner"] != "orig" {
		t.Fatalf("TraceEvent nested map deep copy failed: %+v", events[0].Details["nested"])
	}
	gotSlice, ok := events[0].Details["items"].([]any)
	if !ok || len(gotSlice) != 2 || gotSlice[0] != "a" {
		t.Fatalf("TraceEvent nested slice deep copy failed: %+v", events[0].Details["items"])
	}
	events[0].Details["k"] = "mutated-2"
	gotNested["inner"] = "mutated-2"
	gotSlice[0] = "mutated-2"
	fresh := sink.Events()[0]
	if fresh.Details["k"] != "v" ||
		fresh.Details["nested"].(map[string]any)["inner"] != "orig" ||
		fresh.Details["items"].([]any)[0] != "a" {
		t.Fatalf("Events() deep copy failed: %+v", fresh.Details)
	}

	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !sink.Closed() {
		t.Fatal("expected Closed() == true")
	}
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("repeat Close should be idempotent: %v", err)
	}
	if err := sink.Emit(ctx, ev); !errors.Is(err, store.ErrSinkClosed) {
		t.Fatalf("Emit after Close got %v, want ErrSinkClosed", err)
	}
}

func TestFSStateStoreCASValidationAndStaleLock(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	st, err := store.NewFSStateStore(root, store.WithLockTimeout(300*time.Millisecond), store.WithStaleLockTTL(50*time.Millisecond))
	if err != nil {
		t.Fatalf("NewFSStateStore: %v", err)
	}

	if _, err := st.Load(ctx, "runs/missing.json"); !errors.Is(err, agentloops.ErrNotFound) {
		t.Fatalf("Load absent got %v, want ErrNotFound", err)
	}

	// Key validation must reject traversal, absolute paths, NUL bytes, leading/trailing slashes,
	// whitespace-only keys, and reserved .lock / .tmp- segments.
	badKeys := []string{
		"",
		"   ",
		"\t\n",
		"/etc/passwd",
		"../escape",
		"a/../b",
		"a/./b",
		".",
		"..",
		"a//b",
		"leading/",
		"/leading",
		"state.lock",
		"runs/id.lock",
		"a.lock/b",
		".tmp-123",
		"runs/.tmp-abc/state",
		"a\x00b",
		`a\b`,
	}
	for _, k := range badKeys {
		if _, err := st.Save(ctx, agentloops.Document{Key: k, Content: []byte("x")}); err == nil {
			t.Errorf("Save(%q) expected error, got nil", k)
		}
		if _, err := st.Load(ctx, k); err == nil {
			t.Errorf("Load(%q) expected error, got nil", k)
		}
	}

	// Create, duplicate-create conflict, CAS mismatch, CAS update.
	v1, err := st.Save(ctx, agentloops.Document{Key: "runs/job-1/state.json", Content: []byte(`{"step":1}`)})
	if err != nil || v1 == "" {
		t.Fatalf("Save create: v1=%q err=%v", v1, err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "runs/job-1/state.json", Content: []byte(`{"step":2}`)}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("duplicate create got %v, want ErrVersionConflict", err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "runs/job-1/state.json", Content: []byte(`{"step":2}`), Version: "wrong"}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("CAS mismatch got %v, want ErrVersionConflict", err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "runs/nonexistent.json", Content: []byte("x"), Version: v1}); !errors.Is(err, agentloops.ErrVersionConflict) {
		t.Fatalf("CAS on absent key got %v, want ErrVersionConflict", err)
	}

	v2, err := st.Save(ctx, agentloops.Document{Key: "runs/job-1/state.json", Content: []byte(`{"step":2}`), Version: v1})
	if err != nil || v2 == v1 {
		t.Fatalf("CAS update failed: v2=%q v1=%q err=%v", v2, v1, err)
	}
	doc, err := st.Load(ctx, "runs/job-1/state.json")
	if err != nil || string(doc.Content) != `{"step":2}` || doc.Version != v2 {
		t.Fatalf("Load after update: %+v err=%v", doc, err)
	}

	// Ensure no lock or temp files remain.
	entries, err := os.ReadDir(filepath.Join(root, "runs", "job-1"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Fatalf("unexpected leftover files in state dir: %v", entries)
	}

	// Symlink escape inside root is rejected (both file and parent directory symlinks).
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(root, "linkdir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if _, err := st.Load(ctx, "link.txt"); err == nil {
		t.Fatal("expected symlink Load to fail")
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "link.txt", Content: []byte("overwrite")}); err == nil {
		t.Fatal("expected symlink Save to fail")
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "linkdir/nested/escape.txt", Content: []byte("escape")}); err == nil {
		t.Fatal("expected Save through symlink directory to fail")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "nested")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Save through symlink directory must not create directories outside root: err=%v", err)
	}

	// Stale lock takeover: create an expired lockfile and verify Save reclaims it.
	lockPath := filepath.Join(root, "runs", "job-1", "state.json.lock")
	if err := os.WriteFile(lockPath, []byte("pid=999999\n"), 0o600); err != nil {
		t.Fatalf("create stale lock: %v", err)
	}
	oldTime := time.Now().Add(-time.Second)
	if err := os.Chtimes(lockPath, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes stale lock: %v", err)
	}
	v3, err := st.Save(ctx, agentloops.Document{Key: "runs/job-1/state.json", Content: []byte(`{"step":3}`), Version: v2})
	if err != nil || v3 == "" {
		t.Fatalf("Save with stale lock failed: v3=%q err=%v", v3, err)
	}

	// Active lock timeout: lockfile younger than staleLockTTL blocks until timeout and is preserved.
	stShort, err := store.NewFSStateStore(root, store.WithLockTimeout(60*time.Millisecond), store.WithStaleLockTTL(10*time.Second))
	if err != nil {
		t.Fatalf("NewFSStateStore short: %v", err)
	}
	if err := os.WriteFile(lockPath, []byte("pid=1\n"), 0o600); err != nil {
		t.Fatalf("create active lock: %v", err)
	}
	if _, err := stShort.Save(ctx, agentloops.Document{Key: "runs/job-1/state.json", Content: []byte(`{"step":4}`), Version: v3}); err == nil {
		t.Fatal("expected lock timeout when active lock is held")
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("active lock should not have been removed on timeout: %v", err)
	}
	_ = os.Remove(lockPath)
}

const (
	fsRaceHelperEnv = "AGENTLOOPS_FS_RACE_HELPER"
	fsRaceDirEnv    = "AGENTLOOPS_FS_RACE_DIR"
	fsRaceWorkerEnv = "AGENTLOOPS_FS_RACE_WORKER"
	fsRaceStartEnv  = "AGENTLOOPS_FS_RACE_START_NS"
	fsRaceRoundsEnv = "AGENTLOOPS_FS_RACE_ROUNDS"
)

type helperReport struct {
	ClaimedKeys []string `json:"claimed_keys"`
	ClaimErrors []string `json:"claim_errors"`
	Increments  int      `json:"increments"`
}

func TestFSStateStoreProcessHelper(t *testing.T) {
	if os.Getenv(fsRaceHelperEnv) != "1" {
		return
	}
	dir := os.Getenv(fsRaceDirEnv)
	worker := os.Getenv(fsRaceWorkerEnv)
	startNS, err := strconv.ParseInt(os.Getenv(fsRaceStartEnv), 10, 64)
	if err != nil {
		t.Fatalf("parse start time: %v", err)
	}
	rounds, err := strconv.Atoi(os.Getenv(fsRaceRoundsEnv))
	if err != nil {
		t.Fatalf("parse rounds: %v", err)
	}

	st, err := store.NewFSStateStore(dir, store.WithLockTimeout(5*time.Second), store.WithStaleLockTTL(30*time.Second))
	if err != nil {
		t.Fatalf("NewFSStateStore: %v", err)
	}

	// Synchronize both OS processes to maximize lock contention.
	if wait := time.Until(time.Unix(0, startNS)); wait > 0 {
		time.Sleep(wait)
	}

	ctx := context.Background()
	var rep helperReport

	// Phase 1: Compete on ClaimRun across several shared keys.
	for i := range 6 {
		key := fmt.Sprintf("shared-claim-%d", i)
		_, err := lifecycle.ClaimRun(ctx, st, key, worker, time.Minute, time.Now)
		switch {
		case err == nil:
			rep.ClaimedKeys = append(rep.ClaimedKeys, key)
		case errors.Is(err, lifecycle.ErrClaimed):
			// Expected loser.
		default:
			rep.ClaimErrors = append(rep.ClaimErrors, fmt.Sprintf("%s: %v", key, err))
		}
	}

	// Phase 2: Compete on CAS counter increments on a single shared key.
	for range rounds {
		for {
			cur, err := st.Load(ctx, "shared/counter.json")
			if err != nil {
				t.Fatalf("Load shared counter: %v", err)
			}
			var payload struct {
				Count int `json:"count"`
			}
			if err := json.Unmarshal(cur.Content, &payload); err != nil {
				t.Fatalf("corrupted counter JSON %q: %v", string(cur.Content), err)
			}
			payload.Count++
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal counter: %v", err)
			}
			_, err = st.Save(ctx, agentloops.Document{
				Key:     "shared/counter.json",
				Content: raw,
				Version: cur.Version,
			})
			if errors.Is(err, agentloops.ErrVersionConflict) {
				continue
			}
			if err != nil {
				t.Fatalf("Save shared counter: %v", err)
			}
			rep.Increments++
			break
		}
	}

	out, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	reportPath := filepath.Join(dir, fmt.Sprintf("report-%s.json", worker))
	if err := os.WriteFile(reportPath, out, 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
}

func TestFSStateStoreTwoProcessLockRace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	st, err := store.NewFSStateStore(dir)
	if err != nil {
		t.Fatalf("NewFSStateStore: %v", err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "shared/counter.json", Content: []byte(`{"count":0}`)}); err != nil {
		t.Fatalf("init counter: %v", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	const roundsPerProcess = 20
	startAt := time.Now().Add(200 * time.Millisecond).UnixNano()

	workers := []string{"proc-a", "proc-b"}
	cmds := make([]*exec.Cmd, len(workers))
	for i, w := range workers {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestFSStateStoreProcessHelper$")
		cmd.Env = append(os.Environ(),
			fsRaceHelperEnv+"=1",
			fsRaceDirEnv+"="+dir,
			fsRaceWorkerEnv+"="+w,
			fsRaceStartEnv+"="+strconv.FormatInt(startAt, 10),
			fsRaceRoundsEnv+"="+strconv.Itoa(roundsPerProcess),
		)
		cmds[i] = cmd
	}

	var wg sync.WaitGroup
	errs := make([]error, len(cmds))
	outputs := make([][]byte, len(cmds))
	for i, cmd := range cmds {
		wg.Add(1)
		go func(idx int, c *exec.Cmd) {
			defer wg.Done()
			outputs[idx], errs[idx] = c.CombinedOutput()
		}(i, cmd)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %s failed: %v\noutput:\n%s", workers[i], err, string(outputs[i]))
		}
	}

	claimWinners := make(map[string]int)
	totalIncrements := 0
	for _, w := range workers {
		raw, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("report-%s.json", w)))
		if err != nil {
			t.Fatalf("read report for %s: %v", w, err)
		}
		var rep helperReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatalf("decode report for %s: %v", w, err)
		}
		if len(rep.ClaimErrors) > 0 {
			t.Fatalf("worker %s unexpected claim errors: %v", w, rep.ClaimErrors)
		}
		for _, k := range rep.ClaimedKeys {
			claimWinners[k]++
		}
		totalIncrements += rep.Increments
	}

	for i := range 6 {
		key := fmt.Sprintf("shared-claim-%d", i)
		if claimWinners[key] != 1 {
			t.Fatalf("key %q claimed by %d processes, want exactly 1", key, claimWinners[key])
		}
	}
	if totalIncrements != len(workers)*roundsPerProcess {
		t.Fatalf("totalIncrements = %d, want %d", totalIncrements, len(workers)*roundsPerProcess)
	}

	finalDoc, err := st.Load(ctx, "shared/counter.json")
	if err != nil {
		t.Fatalf("Load final counter: %v", err)
	}
	var payload struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(finalDoc.Content, &payload); err != nil {
		t.Fatalf("decode final counter: %v", err)
	}
	if payload.Count != len(workers)*roundsPerProcess {
		t.Fatalf("final count = %d, want %d", payload.Count, len(workers)*roundsPerProcess)
	}
}

func TestJSONLFactStoreAndTraceSink(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// JSONLFactStore: absent file returns empty slice, nil error.
	factPath := filepath.Join(dir, "nested", "facts.jsonl")
	fs, err := store.NewJSONLFactStore(factPath)
	if err != nil {
		t.Fatalf("NewJSONLFactStore: %v", err)
	}
	empty, err := fs.Query(ctx, agentloops.FactQuery{})
	if err != nil || len(empty) != 0 {
		t.Fatalf("absent Query got %+v err=%v", empty, err)
	}

	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	largeObject := strings.Repeat("x", 128*1024) // > 64 KiB default scanner buffer
	if err := fs.Append(ctx,
		agentloops.Fact{ID: "1", Subject: "Ada", Predicate: "wrote", Object: "note", Source: "s1", ObservedAt: now},
		agentloops.Fact{ID: "2", Subject: "Ada", Predicate: "large", Object: largeObject, Source: "s2", ObservedAt: now},
		agentloops.Fact{ID: "3", Subject: "Linus", Predicate: "wrote", Object: "patch", Source: "s1", ObservedAt: now},
	); err != nil {
		t.Fatalf("Append: %v", err)
	}

	got, err := fs.Query(ctx, agentloops.FactQuery{Subject: "Ada"})
	if err != nil || len(got) != 2 || got[0].ID != "1" || len(got[1].Object) != len(largeObject) {
		t.Fatalf("Query Ada failed: len=%d err=%v", len(got), err)
	}
	gotByID, err := fs.Query(ctx, agentloops.FactQuery{IDs: []string{"3"}, Source: "s1"})
	if err != nil || len(gotByID) != 1 || gotByID[0].Subject != "Linus" {
		t.Fatalf("Query ID+Source failed: %+v err=%v", gotByID, err)
	}
	gotLimited, err := fs.Query(ctx, agentloops.FactQuery{Predicate: "wrote", Limit: 1})
	if err != nil || len(gotLimited) != 1 || gotLimited[0].ID != "1" {
		t.Fatalf("Query Limit failed: %+v err=%v", gotLimited, err)
	}

	// Regression: an oversized fact (> 1 MiB JSONL line) must be rejected before writing
	// so future Query calls never break with bufio.ErrTooLong.
	oversized := agentloops.Fact{
		ID:         "oversized",
		Subject:    "Ada",
		Predicate:  "blob",
		Object:     strings.Repeat("z", 1024*1024),
		Source:     "s3",
		ObservedAt: now,
	}
	if err := fs.Append(ctx,
		agentloops.Fact{ID: "should-not-write", Subject: "Ada", Predicate: "atomic", Object: "x", Source: "s3", ObservedAt: now},
		oversized,
	); err == nil {
		t.Fatal("expected Append to reject fact exceeding maxJSONLLineBytes")
	}
	afterReject, err := fs.Query(ctx, agentloops.FactQuery{})
	if err != nil || len(afterReject) != 3 {
		t.Fatalf("Query after oversized Append rejection got len=%d err=%v, want 3 and nil", len(afterReject), err)
	}

	// JSONLTraceSink: emit, close, repeat close, emit-after-close.
	tracePath := filepath.Join(dir, "traces", "run.jsonl")
	sink, err := store.NewJSONLTraceSink(tracePath)
	if err != nil {
		t.Fatalf("NewJSONLTraceSink: %v", err)
	}
	if err := sink.Emit(ctx, agentloops.TraceEvent{RunID: "r1", Kind: agentloops.TraceRunStart, Timestamp: now}); err != nil {
		t.Fatalf("Emit 1: %v", err)
	}
	if err := sink.Emit(ctx, agentloops.TraceEvent{RunID: "r1", Kind: agentloops.TraceRunEnd, StopReason: agentloops.StopCompleted, Timestamp: now}); err != nil {
		t.Fatalf("Emit 2: %v", err)
	}
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sink.Close(ctx); err != nil {
		t.Fatalf("repeat Close: %v", err)
	}
	if err := sink.Emit(ctx, agentloops.TraceEvent{RunID: "r1", Kind: agentloops.TraceTurnStart}); !errors.Is(err, store.ErrSinkClosed) {
		t.Fatalf("Emit after Close got %v, want ErrSinkClosed", err)
	}

	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSONL trace lines, got %d: %q", len(lines), string(raw))
	}
	var e1, e2 agentloops.TraceEvent
	if err := json.Unmarshal([]byte(lines[0]), &e1); err != nil || e1.Kind != agentloops.TraceRunStart {
		t.Fatalf("bad line 1: %+v err=%v", e1, err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &e2); err != nil || e2.StopReason != agentloops.StopCompleted {
		t.Fatalf("bad line 2: %+v err=%v", e2, err)
	}
}

func TestFileKillSwitch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "HALT")

	ks := store.NewFileKillSwitch(path)
	st, err := ks.Check(ctx)
	if err != nil || st.Halted {
		t.Fatalf("absent kill file got %+v err=%v", st, err)
	}

	if err := os.WriteFile(path, []byte("   \n"), 0o600); err != nil {
		t.Fatalf("write empty kill file: %v", err)
	}
	st, err = ks.Check(ctx)
	if err != nil || !st.Halted || st.Reason != "kill switch active" {
		t.Fatalf("empty kill file got %+v err=%v", st, err)
	}

	if err := os.WriteFile(path, []byte("  emergency maintenance \n"), 0o600); err != nil {
		t.Fatalf("write reason kill file: %v", err)
	}
	st, err = ks.Check(ctx)
	if err != nil || !st.Halted || st.Reason != "emergency maintenance" {
		t.Fatalf("reason kill file got %+v err=%v", st, err)
	}

	// Pointing at a directory must return an error so caller fails closed.
	dirKS := store.NewFileKillSwitch(dir)
	if _, err := dirKS.Check(ctx); err == nil {
		t.Fatal("expected error when kill switch path is a directory")
	}

	// Empty path must fail closed.
	emptyKS := store.NewFileKillSwitch("")
	if _, err := emptyKS.Check(ctx); err == nil {
		t.Fatal("expected error for empty kill switch path")
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ks.Check(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Check got %v", err)
	}
}
