// Package store provides zero-dependency local and in-memory implementations
// of the agentloops StateStore, FactStore, KillSwitch, and TraceSink ports.
package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	agentloops "github.com/descoped/agent-loops"
)

// ErrSinkClosed is returned when Emit is called on a closed TraceSink.
var ErrSinkClosed = errors.New("trace sink closed")

var (
	_ agentloops.StateStore = (*MemoryStateStore)(nil)
	_ agentloops.FactStore  = (*MemoryFactStore)(nil)
	_ agentloops.KillSwitch = (*MemoryKillSwitch)(nil)
	_ agentloops.TraceSink  = (*MemoryTraceSink)(nil)
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func cloneFact(f agentloops.Fact) agentloops.Fact {
	f.Metadata = maps.Clone(f.Metadata)
	return f
}

func cloneTraceEvent(e agentloops.TraceEvent) agentloops.TraceEvent {
	if e.Usage != nil {
		u := *e.Usage
		e.Usage = &u
	}
	e.Details = cloneDetails(e.Details)
	return e
}

func cloneDetails(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneDetails(x)
	case map[string]string:
		return maps.Clone(x)
	case []any:
		if x == nil {
			return nil
		}
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = cloneValue(elem)
		}
		return out
	case []string:
		return slices.Clone(x)
	case []byte:
		return bytes.Clone(x)
	case []int:
		return slices.Clone(x)
	default:
		return v
	}
}

func buildIDSet(ids []string) map[string]struct{} {
	if len(ids) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

func matchesFactQuery(f agentloops.Fact, q agentloops.FactQuery, idSet map[string]struct{}) bool {
	if len(idSet) > 0 {
		if _, ok := idSet[f.ID]; !ok {
			return false
		}
	}
	if q.Subject != "" && f.Subject != q.Subject {
		return false
	}
	if q.Predicate != "" && f.Predicate != q.Predicate {
		return false
	}
	if q.Source != "" && f.Source != q.Source {
		return false
	}
	return true
}

// MemoryStateStore is a concurrency-safe in-memory StateStore with CAS versioning.
// Document.Version is the SHA-256 hex digest of the stored content bytes, so
// reverting content (A -> B -> A) yields the original version string.
type MemoryStateStore struct {
	mu   sync.Mutex
	docs map[string]agentloops.Document
}

// NewMemoryStateStore creates an empty MemoryStateStore.
func NewMemoryStateStore() *MemoryStateStore {
	return &MemoryStateStore{docs: make(map[string]agentloops.Document)}
}

// Load returns a defensive copy of the stored document or agentloops.ErrNotFound.
func (s *MemoryStateStore) Load(ctx context.Context, key string) (agentloops.Document, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.Document{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	doc, ok := s.docs[key]
	if !ok {
		return agentloops.Document{}, agentloops.ErrNotFound
	}
	return agentloops.Document{
		Key:     doc.Key,
		Content: bytes.Clone(doc.Content),
		Version: doc.Version,
	}, nil
}

// Save stores a defensive copy of doc.Content, enforcing create-only (empty Version)
// or compare-and-swap (non-empty Version) semantics.
func (s *MemoryStateStore) Save(ctx context.Context, doc agentloops.Document) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(doc.Key) == "" {
		return "", errors.New("state key must not be empty")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.docs == nil {
		s.docs = make(map[string]agentloops.Document)
	}
	cur, exists := s.docs[doc.Key]
	if doc.Version == "" {
		if exists {
			return "", agentloops.ErrVersionConflict
		}
	} else if !exists || cur.Version != doc.Version {
		return "", agentloops.ErrVersionConflict
	}

	content := bytes.Clone(doc.Content)
	ver := sha256Hex(content)
	s.docs[doc.Key] = agentloops.Document{
		Key:     doc.Key,
		Content: content,
		Version: ver,
	}
	return ver, nil
}

// MemoryFactStore is a concurrency-safe in-memory append-only FactStore.
type MemoryFactStore struct {
	mu    sync.Mutex
	facts []agentloops.Fact
}

// NewMemoryFactStore creates an empty MemoryFactStore.
func NewMemoryFactStore() *MemoryFactStore {
	return &MemoryFactStore{}
}

// Append appends defensive copies of facts in order.
func (s *MemoryFactStore) Append(ctx context.Context, facts ...agentloops.Fact) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, f := range facts {
		s.facts = append(s.facts, cloneFact(f))
	}
	return nil
}

// Query returns defensive copies of matching facts in append order.
func (s *MemoryFactStore) Query(ctx context.Context, q agentloops.FactQuery) ([]agentloops.Fact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	idSet := buildIDSet(q.IDs)

	s.mu.Lock()
	defer s.mu.Unlock()

	var out []agentloops.Fact
	for _, f := range s.facts {
		if !matchesFactQuery(f, q, idSet) {
			continue
		}
		out = append(out, cloneFact(f))
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out, nil
}

// MemoryKillSwitch is a concurrency-safe in-memory KillSwitch for tests and local runs.
type MemoryKillSwitch struct {
	mu     sync.Mutex
	halted bool
	reason string
	err    error
}

// NewMemoryKillSwitch creates an unhalted MemoryKillSwitch.
func NewMemoryKillSwitch() *MemoryKillSwitch {
	return &MemoryKillSwitch{}
}

// Set updates the halt state and reason, clearing any injected error.
func (k *MemoryKillSwitch) Set(halted bool, reason string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.halted = halted
	k.reason = reason
	k.err = nil
}

// SetError injects an error returned by Check (used to test fail-closed behavior).
func (k *MemoryKillSwitch) SetError(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.err = err
}

// Check returns the current kill status or any injected error.
func (k *MemoryKillSwitch) Check(ctx context.Context) (agentloops.KillStatus, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.KillStatus{}, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return agentloops.KillStatus{}, k.err
	}
	return agentloops.KillStatus{Halted: k.halted, Reason: k.reason}, nil
}

// MemoryTraceSink is a concurrency-safe in-memory TraceSink.
type MemoryTraceSink struct {
	mu     sync.Mutex
	events []agentloops.TraceEvent
	closed bool
}

// NewMemoryTraceSink creates an empty open MemoryTraceSink.
func NewMemoryTraceSink() *MemoryTraceSink {
	return &MemoryTraceSink{}
}

// Emit appends a defensive copy of event or returns ErrSinkClosed after Close.
func (s *MemoryTraceSink) Emit(ctx context.Context, event agentloops.TraceEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrSinkClosed
	}
	s.events = append(s.events, cloneTraceEvent(event))
	return nil
}

// Close marks the sink closed. Repeated calls are idempotent.
func (s *MemoryTraceSink) Close(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// Events returns defensive copies of all recorded events in emission order.
func (s *MemoryTraceSink) Events() []agentloops.TraceEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]agentloops.TraceEvent, len(s.events))
	for i, e := range s.events {
		out[i] = cloneTraceEvent(e)
	}
	return out
}

// Closed reports whether Close has been called.
func (s *MemoryTraceSink) Closed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}
