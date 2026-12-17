package store

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	agentloops "github.com/descoped/agent-loops"
)

const maxJSONLLineBytes = 1024 * 1024 // 1 MiB

var (
	_ agentloops.FactStore = (*JSONLFactStore)(nil)
	_ agentloops.TraceSink = (*JSONLTraceSink)(nil)
)

// JSONLFactStore persists facts in an append-only JSON Lines file.
type JSONLFactStore struct {
	mu   sync.Mutex
	path string
}

// NewJSONLFactStore creates a JSONLFactStore backed by path.
func NewJSONLFactStore(path string) (*JSONLFactStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("fact store path must not be empty")
	}
	clean := filepath.Clean(path)
	if info, err := os.Stat(clean); err == nil && info.IsDir() {
		return nil, fmt.Errorf("fact store path %q is a directory", clean)
	}
	return &JSONLFactStore{path: clean}, nil
}

// Append writes facts as newline-delimited JSON and syncs to disk.
func (s *JSONLFactStore) Append(ctx context.Context, facts ...agentloops.Fact) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(facts) == 0 {
		return nil
	}

	var buf bytes.Buffer
	for i, f := range facts {
		raw, err := json.Marshal(f)
		if err != nil {
			return fmt.Errorf("marshal fact %d: %w", i, err)
		}
		if len(raw)+1 > maxJSONLLineBytes {
			return fmt.Errorf("fact %d exceeds maximum JSONL line size (%d > %d bytes)", i, len(raw)+1, maxJSONLLineBytes)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create fact store dir: %w", err)
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open fact store: %w", err)
	}
	_, writeErr := f.Write(buf.Bytes())
	var syncErr error
	if writeErr == nil {
		syncErr = f.Sync()
	}
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("append facts: %w", err)
	}
	return nil
}

// Query reads facts line-by-line and returns those matching q in append order.
// An absent file returns an empty slice and nil error.
func (s *JSONLFactStore) Query(ctx context.Context, q agentloops.FactQuery) ([]agentloops.Fact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	idSet := buildIDSet(q.IDs)

	s.mu.Lock()
	defer s.mu.Unlock()

	f, err := os.Open(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open fact store: %w", err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), maxJSONLLineBytes)

	var out []agentloops.Fact
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var fact agentloops.Fact
		if err := json.Unmarshal(line, &fact); err != nil {
			return nil, fmt.Errorf("decode fact line %d: %w", lineNum, err)
		}
		if !matchesFactQuery(fact, q, idSet) {
			continue
		}
		out = append(out, fact)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan fact store: %w", err)
	}
	return out, nil
}

// JSONLTraceSink writes trace events as buffered JSON Lines to a local file.
type JSONLTraceSink struct {
	mu     sync.Mutex
	file   *os.File
	writer *bufio.Writer
	closed bool
}

// NewJSONLTraceSink creates or opens path for appending JSONL trace events.
func NewJSONLTraceSink(path string) (*JSONLTraceSink, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("trace sink path must not be empty")
	}
	clean := filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(clean), 0o700); err != nil {
		return nil, fmt.Errorf("create trace sink dir: %w", err)
	}
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open trace sink: %w", err)
	}
	return &JSONLTraceSink{
		file:   f,
		writer: bufio.NewWriter(f),
	}, nil
}

// Emit marshals event as a single JSON line into the buffered writer.
func (s *JSONLTraceSink) Emit(ctx context.Context, event agentloops.TraceEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal trace event: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrSinkClosed
	}
	raw = append(raw, '\n')
	if _, err := s.writer.Write(raw); err != nil {
		return fmt.Errorf("write trace event: %w", err)
	}
	return nil
}

// Close flushes buffered events, syncs the file, and closes it. Repeated calls are idempotent.
func (s *JSONLTraceSink) Close(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	flushErr := s.writer.Flush()
	syncErr := s.file.Sync()
	closeErr := s.file.Close()
	if err := errors.Join(flushErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("close trace sink: %w", err)
	}
	return nil
}
