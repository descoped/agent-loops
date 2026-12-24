// Package gcs provides pure-Go (CGO_ENABLED=0) Google Cloud Storage
// implementations of the agentloops StateStore, FactStore, TraceSink, and
// KillSwitch ports using GCS monotonic generation preconditions
// (ifGenerationMatch).
package gcs

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/storage"
	agentloops "github.com/descoped/agent-loops"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

const (
	DefaultMaxDocumentBytes  = 5 * 1024 * 1024
	HardMaxDocumentBytes     = 32 * 1024 * 1024
	DefaultSegmentBytes      = 1024 * 1024
	DefaultSegmentEvents     = 256
	DefaultKillSwitchKey     = "control/KILLSWITCH"
	DefaultKillSwitchTimeout = 5 * time.Second
	maxKillSwitchReasonBytes = 4 * 1024
	maxFactLineBytes         = 4 * 1024 * 1024
)

// ErrSinkClosed is returned when Emit is called after TraceSink.Close.
var ErrSinkClosed = errors.New("gcs trace sink closed")

var (
	_ agentloops.StateStore = (*StateStore)(nil)
	_ agentloops.FactStore  = (*FactStore)(nil)
	_ agentloops.TraceSink  = (*TraceSink)(nil)
	_ agentloops.KillSwitch = (*KillSwitch)(nil)
)

type config struct {
	prefix        string
	maxDocBytes   int
	segmentBytes  int
	segmentEvents int
	checkTimeout  time.Duration
	now           func() time.Time
}

// Option configures GCS adapters.
type Option func(*config)

// WithPrefix scopes state, fact, trace, and kill-switch objects under a bucket key prefix.
func WithPrefix(prefix string) Option {
	return func(c *config) { c.prefix = prefix }
}

// WithMaxDocumentBytes bounds StateStore document size for single-shot CAS uploads.
// Must be in (0, HardMaxDocumentBytes].
func WithMaxDocumentBytes(n int) Option {
	return func(c *config) { c.maxDocBytes = n }
}

// WithSegmentBytes sets the buffered byte threshold that triggers a TraceSink segment flush.
func WithSegmentBytes(n int) Option {
	return func(c *config) { c.segmentBytes = n }
}

// WithSegmentEvents sets the buffered event count that triggers a TraceSink segment flush.
func WithSegmentEvents(n int) Option {
	return func(c *config) { c.segmentEvents = n }
}

// WithCheckTimeout bounds each KillSwitch object read.
func WithCheckTimeout(d time.Duration) Option {
	return func(c *config) { c.checkTimeout = d }
}

// WithClock overrides time.Now for deterministic timestamps in tests.
func WithClock(now func() time.Time) Option {
	return func(c *config) { c.now = now }
}

func buildConfig(opts []Option) (config, error) {
	c := config{
		maxDocBytes:   DefaultMaxDocumentBytes,
		segmentBytes:  DefaultSegmentBytes,
		segmentEvents: DefaultSegmentEvents,
		checkTimeout:  DefaultKillSwitchTimeout,
		now:           time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&c)
		}
	}
	c.prefix = strings.Trim(strings.TrimSpace(c.prefix), "/")
	if c.prefix != "" {
		if err := validateRelativeKey(c.prefix); err != nil {
			return config{}, fmt.Errorf("invalid prefix: %w", err)
		}
	}
	if c.maxDocBytes <= 0 || c.maxDocBytes > HardMaxDocumentBytes {
		return config{}, fmt.Errorf("maxDocumentBytes must be in (0, %d]", HardMaxDocumentBytes)
	}
	if c.segmentBytes <= 0 || c.segmentEvents <= 0 {
		return config{}, errors.New("segmentBytes and segmentEvents must be positive")
	}
	if c.checkTimeout <= 0 {
		return config{}, errors.New("checkTimeout must be positive")
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c, nil
}

func validateBase(client *storage.Client, bucket string) (*storage.BucketHandle, error) {
	if client == nil {
		return nil, errors.New("gcs client must not be nil")
	}
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return nil, errors.New("gcs bucket must not be empty")
	}
	return client.Bucket(bucket), nil
}

func validateRelativeKey(key string) error {
	if key == "" || strings.TrimSpace(key) != key {
		return errors.New("key must be non-empty without leading or trailing whitespace")
	}
	if strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") || strings.ContainsAny(key, "\\\x00") || strings.Contains(key, "//") {
		return fmt.Errorf("invalid key %q", key)
	}
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid key segment in %q", key)
		}
	}
	return nil
}

func joinPrefix(prefix, rel string) string {
	if prefix == "" {
		return rel
	}
	return prefix + "/" + rel
}

// StateStore implements agentloops.StateStore using GCS monotonic object
// generations (ifGenerationMatch=0 for create, ifGenerationMatch=<gen> for CAS update).
type StateStore struct {
	bucket      *storage.BucketHandle
	prefix      string
	maxDocBytes int
}

// NewStateStore constructs a GCS CAS StateStore backed by client and bucket.
func NewStateStore(client *storage.Client, bucket string, opts ...Option) (*StateStore, error) {
	bh, err := validateBase(client, bucket)
	if err != nil {
		return nil, err
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, err
	}
	return &StateStore{bucket: bh, prefix: cfg.prefix, maxDocBytes: cfg.maxDocBytes}, nil
}

// Load retrieves key and returns its bytes and monotonic GCS generation as Document.Version.
func (s *StateStore) Load(ctx context.Context, key string) (agentloops.Document, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.Document{}, err
	}
	if err := validateRelativeKey(key); err != nil {
		return agentloops.Document{}, err
	}
	r, err := s.bucket.Object(joinPrefix(s.prefix, "state/"+key)).NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return agentloops.Document{}, agentloops.ErrNotFound
		}
		return agentloops.Document{}, fmt.Errorf("gcs load %q: %w", key, err)
	}
	defer func() { _ = r.Close() }()

	data, err := io.ReadAll(io.LimitReader(r, int64(s.maxDocBytes)+1))
	if err != nil {
		return agentloops.Document{}, fmt.Errorf("gcs read %q: %w", key, err)
	}
	if len(data) > s.maxDocBytes {
		return agentloops.Document{}, fmt.Errorf("gcs document %q exceeds max size %d bytes", key, s.maxDocBytes)
	}
	if r.Attrs.Generation <= 0 {
		return agentloops.Document{}, fmt.Errorf("gcs load %q returned non-positive generation %d", key, r.Attrs.Generation)
	}
	return agentloops.Document{
		Key:     key,
		Content: data,
		Version: strconv.FormatInt(r.Attrs.Generation, 10),
	}, nil
}

// Save atomically creates (Version == "") or CAS-updates (Version != "") doc using
// GCS generation preconditions. HTTP 412 Precondition Failed maps to ErrVersionConflict.
func (s *StateStore) Save(ctx context.Context, doc agentloops.Document) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateRelativeKey(doc.Key); err != nil {
		return "", err
	}
	if len(doc.Content) > s.maxDocBytes {
		return "", fmt.Errorf("gcs document %q size %d exceeds max %d bytes", doc.Key, len(doc.Content), s.maxDocBytes)
	}

	var cond storage.Conditions
	if doc.Version == "" {
		cond = storage.Conditions{DoesNotExist: true}
	} else {
		gen, err := strconv.ParseInt(doc.Version, 10, 64)
		if err != nil || gen <= 0 {
			return "", fmt.Errorf("gcs save %q: invalid generation version %q: %w", doc.Key, doc.Version, agentloops.ErrVersionConflict)
		}
		cond = storage.Conditions{GenerationMatch: gen}
	}

	obj := s.bucket.Object(joinPrefix(s.prefix, "state/"+doc.Key)).If(cond)
	w := obj.NewWriter(ctx)
	w.ChunkSize = 0 // single-shot upload so conditional create/update is atomic in one HTTP request
	w.ContentType = "application/octet-stream"
	if len(doc.Content) > 0 {
		if _, err := w.Write(doc.Content); err != nil {
			_ = w.Close()
			if isPreconditionConflict(err, doc.Version != "") {
				return "", agentloops.ErrVersionConflict
			}
			return "", fmt.Errorf("gcs write %q: %w", doc.Key, err)
		}
	}
	if err := w.Close(); err != nil {
		if isPreconditionConflict(err, doc.Version != "") {
			return "", agentloops.ErrVersionConflict
		}
		return "", fmt.Errorf("gcs save %q: %w", doc.Key, err)
	}
	attrs := w.Attrs()
	if attrs == nil || attrs.Generation <= 0 {
		return "", fmt.Errorf("gcs save %q returned empty generation", doc.Key)
	}
	return strconv.FormatInt(attrs.Generation, 10), nil
}

func isPreconditionConflict(err error, hadVersion bool) bool {
	if err == nil {
		return false
	}
	if gerr, ok := errors.AsType[*googleapi.Error](err); ok {
		if gerr.Code == http.StatusPreconditionFailed {
			return true
		}
		if hadVersion && gerr.Code == http.StatusNotFound {
			return true
		}
	}
	return hadVersion && errors.Is(err, storage.ErrObjectNotExist)
}

// KillSwitch implements agentloops.KillSwitch by polling a single GCS sentinel object.
//
// Grant the agent service account storage.objects.get ONLY on the sentinel object
// (never storage.objects.create or storage.objects.delete) plus storage.buckets.get
// on the bucket so the loop cannot rewrite or clear its own kill switch while
// missing or misnamed buckets still fail closed. Only an absent sentinel object in
// a verified bucket counts as running; every other error (missing bucket, 403, 5xx,
// timeout) fails closed.
type KillSwitch struct {
	bucket       *storage.BucketHandle
	bucketName   string
	key          string
	checkTimeout time.Duration
}

// NewKillSwitch constructs an IAM-isolatable GCS sentinel KillSwitch.
// If key is empty, DefaultKillSwitchKey ("control/KILLSWITCH") is used.
func NewKillSwitch(client *storage.Client, bucket, key string, opts ...Option) (*KillSwitch, error) {
	bh, err := validateBase(client, bucket)
	if err != nil {
		return nil, err
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, err
	}
	key = cmp.Or(strings.TrimSpace(key), DefaultKillSwitchKey)
	if err := validateRelativeKey(key); err != nil {
		return nil, fmt.Errorf("invalid kill switch key: %w", err)
	}
	return &KillSwitch{
		bucket:       bh,
		bucketName:   strings.TrimSpace(bucket),
		key:          joinPrefix(cfg.prefix, key),
		checkTimeout: cfg.checkTimeout,
	}, nil
}

// Check reads the sentinel object. Only an absent sentinel object in an existing
// bucket means running; 200 OK means halted; any other error (including a missing
// or inaccessible bucket) fails closed as halted.
func (k *KillSwitch) Check(ctx context.Context) (agentloops.KillStatus, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.KillStatus{Halted: true, Reason: "kill switch context cancelled"}, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, k.checkTimeout)
	defer cancel()

	r, err := k.bucket.Object(k.key).NewReader(checkCtx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			// cloud.google.com/go/storage maps every 404 (including a missing or
			// misnamed bucket) to ErrObjectNotExist. Confirm the bucket exists
			// before reporting Halted=false so misconfiguration fails closed.
			if _, berr := k.bucket.Attrs(checkCtx); berr != nil {
				return agentloops.KillStatus{Halted: true, Reason: "kill switch bucket check failed"}, fmt.Errorf("gcs kill switch bucket %q: %w", k.bucketName, berr)
			}
			return agentloops.KillStatus{Halted: false}, nil
		}
		return agentloops.KillStatus{Halted: true, Reason: "kill switch check failed"}, fmt.Errorf("gcs kill switch %q: %w", k.key, err)
	}
	defer func() { _ = r.Close() }()

	raw, readErr := io.ReadAll(io.LimitReader(r, maxKillSwitchReasonBytes))
	if readErr != nil {
		return agentloops.KillStatus{Halted: true, Reason: "kill switch read failed"}, fmt.Errorf("gcs kill switch read %q: %w", k.key, readErr)
	}
	reason := strings.TrimSpace(string(raw))
	if reason == "" {
		reason = "halted by gcs kill switch"
	}
	return agentloops.KillStatus{Halted: true, Reason: reason}, nil
}

// TraceSink implements agentloops.TraceSink by flushing immutable create-only
// JSONL segment objects (DoesNotExist: true) keyed with a per-sink nonce.
// Designed around GCS's 1-write/sec per-object limit and Cloud Run Jobs'
// 10-second SIGTERM grace window.
type TraceSink struct {
	mu            sync.Mutex
	bucket        *storage.BucketHandle
	keyPrefix     string
	nonce         string
	segmentBytes  int
	segmentEvents int
	buf           bytes.Buffer
	events        int
	part          int
	closed        bool
}

// NewTraceSink creates a segmented create-only JSONL TraceSink for runID.
func NewTraceSink(client *storage.Client, bucket, runID string, opts ...Option) (*TraceSink, error) {
	bh, err := validateBase(client, bucket)
	if err != nil {
		return nil, err
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, err
	}
	runID = strings.TrimSpace(runID)
	if err := validateRelativeKey(runID); err != nil {
		return nil, fmt.Errorf("invalid runID: %w", err)
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("trace sink nonce: %w", err)
	}
	day := cfg.now().UTC().Format("2006/01/02")
	return &TraceSink{
		bucket:        bh,
		keyPrefix:     joinPrefix(cfg.prefix, "traces/"+day+"/"+runID),
		nonce:         hex.EncodeToString(rnd[:]),
		segmentBytes:  cfg.segmentBytes,
		segmentEvents: cfg.segmentEvents,
	}, nil
}

// Emit buffers event as JSONL and flushes a create-only segment when thresholds are reached.
func (t *TraceSink) Emit(ctx context.Context, event agentloops.TraceEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	line, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal trace event: %w", err)
	}
	line = append(line, '\n')

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrSinkClosed
	}
	t.buf.Write(line)
	t.events++
	if t.buf.Len() >= t.segmentBytes || t.events >= t.segmentEvents {
		return t.flushLocked(ctx)
	}
	return nil
}

// Close flushes remaining buffered events into a final segment and marks the sink closed.
// On flush error, the buffered tail is retained so Close remains retryable.
func (t *TraceSink) Close(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	if t.buf.Len() > 0 {
		if err := t.flushLocked(ctx); err != nil {
			return err
		}
	}
	t.closed = true
	return nil
}

func (t *TraceSink) flushLocked(ctx context.Context) error {
	payload := bytes.Clone(t.buf.Bytes())
	for attempt := range 2 {
		nextPart := t.part + 1
		key := fmt.Sprintf("%s/%s-part-%06d.jsonl", t.keyPrefix, t.nonce, nextPart)

		w := t.bucket.Object(key).If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
		w.ChunkSize = 0
		w.ContentType = "application/x-ndjson"
		if _, err := w.Write(payload); err != nil {
			_ = w.Close()
			if attempt == 0 && isPreconditionConflict(err, false) {
				t.part = nextPart
				continue
			}
			return fmt.Errorf("gcs write trace segment %q: %w", key, err)
		}
		if err := w.Close(); err != nil {
			if attempt == 0 && isPreconditionConflict(err, false) {
				// Previous flush committed on GCS before its response was lost;
				// advance past the committed part number so future flushes proceed.
				t.part = nextPart
				continue
			}
			return fmt.Errorf("gcs flush trace segment %q: %w", key, err)
		}
		t.part = nextPart
		t.buf.Reset()
		t.events = 0
		return nil
	}
	return fmt.Errorf("gcs flush trace segment %q: repeated precondition conflict", t.keyPrefix)
}

// FactStore implements agentloops.FactStore using sharded create-only JSONL objects
// (DoesNotExist: true) to avoid GCS's 1-write/sec per-object limit under concurrent sweeps.
type FactStore struct {
	bucket *storage.BucketHandle
	prefix string
	now    func() time.Time
}

// NewFactStore creates a sharded create-only GCS FactStore.
func NewFactStore(client *storage.Client, bucket string, opts ...Option) (*FactStore, error) {
	bh, err := validateBase(client, bucket)
	if err != nil {
		return nil, err
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, err
	}
	return &FactStore{
		bucket: bh,
		prefix: joinPrefix(cfg.prefix, "facts") + "/",
		now:    cfg.now,
	}, nil
}

// Append writes facts as one immutable create-only JSONL shard object.
func (f *FactStore) Append(ctx context.Context, facts ...agentloops.Fact) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(facts) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for i, fact := range facts {
		raw, err := json.Marshal(fact)
		if err != nil {
			return fmt.Errorf("marshal fact %d: %w", i, err)
		}
		if len(raw) >= maxFactLineBytes {
			return fmt.Errorf("fact %d has %d bytes; the limit is %d", i, len(raw), maxFactLineBytes-1)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("fact shard nonce: %w", err)
	}
	ts := f.now().UTC().Format("20060102T150405.000000000Z")
	key := fmt.Sprintf("%s%s-%s.jsonl", f.prefix, ts, hex.EncodeToString(rnd[:]))

	w := f.bucket.Object(key).If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	w.ChunkSize = 0
	w.ContentType = "application/x-ndjson"
	if _, err := w.Write(buf.Bytes()); err != nil {
		_ = w.Close()
		return fmt.Errorf("gcs write fact shard %q: %w", key, err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("gcs append fact shard %q: %w", key, err)
	}
	return nil
}

// Query lists fact shards in lexical UTC key order and returns facts matching q.
func (f *FactStore) Query(ctx context.Context, q agentloops.FactQuery) ([]agentloops.Fact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var idSet map[string]struct{}
	if len(q.IDs) > 0 {
		idSet = make(map[string]struct{}, len(q.IDs))
		for _, id := range q.IDs {
			idSet[id] = struct{}{}
		}
	}

	var out []agentloops.Fact
	it := f.bucket.Objects(ctx, &storage.Query{Prefix: f.prefix})
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("gcs list facts: %w", err)
		}
		if !strings.HasSuffix(attrs.Name, ".jsonl") {
			continue
		}
		shardFacts, err := f.readShard(ctx, attrs.Name)
		if err != nil {
			return nil, err
		}
		for _, fact := range shardFacts {
			if !matchesFactQuery(fact, q, idSet) {
				continue
			}
			out = append(out, fact)
			if q.Limit > 0 && len(out) >= q.Limit {
				return out, nil
			}
		}
	}
	return out, nil
}

func (f *FactStore) readShard(ctx context.Context, key string) ([]agentloops.Fact, error) {
	r, err := f.bucket.Object(key).NewReader(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcs read fact shard %q: %w", key, err)
	}
	defer func() { _ = r.Close() }()

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxFactLineBytes)
	var facts []agentloops.Fact
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var fact agentloops.Fact
		if err := json.Unmarshal(line, &fact); err != nil {
			return nil, fmt.Errorf("decode fact in %q: %w", key, err)
		}
		facts = append(facts, fact)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan fact shard %q: %w", key, err)
	}
	return facts, nil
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
