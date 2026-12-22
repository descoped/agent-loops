package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/adapters/sqlite"
	"github.com/descoped/agent-loops/lifecycle"
)

type storeFactory struct {
	name string
	open func(t *testing.T) *sqlite.Store
}

func storeFactories() []storeFactory {
	return []storeFactory{
		{
			name: "memory",
			open: func(t *testing.T) *sqlite.Store {
				t.Helper()
				st, err := sqlite.Open(context.Background(), ":memory:")
				if err != nil {
					t.Fatalf("Open(:memory:): %v", err)
				}
				t.Cleanup(func() {
					if err := st.Close(); err != nil {
						t.Errorf("Close(:memory:): %v", err)
					}
				})
				return st
			},
		},
		{
			name: "file_wal",
			open: func(t *testing.T) *sqlite.Store {
				t.Helper()
				dbPath := filepath.Join(t.TempDir(), "nested", "dir", "agent.db")
				st, err := sqlite.Open(context.Background(), dbPath)
				if err != nil {
					t.Fatalf("Open(%q): %v", dbPath, err)
				}
				t.Cleanup(func() {
					if err := st.Close(); err != nil {
						t.Errorf("Close(%q): %v", dbPath, err)
					}
				})
				return st
			},
		},
	}
}

func TestStateStoreCASAndValidation(t *testing.T) {
	ctx := context.Background()

	for _, fac := range storeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			st := fac.open(t)
			ss := st.StateStore()

			if _, err := ss.Load(ctx, "missing"); !errors.Is(err, agentloops.ErrNotFound) {
				t.Fatalf("Load missing got %v, want ErrNotFound", err)
			}

			for _, badKey := range []string{"", " ", "  \t\n "} {
				if _, err := ss.Load(ctx, badKey); err == nil {
					t.Fatalf("Load(%q) expected error, got nil", badKey)
				}
				if _, err := ss.Save(ctx, agentloops.Document{Key: badKey, Content: []byte("x")}); err == nil {
					t.Fatalf("Save(%q) expected error, got nil", badKey)
				}
			}

			if _, err := ss.Save(ctx, agentloops.Document{Key: "k", Content: []byte("x"), Version: "stale"}); !errors.Is(err, agentloops.ErrVersionConflict) {
				t.Fatalf("Save with version on absent key got %v, want ErrVersionConflict", err)
			}

			// Create with nil content must satisfy BLOB NOT NULL.
			vEmpty, err := ss.Save(ctx, agentloops.Document{Key: "empty", Content: nil})
			if err != nil || vEmpty == "" {
				t.Fatalf("Save nil content failed: ver=%q err=%v", vEmpty, err)
			}
			emptyDoc, err := ss.Load(ctx, "empty")
			if err != nil || len(emptyDoc.Content) != 0 || emptyDoc.Version != vEmpty {
				t.Fatalf("Load empty content got %+v err=%v", emptyDoc, err)
			}

			input := []byte("hello world")
			v1, err := ss.Save(ctx, agentloops.Document{Key: "doc/a", Content: input})
			if err != nil || v1 == "" {
				t.Fatalf("initial Save failed: v1=%q err=%v", v1, err)
			}
			input[0] = 'X'

			// Duplicate create with empty Version must conflict.
			if _, err := ss.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("dup")}); !errors.Is(err, agentloops.ErrVersionConflict) {
				t.Fatalf("duplicate create got %v, want ErrVersionConflict", err)
			}

			doc, err := ss.Load(ctx, "doc/a")
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if string(doc.Content) != "hello world" || doc.Version != v1 {
				t.Fatalf("unexpected doc: %+v", doc)
			}
			doc.Content[0] = 'Y'
			doc2, err := ss.Load(ctx, "doc/a")
			if err != nil || string(doc2.Content) != "hello world" {
				t.Fatalf("Load defensive copy failed: %+v err=%v", doc2, err)
			}

			// Stale version conflict.
			if _, err := ss.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("v2"), Version: "wrong"}); !errors.Is(err, agentloops.ErrVersionConflict) {
				t.Fatalf("CAS mismatch got %v, want ErrVersionConflict", err)
			}

			// Valid CAS update.
			v2, err := ss.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("v2"), Version: v1})
			if err != nil || v2 == "" || v2 == v1 {
				t.Fatalf("CAS update failed: v2=%q v1=%q err=%v", v2, v1, err)
			}

			// Content-hash A -> B -> A semantics yield original SHA-256 version.
			v3, err := ss.Save(ctx, agentloops.Document{Key: "doc/a", Content: []byte("hello world"), Version: v2})
			if err != nil || v3 != v1 {
				t.Fatalf("revert A->B->A version got %q err=%v, want %q", v3, err, v1)
			}

			// Cancelled context is respected.
			cancelCtx, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := ss.Load(cancelCtx, "doc/a"); !errors.Is(err, context.Canceled) {
				t.Fatalf("Load cancelled got %v", err)
			}
			if _, err := ss.Save(cancelCtx, agentloops.Document{Key: "doc/b", Content: []byte("x")}); !errors.Is(err, context.Canceled) {
				t.Fatalf("Save cancelled got %v", err)
			}
		})
	}
}

func TestClaimRunLifecycle(t *testing.T) {
	ctx := context.Background()

	for _, fac := range storeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			st := fac.open(t)

			curTime := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			now := func() time.Time { return curTime }

			claim1, err := lifecycle.ClaimRun(ctx, st, "daily-digest", "run-1", time.Minute, now)
			if err != nil || claim1.RunID != "run-1" || claim1.Version == "" {
				t.Fatalf("initial ClaimRun failed: %+v err=%v", claim1, err)
			}

			// Active claim must reject a competing claimant.
			if _, err := lifecycle.ClaimRun(ctx, st, "daily-digest", "run-2", time.Minute, now); !errors.Is(err, lifecycle.ErrClaimed) {
				t.Fatalf("active ClaimRun got %v, want ErrClaimed", err)
			}

			// Advance past TTL: takeover must succeed.
			curTime = curTime.Add(2 * time.Minute)
			claim2, err := lifecycle.ClaimRun(ctx, st, "daily-digest", "run-2", time.Minute, now)
			if err != nil || claim2.RunID != "run-2" || claim2.Version == claim1.Version {
				t.Fatalf("expired takeover ClaimRun failed: %+v err=%v", claim2, err)
			}
		})
	}
}

func TestStateStoreConcurrentCASAndClaims(t *testing.T) {
	ctx := context.Background()

	for _, fac := range storeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			st := fac.open(t)

			// Phase 1: Competing ClaimRun across goroutines on shared keys.
			const claimKeys = 6
			const claimWorkers = 8
			for k := range claimKeys {
				key := fmt.Sprintf("job-%d", k)
				var mu sync.Mutex
				winners := 0
				var wg sync.WaitGroup
				for w := range claimWorkers {
					wg.Add(1)
					go func(worker int) {
						defer wg.Done()
						_, err := lifecycle.ClaimRun(ctx, st, key, fmt.Sprintf("run-%d", worker), time.Minute, time.Now)
						switch {
						case err == nil:
							mu.Lock()
							winners++
							mu.Unlock()
						case errors.Is(err, lifecycle.ErrClaimed):
						default:
							t.Errorf("ClaimRun(%q, worker=%d) unexpected err: %v", key, worker, err)
						}
					}(w)
				}
				wg.Wait()
				if winners != 1 {
					t.Fatalf("key %q claimed by %d workers, want exactly 1", key, winners)
				}
			}

			// Phase 2: Competing CAS counter increments across goroutines under -race.
			if _, err := st.Save(ctx, agentloops.Document{Key: "counter", Content: []byte("0")}); err != nil {
				t.Fatalf("init counter: %v", err)
			}
			const workers = 8
			const perWorker = 20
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
								t.Errorf("parse counter %q: %v", cur.Content, err)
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
		})
	}
}

func TestFileWALTwoStoreInstancesContention(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "shared.db")

	stA, err := sqlite.Open(ctx, dbPath, sqlite.WithBusyTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("Open A: %v", err)
	}
	defer func() { _ = stA.Close() }()

	stB, err := sqlite.Open(ctx, dbPath, sqlite.WithBusyTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	defer func() { _ = stB.Close() }()

	if _, err := stA.Save(ctx, agentloops.Document{Key: "shared/counter", Content: []byte("0")}); err != nil {
		t.Fatalf("init shared counter: %v", err)
	}

	// Compete on ClaimRun and CAS counter updates across two independent *Store pools.
	stores := []*sqlite.Store{stA, stB}
	var claimMu sync.Mutex
	claimWinners := make(map[string]int)

	const roundsPerStore = 15
	var wg sync.WaitGroup
	for idx, st := range stores {
		wg.Add(1)
		go func(id int, s *sqlite.Store) {
			defer wg.Done()
			for k := range 4 {
				key := fmt.Sprintf("cross-pool-%d", k)
				_, err := lifecycle.ClaimRun(ctx, s, key, fmt.Sprintf("pool-%d", id), time.Minute, time.Now)
				switch {
				case err == nil:
					claimMu.Lock()
					claimWinners[key]++
					claimMu.Unlock()
				case errors.Is(err, lifecycle.ErrClaimed):
				default:
					t.Errorf("pool %d ClaimRun(%q): %v", id, key, err)
				}
			}
			for range roundsPerStore {
				for {
					cur, err := s.Load(ctx, "shared/counter")
					if err != nil {
						t.Errorf("pool %d Load: %v", id, err)
						return
					}
					n, err := strconv.Atoi(string(cur.Content))
					if err != nil {
						t.Errorf("pool %d parse: %v", id, err)
						return
					}
					_, err = s.Save(ctx, agentloops.Document{
						Key:     "shared/counter",
						Content: []byte(strconv.Itoa(n + 1)),
						Version: cur.Version,
					})
					if errors.Is(err, agentloops.ErrVersionConflict) {
						continue
					}
					if err != nil {
						t.Errorf("pool %d Save: %v", id, err)
						return
					}
					break
				}
			}
		}(idx, st)
	}
	wg.Wait()

	for k := range 4 {
		key := fmt.Sprintf("cross-pool-%d", k)
		if claimWinners[key] != 1 {
			t.Fatalf("key %q claimed %d times across pools, want 1", key, claimWinners[key])
		}
	}
	finalDoc, err := stA.Load(ctx, "shared/counter")
	if err != nil || string(finalDoc.Content) != strconv.Itoa(len(stores)*roundsPerStore) {
		t.Fatalf("shared counter got %q err=%v, want %d", finalDoc.Content, err, len(stores)*roundsPerStore)
	}
}

func TestFactStoreAppendAndQuery(t *testing.T) {
	ctx := context.Background()

	for _, fac := range storeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			st := fac.open(t)
			fs := st.FactStore()

			// Empty Append is a no-op.
			if err := fs.Append(ctx); err != nil {
				t.Fatalf("empty Append: %v", err)
			}

			meta := map[string]string{"env": "local", "scope": "unit"}
			t1 := time.Date(2026, 12, 17, 10, 0, 0, 123456789, time.UTC)
			t2 := time.Date(2026, 12, 17, 11, 30, 0, 0, time.UTC)

			f1 := agentloops.Fact{
				ID:         "f1",
				Subject:    "Ada",
				Predicate:  "authored",
				Object:     "notes",
				Source:     "src-a",
				ObservedAt: t1,
				Metadata:   meta,
			}
			f2 := agentloops.Fact{
				ID:         "f2",
				Subject:    "Ada",
				Predicate:  "reviewed",
				Object:     "spec",
				Source:     "src-b",
				ObservedAt: t2,
			}
			f3 := agentloops.Fact{
				ID:        "f3",
				Subject:   "Grace",
				Predicate: "authored",
				Object:    "compiler",
				Source:    "src-a",
			}

			if err := fs.Append(ctx, f1, f2, f3); err != nil {
				t.Fatalf("Append: %v", err)
			}
			// Mutating caller metadata after Append must not affect stored rows.
			meta["env"] = "mutated"

			all, err := fs.Query(ctx, agentloops.FactQuery{})
			if err != nil || len(all) != 3 {
				t.Fatalf("Query all got len=%d err=%v", len(all), err)
			}
			if all[0].ID != "f1" || all[1].ID != "f2" || all[2].ID != "f3" {
				t.Fatalf("expected insertion order, got %+v", all)
			}
			if !all[0].ObservedAt.Equal(t1) || !all[1].ObservedAt.Equal(t2) || !all[2].ObservedAt.IsZero() {
				t.Fatalf("unexpected ObservedAt round-trip: %+v", all)
			}
			if all[0].Metadata["env"] != "local" || all[0].Metadata["scope"] != "unit" {
				t.Fatalf("unexpected metadata round-trip: %+v", all[0].Metadata)
			}
			if all[1].Metadata != nil {
				t.Fatalf("expected nil metadata for f2, got %+v", all[1].Metadata)
			}

			// Mutating returned metadata must not affect subsequent queries.
			all[0].Metadata["env"] = "mutated-again"
			byIDs, err := fs.Query(ctx, agentloops.FactQuery{IDs: []string{"f3", "f1"}})
			if err != nil || len(byIDs) != 2 || byIDs[0].ID != "f1" || byIDs[1].ID != "f3" {
				t.Fatalf("Query IDs got %+v err=%v", byIDs, err)
			}
			if byIDs[0].Metadata["env"] != "local" {
				t.Fatalf("metadata isolation failed: %+v", byIDs[0].Metadata)
			}

			bySubj, err := fs.Query(ctx, agentloops.FactQuery{Subject: "Ada"})
			if err != nil || len(bySubj) != 2 || bySubj[0].ID != "f1" || bySubj[1].ID != "f2" {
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

			noMatch, err := fs.Query(ctx, agentloops.FactQuery{Subject: "Alan"})
			if err != nil || len(noMatch) != 0 {
				t.Fatalf("Query non-matching got %+v err=%v", noMatch, err)
			}

			// Concurrent Append and Query under -race.
			var wg sync.WaitGroup
			for i := range 8 {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					if err := fs.Append(ctx, agentloops.Fact{
						ID:        fmt.Sprintf("w-%d", id),
						Subject:   "worker",
						Predicate: "ran",
						Object:    "task",
						Source:    "pool",
					}); err != nil {
						t.Errorf("concurrent Append %d: %v", id, err)
					}
					if _, err := fs.Query(ctx, agentloops.FactQuery{Subject: "worker"}); err != nil {
						t.Errorf("concurrent Query %d: %v", id, err)
					}
				}(i)
			}
			wg.Wait()

			workerFacts, err := fs.Query(ctx, agentloops.FactQuery{Subject: "worker"})
			if err != nil || len(workerFacts) != 8 {
				t.Fatalf("concurrent worker facts got %d err=%v", len(workerFacts), err)
			}
		})
	}
}

func TestTraceSinkLifecycleAndStoreIsolation(t *testing.T) {
	ctx := context.Background()

	for _, fac := range storeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			st := fac.open(t)

			sink1 := st.NewTraceSink()
			if sink1.Closed() {
				t.Fatal("new sink must not be closed")
			}

			ts1 := time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)
			ts2 := ts1.Add(2 * time.Second)

			ev1 := agentloops.TraceEvent{
				RunID:     "run-1",
				ThreadID:  "thread-a",
				TurnIndex: 0,
				Kind:      agentloops.TraceRunStart,
				Timestamp: ts1,
				Message:   "starting run",
				Details:   map[string]any{"attempt": float64(1)},
			}
			ev2 := agentloops.TraceEvent{
				RunID:      "run-1",
				ThreadID:   "thread-a",
				TurnIndex:  1,
				Kind:       agentloops.TraceRunEnd,
				Timestamp:  ts2,
				Model:      "test-model",
				Usage:      &agentloops.Usage{InputTokens: 42, OutputTokens: 17, Turns: 1},
				StopReason: agentloops.StopCompleted,
			}
			evOther := agentloops.TraceEvent{
				RunID:     "run-2",
				Kind:      agentloops.TraceRunStart,
				Timestamp: ts1,
			}

			if err := sink1.Emit(ctx, ev1); err != nil {
				t.Fatalf("Emit ev1: %v", err)
			}
			if err := sink1.Emit(ctx, evOther); err != nil {
				t.Fatalf("Emit evOther: %v", err)
			}
			if err := sink1.Emit(ctx, ev2); err != nil {
				t.Fatalf("Emit ev2: %v", err)
			}

			// Simulate RunLoop / RunVerified flushing traces at end of run.
			if err := agentloops.FlushTrace(ctx, sink1); err != nil {
				t.Fatalf("FlushTrace: %v", err)
			}
			if !sink1.Closed() {
				t.Fatal("expected sink1.Closed() == true after FlushTrace")
			}
			// Repeat Close must be idempotent.
			if err := sink1.Close(ctx); err != nil {
				t.Fatalf("repeat Close: %v", err)
			}
			// Emit after Close must return ErrSinkClosed.
			if err := sink1.Emit(ctx, ev1); !errors.Is(err, sqlite.ErrSinkClosed) {
				t.Fatalf("Emit after Close got %v, want ErrSinkClosed", err)
			}

			// Critical: closing sink1 MUST NOT close the underlying Store DB.
			if _, err := st.Save(ctx, agentloops.Document{Key: "checkpoints/run-1", Content: []byte(`{"approved":false}`)}); err != nil {
				t.Fatalf("StateStore.Save after sink.Close failed: %v", err)
			}
			doc, err := st.Load(ctx, "checkpoints/run-1")
			if err != nil || string(doc.Content) != `{"approved":false}` {
				t.Fatalf("StateStore.Load after sink.Close failed: %+v err=%v", doc, err)
			}

			// A second per-run TraceSink on the same Store must still work.
			sink2 := st.TraceSink()
			if err := sink2.Emit(ctx, agentloops.TraceEvent{
				RunID:      "run-2",
				Kind:       agentloops.TraceRunEnd,
				Timestamp:  ts2,
				StopReason: agentloops.StopCompleted,
			}); err != nil {
				t.Fatalf("sink2.Emit after sink1.Close failed: %v", err)
			}
			if err := sink2.Close(ctx); err != nil {
				t.Fatalf("sink2.Close: %v", err)
			}

			// QueryTraces must return run-specific events in emission order.
			run1Traces, err := st.QueryTraces(ctx, "run-1")
			if err != nil || len(run1Traces) != 2 {
				t.Fatalf("QueryTraces(run-1) got len=%d err=%v", len(run1Traces), err)
			}
			if run1Traces[0].Kind != agentloops.TraceRunStart || run1Traces[0].Message != "starting run" || !run1Traces[0].Timestamp.Equal(ts1) {
				t.Fatalf("unexpected run1 trace[0]: %+v", run1Traces[0])
			}
			if run1Traces[1].Kind != agentloops.TraceRunEnd || run1Traces[1].Usage == nil || run1Traces[1].Usage.InputTokens != 42 || run1Traces[1].StopReason != agentloops.StopCompleted {
				t.Fatalf("unexpected run1 trace[1]: %+v", run1Traces[1])
			}

			run2Traces, err := st.QueryTraces(ctx, "run-2")
			if err != nil || len(run2Traces) != 2 || run2Traces[0].Kind != agentloops.TraceRunStart || run2Traces[1].Kind != agentloops.TraceRunEnd {
				t.Fatalf("QueryTraces(run-2) got %+v err=%v", run2Traces, err)
			}

			missingTraces, err := st.QueryTraces(ctx, "run-missing")
			if err != nil || len(missingTraces) != 0 {
				t.Fatalf("QueryTraces(run-missing) got %+v err=%v", missingTraces, err)
			}
		})
	}
}

func TestPersistenceAcrossReopenAndCloseSemantics(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "persist", "store.db")

	st, err := sqlite.Open(ctx, dbPath, sqlite.WithMaxOpenConns(2))
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	v1, err := st.Save(ctx, agentloops.Document{Key: "state/main", Content: []byte("persisted")})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := st.Append(ctx, agentloops.Fact{ID: "f-persist", Subject: "Ada", Predicate: "saved", Object: "db", Source: "test"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	openSink := st.NewTraceSink()
	if err := openSink.Emit(ctx, agentloops.TraceEvent{RunID: "run-p", Kind: agentloops.TraceRunStart, Timestamp: time.Now().UTC()}); err != nil {
		t.Fatalf("Emit: %v", err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	// Repeat Store.Close is idempotent.
	if err := st.Close(); err != nil {
		t.Fatalf("Close 2: %v", err)
	}

	// Operations after Store.Close return ErrStoreClosed.
	if _, err := st.Load(ctx, "state/main"); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("Load after Close got %v, want ErrStoreClosed", err)
	}
	if _, err := st.Save(ctx, agentloops.Document{Key: "state/new", Content: []byte("x")}); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("Save after Close got %v, want ErrStoreClosed", err)
	}
	if err := st.Append(ctx, agentloops.Fact{ID: "f2"}); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("Append after Close got %v, want ErrStoreClosed", err)
	}
	if _, err := st.Query(ctx, agentloops.FactQuery{}); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("Query after Close got %v, want ErrStoreClosed", err)
	}
	if _, err := st.QueryTraces(ctx, "run-p"); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("QueryTraces after Close got %v, want ErrStoreClosed", err)
	}
	if err := openSink.Emit(ctx, agentloops.TraceEvent{RunID: "run-p", Kind: agentloops.TraceRunEnd}); !errors.Is(err, sqlite.ErrStoreClosed) {
		t.Fatalf("openSink.Emit after Store.Close got %v, want ErrStoreClosed", err)
	}

	// Reopen and verify all persisted data survived.
	st2, err := sqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	defer func() { _ = st2.Close() }()

	doc, err := st2.Load(ctx, "state/main")
	if err != nil || string(doc.Content) != "persisted" || doc.Version != v1 {
		t.Fatalf("reopened Load got %+v err=%v", doc, err)
	}
	facts, err := st2.Query(ctx, agentloops.FactQuery{IDs: []string{"f-persist"}})
	if err != nil || len(facts) != 1 || facts[0].Subject != "Ada" {
		t.Fatalf("reopened Query got %+v err=%v", facts, err)
	}
	traces, err := st2.QueryTraces(ctx, "run-p")
	if err != nil || len(traces) != 1 || traces[0].Kind != agentloops.TraceRunStart {
		t.Fatalf("reopened QueryTraces got %+v err=%v", traces, err)
	}
}

func TestOpenValidation(t *testing.T) {
	ctx := context.Background()

	if _, err := sqlite.Open(ctx, ""); err == nil {
		t.Fatal("expected error for empty dsn")
	}
	if _, err := sqlite.Open(ctx, "   "); err == nil {
		t.Fatal("expected error for whitespace dsn")
	}
	if _, err := sqlite.Open(ctx, t.TempDir()); err == nil {
		t.Fatal("expected error when dsn is a directory")
	}
	if _, err := sqlite.Open(ctx, ":memory:", sqlite.WithBusyTimeout(-time.Second)); err == nil {
		t.Fatal("expected error for negative busyTimeout")
	}
	if _, err := sqlite.Open(ctx, ":memory:", sqlite.WithMaxOpenConns(-1)); err == nil {
		t.Fatal("expected error for negative maxOpenConns")
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := sqlite.Open(cancelCtx, ":memory:"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open cancelled got %v, want context.Canceled", err)
	}
}

func TestFileWALModeEnabledAndContextCancellation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "wal", "agent.db")

	st, err := sqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	var mode string
	if err := rawDB.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := st.Append(cancelCtx, agentloops.Fact{ID: "x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Append cancelled got %v, want context.Canceled", err)
	}
	if _, err := st.Query(cancelCtx, agentloops.FactQuery{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Query cancelled got %v, want context.Canceled", err)
	}
	if _, err := st.QueryTraces(cancelCtx, "run-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("QueryTraces cancelled got %v, want context.Canceled", err)
	}
	sink := st.NewTraceSink()
	if err := sink.Emit(cancelCtx, agentloops.TraceEvent{RunID: "run-1", Kind: agentloops.TraceRunStart}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Emit cancelled got %v, want context.Canceled", err)
	}
	if _, err := st.KillSwitch().Check(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("KillSwitch.Check cancelled got %v, want context.Canceled", err)
	}
}

func TestKillSwitch(t *testing.T) {
	ctx := context.Background()

	for _, fac := range storeFactories() {
		t.Run(fac.name, func(t *testing.T) {
			st := fac.open(t)
			ks := st.KillSwitch()

			// Default state is unhalted.
			status, err := ks.Check(ctx)
			if err != nil || status.Halted {
				t.Fatalf("initial Check got (%+v, %v), want unhalted", status, err)
			}

			// Halt with explicit reason.
			if err := st.SetKillSwitch(ctx, true, "  emergency maintenance  "); err != nil {
				t.Fatalf("SetKillSwitch halt: %v", err)
			}
			status, err = ks.Check(ctx)
			if err != nil || !status.Halted || status.Reason != "emergency maintenance" {
				t.Fatalf("halted Check got (%+v, %v), want halted with trimmed reason", status, err)
			}

			// Empty reason defaults to "kill switch active".
			if err := st.SetKillSwitch(ctx, true, "   "); err != nil {
				t.Fatalf("SetKillSwitch empty reason: %v", err)
			}
			status, err = ks.Check(ctx)
			if err != nil || !status.Halted || status.Reason != "kill switch active" {
				t.Fatalf("default reason Check got (%+v, %v)", status, err)
			}

			// Unhalt clears halt state.
			if err := st.SetKillSwitch(ctx, false, ""); err != nil {
				t.Fatalf("SetKillSwitch clear: %v", err)
			}
			status, err = ks.Check(ctx)
			if err != nil || status.Halted {
				t.Fatalf("cleared Check got (%+v, %v), want unhalted", status, err)
			}

			// Closed store returns ErrStoreClosed and CheckKillSwitch fails closed as halted.
			if err := st.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := ks.Check(ctx); !errors.Is(err, sqlite.ErrStoreClosed) {
				t.Fatalf("closed Check got %v, want ErrStoreClosed", err)
			}
			if stClosed, halted := agentloops.CheckKillSwitch(ctx, ks); !halted || !strings.Contains(stClosed.Reason, "kill switch check failed") {
				t.Fatalf("CheckKillSwitch on closed store got (%+v, %v), want fail-closed halt", stClosed, halted)
			}
		})
	}
}
