// Package s3 provides pure-Go AWS S3 and Cloudflare R2 implementations of the
// agentloops StateStore, FactStore, TraceSink, and KillSwitch ports using
// native server-side conditional writes (If-None-Match / If-Match).
package s3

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
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	agentloops "github.com/descoped/agent-loops"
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
var ErrSinkClosed = errors.New("s3 trace sink closed")

// Client is the narrow S3 API subset satisfied directly by *s3.Client.
type Client interface {
	GetObject(ctx context.Context, params *awss3.GetObjectInput, optFns ...func(*awss3.Options)) (*awss3.GetObjectOutput, error)
	PutObject(ctx context.Context, params *awss3.PutObjectInput, optFns ...func(*awss3.Options)) (*awss3.PutObjectOutput, error)
	ListObjectsV2(ctx context.Context, params *awss3.ListObjectsV2Input, optFns ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error)
}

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

// Option configures S3 adapters.
type Option func(*config)

// WithPrefix scopes state, fact, and trace objects under a bucket key prefix.
func WithPrefix(prefix string) Option {
	return func(c *config) { c.prefix = prefix }
}

// WithMaxDocumentBytes bounds StateStore document size for single-part PutObject CAS.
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

// WithCheckTimeout bounds each KillSwitch GetObject call.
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

// singleAttempt disables SDK retries for a conditional write. A retry after a lost response would report the successful
// write as a conflict.
func singleAttempt(o *awss3.Options) { o.RetryMaxAttempts = 1 }

func validateBase(client Client, bucket string) (string, error) {
	if client == nil {
		return "", errors.New("s3 client must not be nil")
	}
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return "", errors.New("s3 bucket must not be empty")
	}
	return bucket, nil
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

// StateStore implements agentloops.StateStore using single-part S3/R2 conditional PutObject.
// Document.Version holds the exact server ETag.
type StateStore struct {
	client      Client
	bucket      string
	prefix      string
	maxDocBytes int
}

// NewStateStore constructs an S3/R2 CAS StateStore backed by client and bucket.
func NewStateStore(client Client, bucket string, opts ...Option) (*StateStore, error) {
	b, err := validateBase(client, bucket)
	if err != nil {
		return nil, err
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, err
	}
	return &StateStore{client: client, bucket: b, prefix: cfg.prefix, maxDocBytes: cfg.maxDocBytes}, nil
}

// Load retrieves key and returns its bytes and exact server ETag as Document.Version.
func (s *StateStore) Load(ctx context.Context, key string) (agentloops.Document, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.Document{}, err
	}
	if err := validateRelativeKey(key); err != nil {
		return agentloops.Document{}, err
	}
	out, err := s.client.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(joinPrefix(s.prefix, "state/"+key)),
	})
	if err != nil {
		if isNoSuchKey(err) {
			return agentloops.Document{}, agentloops.ErrNotFound
		}
		return agentloops.Document{}, fmt.Errorf("s3 load %q: %w", key, err)
	}
	defer func() { _ = out.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(out.Body, int64(s.maxDocBytes)+1))
	if err != nil {
		return agentloops.Document{}, fmt.Errorf("s3 read %q: %w", key, err)
	}
	if len(data) > s.maxDocBytes {
		return agentloops.Document{}, fmt.Errorf("s3 document %q exceeds max size %d bytes", key, s.maxDocBytes)
	}
	ver := aws.ToString(out.ETag)
	if ver == "" {
		return agentloops.Document{}, fmt.Errorf("s3 load %q returned empty ETag", key)
	}
	return agentloops.Document{Key: key, Content: data, Version: ver}, nil
}

// Save atomically creates (Version == "") or CAS-updates (Version != "") doc via single-part PutObject.
// HTTP 412 (PreconditionFailed), HTTP 409 (ConditionalRequestConflict), and HTTP 404 on a non-empty
// Version all map to agentloops.ErrVersionConflict.
func (s *StateStore) Save(ctx context.Context, doc agentloops.Document) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateRelativeKey(doc.Key); err != nil {
		return "", err
	}
	if len(doc.Content) > s.maxDocBytes {
		return "", fmt.Errorf("s3 document %q size %d exceeds max %d bytes", doc.Key, len(doc.Content), s.maxDocBytes)
	}
	content := bytes.Clone(doc.Content)
	if content == nil {
		content = []byte{}
	}
	in := &awss3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(joinPrefix(s.prefix, "state/"+doc.Key)),
		Body:          bytes.NewReader(content),
		ContentLength: aws.Int64(int64(len(content))),
	}
	if doc.Version == "" {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = aws.String(doc.Version)
	}
	out, err := s.client.PutObject(ctx, in, singleAttempt)
	if err != nil {
		if isCASConflict(err, doc.Version != "") {
			return "", agentloops.ErrVersionConflict
		}
		return "", fmt.Errorf("s3 save %q: %w", doc.Key, err)
	}
	ver := aws.ToString(out.ETag)
	if ver == "" {
		return "", fmt.Errorf("s3 save %q returned empty ETag", doc.Key)
	}
	return ver, nil
}

// KillSwitch polls a single sentinel object in S3/R2. Deploy it under a prefix where
// the agent runtime IAM role grants s3:GetObject plus s3:ListBucket scoped with an
// s3:prefix condition to the sentinel key (never PutObject or DeleteObject), so S3
// returns 404 NoSuchKey rather than 403 AccessDenied when the sentinel is absent.
// WithPrefix applies to key (default resolves to <prefix>/control/KILLSWITCH).
type KillSwitch struct {
	client       Client
	bucket       string
	key          string
	checkTimeout time.Duration
}

// NewKillSwitch constructs an S3/R2 sentinel-object KillSwitch.
// If key is empty, DefaultKillSwitchKey ("control/KILLSWITCH") is used.
func NewKillSwitch(client Client, bucket, key string, opts ...Option) (*KillSwitch, error) {
	b, err := validateBase(client, bucket)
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
	return &KillSwitch{client: client, bucket: b, key: joinPrefix(cfg.prefix, key), checkTimeout: cfg.checkTimeout}, nil
}

// Check performs a direct GetObject on the sentinel key.
// Only error code NoSuchKey means running; 200 OK means halted; any other error
// (including 404 NoSuchBucket, 403 AccessDenied, 5xx, or timeout) returns an error
// so agentloops.CheckKillSwitch fails closed as halted.
func (k *KillSwitch) Check(ctx context.Context) (agentloops.KillStatus, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.KillStatus{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, k.checkTimeout)
	defer cancel()

	out, err := k.client.GetObject(cctx, &awss3.GetObjectInput{
		Bucket: aws.String(k.bucket),
		Key:    aws.String(k.key),
	})
	if err != nil {
		if isNoSuchKey(err) {
			return agentloops.KillStatus{}, nil
		}
		return agentloops.KillStatus{}, fmt.Errorf("s3 kill switch check: %w", err)
	}
	defer func() { _ = out.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(out.Body, maxKillSwitchReasonBytes))
	if err != nil {
		return agentloops.KillStatus{}, fmt.Errorf("s3 kill switch read: %w", err)
	}
	return agentloops.KillStatus{
		Halted: true,
		Reason: cmp.Or(strings.TrimSpace(string(raw)), "kill switch active"),
	}, nil
}

// TraceSink buffers JSONL trace events and flushes immutable create-only segment objects
// on byte/event thresholds and on Close so Spot/serverless preemption preserves prior turns.
// Each sink instance generates a unique nonce in its segment prefix so resumed attempts
// sharing the same runID never collide with earlier segments.
type TraceSink struct {
	client        Client
	bucket        string
	keyPrefix     string
	nonce         string
	segmentBytes  int
	segmentEvents int

	mu     sync.Mutex
	buf    bytes.Buffer
	events int
	part   int
	closed bool
}

// NewTraceSink creates a segmented create-only JSONL TraceSink for runID.
func NewTraceSink(client Client, bucket, runID string, opts ...Option) (*TraceSink, error) {
	b, err := validateBase(client, bucket)
	if err != nil {
		return nil, err
	}
	runID = strings.TrimSpace(runID)
	if err := validateRelativeKey(runID); err != nil {
		return nil, fmt.Errorf("invalid runID: %w", err)
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, err
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("trace sink nonce: %w", err)
	}
	day := cfg.now().UTC().Format("2006/01/02")
	return &TraceSink{
		client:        client,
		bucket:        b,
		keyPrefix:     joinPrefix(cfg.prefix, "traces/"+day+"/"+runID),
		nonce:         hex.EncodeToString(rnd[:]),
		segmentBytes:  cfg.segmentBytes,
		segmentEvents: cfg.segmentEvents,
	}, nil
}

// Emit buffers event as a JSONL line and flushes an immutable segment when thresholds are reached.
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

// Close flushes any remaining buffered events into a final segment and marks the sink closed.
// If the final flush fails, the buffered tail is retained and Close remains retryable.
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
		// No singleAttempt: the client may retry, because a 412 after a lost response is handled below.
		_, err := t.client.PutObject(ctx, &awss3.PutObjectInput{
			Bucket:        aws.String(t.bucket),
			Key:           aws.String(key),
			Body:          bytes.NewReader(payload),
			ContentLength: aws.Int64(int64(len(payload))),
			ContentType:   aws.String("application/x-ndjson"),
			IfNoneMatch:   aws.String("*"),
		})
		if apiErr, ok := errors.AsType[smithy.APIError](err); ok && attempt == 0 && apiErr.ErrorCode() == "PreconditionFailed" {
			// The nonce makes the key this sink's own: an earlier flush was committed on S3 and its
			// response was lost. Go on to the next part; events of the lost flush may be written twice.
			t.part = nextPart
			continue
		}
		if err != nil {
			return fmt.Errorf("s3 flush trace segment %q: %w", key, err)
		}
		t.part = nextPart
		t.buf.Reset()
		t.events = 0
		return nil
	}
	return errors.New("s3 flush trace segment: repeated precondition conflict")
}

// FactStore implements agentloops.FactStore using sharded create-only JSONL objects
// so concurrent fan-out runs append without write contention.
type FactStore struct {
	client Client
	bucket string
	prefix string
	now    func() time.Time
}

// NewFactStore creates a sharded create-only S3/R2 FactStore.
func NewFactStore(client Client, bucket string, opts ...Option) (*FactStore, error) {
	b, err := validateBase(client, bucket)
	if err != nil {
		return nil, err
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, err
	}
	return &FactStore{client: client, bucket: b, prefix: joinPrefix(cfg.prefix, "facts") + "/", now: cfg.now}, nil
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
	payload := buf.Bytes()
	if _, err := f.client.PutObject(ctx, &awss3.PutObjectInput{
		Bucket:        aws.String(f.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(payload),
		ContentLength: aws.Int64(int64(len(payload))),
		ContentType:   aws.String("application/x-ndjson"),
		IfNoneMatch:   aws.String("*"),
	}, singleAttempt); err != nil {
		return fmt.Errorf("s3 append fact shard %q: %w", key, err)
	}
	return nil
}

// Query lists fact shards in UTF-8 key order (writer-clock UTC timestamp prefix, so
// cross-host ordering follows each writer's clock) and returns facts matching q.
// Each query issues one GetObject per shard.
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
	var token *string
	for {
		listOut, err := f.client.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{
			Bucket:            aws.String(f.bucket),
			Prefix:            aws.String(f.prefix),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("s3 list facts: %w", err)
		}
		for _, obj := range listOut.Contents {
			k := aws.ToString(obj.Key)
			if k == "" {
				continue
			}
			matched, err := f.readShard(ctx, k, q, idSet, q.Limit-len(out))
			if err != nil {
				return nil, err
			}
			out = append(out, matched...)
			if q.Limit > 0 && len(out) >= q.Limit {
				return out[:q.Limit], nil
			}
		}
		if !aws.ToBool(listOut.IsTruncated) || listOut.NextContinuationToken == nil {
			return out, nil
		}
		token = listOut.NextContinuationToken
	}
}

func (f *FactStore) readShard(ctx context.Context, key string, q agentloops.FactQuery, idSet map[string]struct{}, rem int) ([]agentloops.Fact, error) {
	obj, err := f.client.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String(f.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("s3 get fact shard %q: %w", key, err)
	}
	defer func() { _ = obj.Body.Close() }()

	var out []agentloops.Fact
	sc := bufio.NewScanner(obj.Body)
	sc.Buffer(make([]byte, 0, 64*1024), maxFactLineBytes)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var fact agentloops.Fact
		if err := json.Unmarshal(line, &fact); err != nil {
			return nil, fmt.Errorf("decode fact in %q: %w", key, err)
		}
		if matchesFact(fact, q, idSet) {
			out = append(out, fact)
			if q.Limit > 0 && len(out) >= rem {
				return out, nil
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan fact shard %q: %w", key, err)
	}
	return out, nil
}

func matchesFact(f agentloops.Fact, q agentloops.FactQuery, idSet map[string]struct{}) bool {
	if idSet != nil {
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

func isNoSuchKey(err error) bool {
	if _, ok := errors.AsType[*types.NoSuchKey](err); ok {
		return true
	}
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		return apiErr.ErrorCode() == "NoSuchKey"
	}
	return false
}

func isCASConflict(err error, hadVersion bool) bool {
	if hadVersion && isNoSuchKey(err) {
		return true
	}
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		switch apiErr.ErrorCode() {
		case "PreconditionFailed", "ConditionalRequestConflict":
			return true
		}
	}
	return false
}
