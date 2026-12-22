// Package sqlite provides a pure-Go SQLite implementation of the agentloops
// StateStore, FactStore, TraceSink, and KillSwitch ports backed by modernc.org/sqlite.
package sqlite

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	agentloops "github.com/descoped/agent-loops"
	modernsqlite "modernc.org/sqlite"
)

const (
	defaultBusyTimeout = 5 * time.Second
	defaultMaxConns    = 4
	rollbackTimeout    = 5 * time.Second
)

var (
	// ErrSinkClosed is returned when Emit is called on a closed TraceSink.
	ErrSinkClosed = errors.New("trace sink closed")
	// ErrStoreClosed is returned when an operation is attempted after Store.Close.
	ErrStoreClosed = errors.New("sqlite store closed")
)

var (
	_ agentloops.StateStore = (*Store)(nil)
	_ agentloops.FactStore  = (*Store)(nil)
	_ agentloops.KillSwitch = (*Store)(nil)
	_ agentloops.TraceSink  = (*TraceSink)(nil)
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS state_docs (
	key TEXT PRIMARY KEY,
	content BLOB NOT NULL,
	version TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS kill_switch (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	halted INTEGER NOT NULL,
	reason TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS facts (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL,
	subject TEXT NOT NULL,
	predicate TEXT NOT NULL,
	object TEXT NOT NULL,
	source TEXT NOT NULL,
	observed_at TEXT NOT NULL,
	metadata_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_facts_id ON facts(id);
CREATE INDEX IF NOT EXISTS idx_facts_subject ON facts(subject);
CREATE INDEX IF NOT EXISTS idx_facts_predicate ON facts(predicate);
CREATE INDEX IF NOT EXISTS idx_facts_source ON facts(source);

CREATE TABLE IF NOT EXISTS traces (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id TEXT NOT NULL,
	thread_id TEXT NOT NULL,
	turn_index INTEGER NOT NULL,
	kind TEXT NOT NULL,
	timestamp TEXT NOT NULL,
	event_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_traces_run_seq ON traces(run_id, seq);
`

type openConfig struct {
	busyTimeout  time.Duration
	maxOpenConns int
}

// Option configures Open.
type Option func(*openConfig)

// WithBusyTimeout sets the SQLite busy_timeout PRAGMA applied to each connection.
// Default is 5s.
func WithBusyTimeout(d time.Duration) Option {
	return func(c *openConfig) {
		c.busyTimeout = d
	}
}

// WithMaxOpenConns sets the maximum number of open SQLite connections for
// file-backed databases. In-memory databases always use a single connection so
// all queries share the same database instance.
func WithMaxOpenConns(n int) Option {
	return func(c *openConfig) {
		c.maxOpenConns = n
	}
}

type pragmaConnector struct {
	driver.Connector
	pragmas []string
}

func (c pragmaConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	execer, ok := conn.(driver.ExecerContext)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("sqlite connection does not implement ExecContext")
	}
	for _, pragma := range c.pragmas {
		if _, err := execer.ExecContext(ctx, pragma, nil); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("apply %s: %w", pragma, err)
		}
	}
	return conn, nil
}

// Store persists agentloops state documents, facts, and trace events in SQLite.
//
// Document.Version is the SHA-256 hex digest of the stored content bytes, so
// reverting content (A -> B -> A) yields the original version string.
//
// Store directly implements agentloops.StateStore and agentloops.FactStore.
// Use NewTraceSink or TraceSink to obtain a per-run agentloops.TraceSink handle
// whose Close method marks only that handle closed without closing the Store's
// underlying database connection pool.
type Store struct {
	db *sql.DB

	// Lock ordering: TraceSink.mu -> Store.closeMu -> Store.writeMu.
	closeMu sync.RWMutex
	closed  bool

	// writeMu serializes writes within this process to avoid intra-process busy-wait
	// retries; cross-process atomicity and contention rely on BEGIN IMMEDIATE and busy_timeout.
	writeMu sync.Mutex
}

// Open opens (or creates) a SQLite database at dsn, configures WAL mode (for
// file-backed databases) and per-connection PRAGMAs, and runs idempotent schema
// migrations. Both filesystem paths and ":memory:" are supported; URI query
// parameters such as read-only mode (mode=ro) require SQLite "file:..." URI syntax.
func Open(ctx context.Context, dsn string, opts ...Option) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("sqlite dsn must not be empty")
	}

	cfg := openConfig{
		busyTimeout:  defaultBusyTimeout,
		maxOpenConns: defaultMaxConns,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.busyTimeout < 0 {
		return nil, errors.New("busyTimeout must not be negative")
	}
	if cfg.maxOpenConns < 0 {
		return nil, errors.New("maxOpenConns must not be negative")
	}

	filePath, isMem, readOnly := parseDSN(dsn)
	if !isMem && filePath != "" {
		if info, err := os.Stat(filePath); err == nil && info.IsDir() {
			return nil, fmt.Errorf("sqlite path %q is a directory", filePath)
		}
		if !readOnly {
			dir := filepath.Dir(filePath)
			if dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					return nil, fmt.Errorf("create sqlite parent dir: %w", err)
				}
			}
		}
	}

	busyMS := cfg.busyTimeout.Milliseconds()
	if cfg.busyTimeout > 0 && busyMS == 0 {
		busyMS = 1
	}
	pragmas := []string{
		fmt.Sprintf("PRAGMA busy_timeout = %d", busyMS),
		"PRAGMA foreign_keys = ON",
		"PRAGMA synchronous = NORMAL",
	}
	baseConnector, err := modernsqlite.NewConnector(dsn)
	if err != nil {
		return nil, fmt.Errorf("create sqlite connector: %w", err)
	}
	db := sql.OpenDB(pragmaConnector{
		Connector: baseConnector,
		pragmas:   pragmas,
	})

	if isMem {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		db.SetConnMaxIdleTime(0)
		db.SetConnMaxLifetime(0)
	} else if cfg.maxOpenConns > 0 {
		db.SetMaxOpenConns(cfg.maxOpenConns)
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	if !isMem && !readOnly {
		var mode string
		if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("enable sqlite WAL mode: %w", err)
		}
	}

	s := &Store{db: db}
	if !readOnly {
		if err := s.migrate(ctx); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("migrate sqlite schema: %w", err)
		}
	}
	return s, nil
}

func (s *Store) migrate(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, schemaSQL)
		return err
	})
}

// StateStore returns this Store as an agentloops.StateStore.
func (s *Store) StateStore() agentloops.StateStore { return s }

// FactStore returns this Store as an agentloops.FactStore.
func (s *Store) FactStore() agentloops.FactStore { return s }

// KillSwitch returns this Store as an agentloops.KillSwitch.
func (s *Store) KillSwitch() agentloops.KillSwitch { return s }

// SetKillSwitch persists the single-row kill-switch state atomically.
func (s *Store) SetKillSwitch(ctx context.Context, halted bool, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return ErrStoreClosed
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	flag := 0
	if halted {
		flag = 1
	}
	updatedAt := time.Now().UTC().Format(time.RFC3339Nano)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			ctx,
			`INSERT INTO kill_switch (id, halted, reason, updated_at) VALUES (1, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET halted = excluded.halted, reason = excluded.reason, updated_at = excluded.updated_at`,
			flag, strings.TrimSpace(reason), updatedAt,
		)
		return err
	})
}

// Check reads the kill-switch row. Absent row means not halted; any read or
// closed-store error returns a non-nil error so callers fail closed as halted.
func (s *Store) Check(ctx context.Context) (agentloops.KillStatus, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.KillStatus{}, err
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return agentloops.KillStatus{}, ErrStoreClosed
	}
	var halted int
	var reason string
	err := s.db.QueryRowContext(ctx, "SELECT halted, reason FROM kill_switch WHERE id = 1").Scan(&halted, &reason)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return agentloops.KillStatus{}, nil
		}
		return agentloops.KillStatus{}, fmt.Errorf("check kill switch: %w", err)
	}
	if halted == 0 {
		return agentloops.KillStatus{}, nil
	}
	return agentloops.KillStatus{
		Halted: true,
		Reason: cmp.Or(strings.TrimSpace(reason), "kill switch active"),
	}, nil
}

// TraceSink returns a new per-run agentloops.TraceSink backed by this Store.
// Calling Close on the returned sink closes only that handle and leaves Store open.
func (s *Store) TraceSink() agentloops.TraceSink { return s.NewTraceSink() }

// NewTraceSink returns a new per-run TraceSink handle backed by this Store.
// Calling Close on the returned handle marks only that handle closed without
// closing the Store's underlying database.
func (s *Store) NewTraceSink() *TraceSink {
	return &TraceSink{store: s}
}

// Close closes the underlying SQLite database connection pool. Repeated calls
// are idempotent.
func (s *Store) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.db.Close()
}

// Load returns a defensive copy of the stored document or agentloops.ErrNotFound.
func (s *Store) Load(ctx context.Context, key string) (agentloops.Document, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.Document{}, err
	}
	if strings.TrimSpace(key) == "" {
		return agentloops.Document{}, errors.New("state key must not be empty")
	}

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return agentloops.Document{}, ErrStoreClosed
	}

	var content []byte
	var version string
	err := s.db.QueryRowContext(
		ctx,
		"SELECT content, version FROM state_docs WHERE key = ?",
		key,
	).Scan(&content, &version)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return agentloops.Document{}, agentloops.ErrNotFound
		}
		return agentloops.Document{}, fmt.Errorf("load state %q: %w", key, err)
	}
	return agentloops.Document{
		Key:     key,
		Content: bytes.Clone(content),
		Version: version,
	}, nil
}

// Save persists doc atomically inside a BEGIN IMMEDIATE transaction, enforcing
// create-only (empty Version) or compare-and-swap (non-empty Version) semantics.
func (s *Store) Save(ctx context.Context, doc agentloops.Document) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(doc.Key) == "" {
		return "", errors.New("state key must not be empty")
	}

	content := bytes.Clone(doc.Content)
	if content == nil {
		content = []byte{}
	}
	newVersion := sha256Hex(content)
	updatedAt := time.Now().UTC().Format(time.RFC3339Nano)

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return "", ErrStoreClosed
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}

	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var currentVersion string
		err := conn.QueryRowContext(
			ctx,
			"SELECT version FROM state_docs WHERE key = ?",
			doc.Key,
		).Scan(&currentVersion)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if doc.Version != "" {
				return agentloops.ErrVersionConflict
			}
			_, err = conn.ExecContext(
				ctx,
				"INSERT INTO state_docs (key, content, version, updated_at) VALUES (?, ?, ?, ?)",
				doc.Key, content, newVersion, updatedAt,
			)
			return err
		case err != nil:
			return fmt.Errorf("select state %q: %w", doc.Key, err)
		default:
			if doc.Version == "" || currentVersion != doc.Version {
				return agentloops.ErrVersionConflict
			}
			_, err = conn.ExecContext(
				ctx,
				"UPDATE state_docs SET content = ?, version = ?, updated_at = ? WHERE key = ?",
				content, newVersion, updatedAt, doc.Key,
			)
			return err
		}
	})
	if err != nil {
		return "", err
	}
	return newVersion, nil
}

type preparedFact struct {
	fact         agentloops.Fact
	observedAt   string
	metadataJSON string
}

// Append inserts all facts atomically in a single transaction.
func (s *Store) Append(ctx context.Context, facts ...agentloops.Fact) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return ErrStoreClosed
	}
	if len(facts) == 0 {
		return nil
	}

	prepared := make([]preparedFact, len(facts))
	for i, f := range facts {
		metaJSON := "{}"
		if len(f.Metadata) > 0 {
			raw, err := json.Marshal(f.Metadata)
			if err != nil {
				return fmt.Errorf("marshal fact %d metadata: %w", i, err)
			}
			metaJSON = string(raw)
		}
		observed := ""
		if !f.ObservedAt.IsZero() {
			observed = f.ObservedAt.UTC().Format(time.RFC3339Nano)
		}
		prepared[i] = preparedFact{
			fact:         f,
			observedAt:   observed,
			metadataJSON: metaJSON,
		}
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		stmt, err := conn.PrepareContext(
			ctx,
			"INSERT INTO facts (id, subject, predicate, object, source, observed_at, metadata_json) VALUES (?, ?, ?, ?, ?, ?, ?)",
		)
		if err != nil {
			return fmt.Errorf("prepare insert fact: %w", err)
		}
		defer func() { _ = stmt.Close() }()

		for _, pf := range prepared {
			if _, err := stmt.ExecContext(
				ctx,
				pf.fact.ID,
				pf.fact.Subject,
				pf.fact.Predicate,
				pf.fact.Object,
				pf.fact.Source,
				pf.observedAt,
				pf.metadataJSON,
			); err != nil {
				return fmt.Errorf("insert fact %q: %w", pf.fact.ID, err)
			}
		}
		return nil
	})
}

// Query returns facts matching q in insertion order.
func (s *Store) Query(ctx context.Context, q agentloops.FactQuery) ([]agentloops.Fact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return nil, ErrStoreClosed
	}

	var qb strings.Builder
	qb.WriteString("SELECT id, subject, predicate, object, source, observed_at, metadata_json FROM facts")

	var where []string
	var args []any

	if len(q.IDs) > 0 {
		placeholders := make([]string, len(q.IDs))
		for i, id := range q.IDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		where = append(where, "id IN ("+strings.Join(placeholders, ", ")+")")
	}
	if q.Subject != "" {
		where = append(where, "subject = ?")
		args = append(args, q.Subject)
	}
	if q.Predicate != "" {
		where = append(where, "predicate = ?")
		args = append(args, q.Predicate)
	}
	if q.Source != "" {
		where = append(where, "source = ?")
		args = append(args, q.Source)
	}
	if len(where) > 0 {
		qb.WriteString(" WHERE ")
		qb.WriteString(strings.Join(where, " AND "))
	}
	qb.WriteString(" ORDER BY seq ASC")
	if q.Limit > 0 {
		qb.WriteString(" LIMIT ?")
		args = append(args, q.Limit)
	}

	rows, err := s.db.QueryContext(ctx, qb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("query facts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []agentloops.Fact
	for rows.Next() {
		var f agentloops.Fact
		var observedStr, metaJSON string
		if err := rows.Scan(
			&f.ID,
			&f.Subject,
			&f.Predicate,
			&f.Object,
			&f.Source,
			&observedStr,
			&metaJSON,
		); err != nil {
			return nil, fmt.Errorf("scan fact: %w", err)
		}
		if observedStr != "" {
			ts, err := time.Parse(time.RFC3339Nano, observedStr)
			if err != nil {
				return nil, fmt.Errorf("parse fact %q observed_at: %w", f.ID, err)
			}
			f.ObservedAt = ts
		}
		if metaJSON != "" && metaJSON != "{}" {
			var meta map[string]string
			if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
				return nil, fmt.Errorf("decode fact %q metadata: %w", f.ID, err)
			}
			f.Metadata = meta
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate facts: %w", err)
	}
	return out, nil
}

// QueryTraces returns all persisted trace events for runID in emission order.
func (s *Store) QueryTraces(ctx context.Context, runID string) ([]agentloops.TraceEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return nil, ErrStoreClosed
	}

	rows, err := s.db.QueryContext(
		ctx,
		"SELECT event_json FROM traces WHERE run_id = ? ORDER BY seq ASC",
		runID,
	)
	if err != nil {
		return nil, fmt.Errorf("query traces for %q: %w", runID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []agentloops.TraceEvent
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan trace event: %w", err)
		}
		var ev agentloops.TraceEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return nil, fmt.Errorf("decode trace event: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate trace events: %w", err)
	}
	return out, nil
}

func (s *Store) emitTrace(ctx context.Context, event agentloops.TraceEvent) error {
	raw, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal trace event: %w", err)
	}
	ts := ""
	if !event.Timestamp.IsZero() {
		ts = event.Timestamp.UTC().Format(time.RFC3339Nano)
	}

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return ErrStoreClosed
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	if _, err := s.db.ExecContext(
		ctx,
		"INSERT INTO traces (run_id, thread_id, turn_index, kind, timestamp, event_json) VALUES (?, ?, ?, ?, ?, ?)",
		event.RunID,
		event.ThreadID,
		event.TurnIndex,
		string(event.Kind),
		ts,
		string(raw),
	); err != nil {
		return fmt.Errorf("insert trace event: %w", err)
	}
	return nil
}

// TraceSink is a per-run agentloops.TraceSink backed by a Store.
// Closing a TraceSink marks only that sink handle closed so the underlying
// Store remains usable for subsequent state saves and runs.
type TraceSink struct {
	store  *Store
	mu     sync.Mutex
	closed bool
}

// Emit persists event into the backing Store's traces table, or returns
// ErrSinkClosed if this sink handle has been closed.
func (t *TraceSink) Emit(ctx context.Context, event agentloops.TraceEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrSinkClosed
	}
	return t.store.emitTrace(ctx, event)
}

// Close marks this sink handle closed without closing the backing Store.
// Repeated calls are idempotent.
func (t *TraceSink) Close(_ context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	return nil
}

// Closed reports whether Close has been called on this sink handle.
func (t *TraceSink) Closed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closed
}

func (s *Store) withImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}

	committed := false
	defer func() {
		if !committed {
			rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
			defer cancel()
			_, _ = conn.ExecContext(rbCtx, "ROLLBACK")
		}
	}()

	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func parseDSN(dsn string) (filePath string, isMem bool, readOnly bool) {
	if dsn == ":memory:" {
		return "", true, false
	}
	if !strings.HasPrefix(dsn, "file:") {
		return dsn, false, false
	}
	rest := strings.TrimPrefix(dsn, "file:")
	pathPart, queryPart, hasQuery := strings.Cut(rest, "?")
	if hasQuery {
		if vals, err := url.ParseQuery(queryPart); err == nil {
			if vals.Get("mode") == "memory" {
				isMem = true
			}
			if vals.Get("mode") == "ro" {
				readOnly = true
			}
		}
	}
	if pathPart == ":memory:" || pathPart == "" || isMem {
		return "", true, readOnly
	}
	if strings.HasPrefix(pathPart, "//localhost/") {
		pathPart = strings.TrimPrefix(pathPart, "//localhost")
	} else if strings.HasPrefix(pathPart, "///") {
		pathPart = strings.TrimPrefix(pathPart, "//")
	}
	if unescaped, err := url.PathUnescape(pathPart); err == nil {
		pathPart = unescaped
	}
	return pathPart, false, readOnly
}
