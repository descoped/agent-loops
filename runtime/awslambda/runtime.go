// Package awslambda provides a zero-dependency AWS Lambda custom runtime
// (provided.al2023) runner and signal-interruption helper for agent-loops.
//
// AWS Lambda custom runtimes do not receive SIGTERM unless an external
// extension is registered. Run translates each invocation's
// Lambda-Runtime-Deadline-Ms header into context.WithDeadlineCause(...,
// agentloops.ErrInterrupted) minus a configurable shutdown margin so loops stop
// cleanly with StopInterrupted and flush traces/metrics before Lambda freezes
// the execution environment.
package awslambda

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	agentloops "github.com/descoped/agent-loops"
)

const (
	// DefaultShutdownMargin is subtracted from Lambda-Runtime-Deadline-Ms so
	// handlers have time to flush TraceSink segments and OTel exporters before
	// Lambda freezes the execution environment. Against slow storage RunLoop
	// needs up to 10 s after an interrupt, and lifecycle.ReleaseRun up to 3 s
	// more: a handler that uses both should set WithShutdownMargin to 15 s and
	// a function timeout well above that.
	DefaultShutdownMargin = 5 * time.Second
	// DefaultMaxPayloadBytes matches AWS Lambda's 6 MiB synchronous payload limit.
	DefaultMaxPayloadBytes = 6 * 1024 * 1024
	// DefaultReportTimeout bounds POST /response, /error, and /init/error calls.
	DefaultReportTimeout = 10 * time.Second

	runtimeAPIVersion = "2018-06-01"
	hdrRequestID      = "Lambda-Runtime-Aws-Request-Id"
	hdrDeadlineMs     = "Lambda-Runtime-Deadline-Ms"
	hdrInvokedARN     = "Lambda-Runtime-Invoked-Function-Arn"
	hdrTraceID        = "Lambda-Runtime-Trace-Id"
	hdrErrorType      = "Lambda-Runtime-Function-Error-Type"
)

// Invocation holds metadata and raw JSON payload for a single Lambda event.
//
// Run intentionally surfaces Lambda-Runtime-Trace-Id in TraceID without mutating
// process-global _X_AMZN_TRACE_ID environment state so invocations stay
// race-free; callers integrating with AWS X-Ray can propagate TraceID directly.
type Invocation struct {
	RequestID          string
	Deadline           time.Time
	InvokedFunctionARN string
	TraceID            string
	Payload            []byte
}

// Handler processes one Lambda invocation and returns a JSON response payload.
// Returned error messages are sent to the Lambda Runtime API /error endpoint,
// which passes them to the invoker, so handlers are responsible for scrubbing any
// sensitive values from returned errors. They do not appear in CloudWatch Logs:
// a handler that may be invoked asynchronously must log its own failures.
type Handler func(ctx context.Context, inv Invocation) ([]byte, error)

// Option configures Run and ReportInitError.
type Option func(*config)

type config struct {
	apiAddr         string
	shutdownMargin  time.Duration
	maxPayloadBytes int
	reportTimeout   time.Duration
	maxInvocations  int
	client          *http.Client
}

// WithAPI overrides the AWS_LAMBDA_RUNTIME_API host:port endpoint.
func WithAPI(hostPort string) Option {
	return func(c *config) {
		c.apiAddr = hostPort
	}
}

// WithShutdownMargin sets the buffer subtracted from Lambda-Runtime-Deadline-Ms
// before cancelling the invocation context with agentloops.ErrInterrupted.
// An invocation with no more time left than the margin fails with
// Runtime.TimeoutTooShort and does not reach the handler.
// A zero margin cancels at the exact Lambda deadline.
func WithShutdownMargin(d time.Duration) Option {
	return func(c *config) {
		c.shutdownMargin = d
	}
}

// WithMaxPayloadBytes sets the maximum invocation payload size read from /next.
func WithMaxPayloadBytes(n int) Option {
	return func(c *config) {
		c.maxPayloadBytes = n
	}
}

// WithReportTimeout sets the timeout for /response, /error, and /init/error calls.
func WithReportTimeout(d time.Duration) Option {
	return func(c *config) {
		c.reportTimeout = d
	}
}

// WithMaxInvocations stops Run cleanly after processing n invocations (0 = unlimited).
// Intended for deterministic tests and bounded worker lifetimes.
func WithMaxInvocations(n int) Option {
	return func(c *config) {
		c.maxInvocations = n
	}
}

// WithHTTPClient overrides the HTTP client used to talk to the Lambda Runtime API.
// The client's Timeout should be 0 so long-polling /invocation/next does not time out.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *config) {
		c.client = hc
	}
}

// IsLambdaRuntime reports whether AWS_LAMBDA_RUNTIME_API is set in the environment.
func IsLambdaRuntime() bool {
	return strings.TrimSpace(os.Getenv("AWS_LAMBDA_RUNTIME_API")) != ""
}

// WithSignalInterrupt returns a context cancelled with agentloops.ErrInterrupted
// when any of sigs is received (defaulting to SIGTERM and os.Interrupt).
// Calling the returned cancel function unregisters the signal handler and stops
// the watcher goroutine.
func WithSignalInterrupt(parent context.Context, sigs ...os.Signal) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if len(sigs) == 0 {
		sigs = []os.Signal{syscall.SIGTERM, os.Interrupt}
	}
	ctx, cancel := context.WithCancelCause(parent)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, sigs...)
	done := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			signal.Stop(ch)
			close(done)
			cancel(nil)
		})
	}
	go func() {
		defer signal.Stop(ch)
		select {
		case <-ch:
			cancel(agentloops.ErrInterrupted)
		case <-done:
		case <-parent.Done():
		}
	}()
	return ctx, stop
}

// Run polls the AWS Lambda Runtime API until ctx is cancelled, maxInvocations
// is reached, or an unrecoverable runtime API error or handler panic occurs.
func Run(ctx context.Context, handler Handler, opts ...Option) error {
	if handler == nil {
		return errors.New("awslambda: handler must not be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, baseURL, err := resolveConfig(opts)
	if err != nil {
		return err
	}

	for count := 0; cfg.maxInvocations == 0 || count < cfg.maxInvocations; count++ {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		inv, tooLarge, err := fetchNext(ctx, cfg.client, baseURL, cfg.maxPayloadBytes)
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return err
		}
		if tooLarge {
			repErr := postRuntimeError(ctx, cfg, baseURL+"/invocation/"+url.PathEscape(inv.RequestID)+"/error",
				"PayloadTooLarge", fmt.Sprintf("invocation payload exceeded %d bytes", cfg.maxPayloadBytes))
			if repErr != nil {
				return repErr
			}
			continue
		}

		if remaining := time.Until(inv.Deadline); !inv.Deadline.IsZero() && remaining <= cfg.shutdownMargin {
			// Every run would end as interrupted before it started. The handler cannot log this, so Run does.
			msg := fmt.Sprintf("%s left before the Lambda deadline, not more than the shutdown margin of %s: raise the function timeout",
				remaining.Round(time.Millisecond), cfg.shutdownMargin)
			_, _ = fmt.Fprintf(os.Stderr, "awslambda: request %s: %s\n", inv.RequestID, msg)
			if err := postRuntimeError(ctx, cfg, baseURL+"/invocation/"+url.PathEscape(inv.RequestID)+"/error",
				"Runtime.TimeoutTooShort", msg); err != nil {
				return err
			}
			continue
		}

		res, herr, panicked := invokeHandler(ctx, cfg.shutdownMargin, inv, handler)
		if panicked {
			_ = postRuntimeError(ctx, cfg, baseURL+"/invocation/"+url.PathEscape(inv.RequestID)+"/error",
				"Runtime.HandlerPanic", "handler panicked")
			return errors.New("awslambda: handler panicked")
		}
		if herr != nil {
			if err := postRuntimeError(ctx, cfg, baseURL+"/invocation/"+url.PathEscape(inv.RequestID)+"/error",
				"FunctionError", herr.Error()); err != nil {
				return err
			}
			continue
		}
		if len(res) > cfg.maxPayloadBytes {
			if err := postRuntimeError(ctx, cfg, baseURL+"/invocation/"+url.PathEscape(inv.RequestID)+"/error",
				"Runtime.ResponseTooLarge", fmt.Sprintf("invocation response exceeded %d bytes", cfg.maxPayloadBytes)); err != nil {
				return err
			}
			continue
		}
		if err := postInvocationResponse(ctx, cfg, baseURL+"/invocation/"+url.PathEscape(inv.RequestID)+"/response", res); err != nil {
			return err
		}
	}
	return nil
}

// ReportInitError posts a startup failure to /2018-06-01/runtime/init/error.
func ReportInitError(ctx context.Context, initErr error, opts ...Option) error {
	if initErr == nil {
		return errors.New("awslambda: initErr must not be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, baseURL, err := resolveConfig(opts)
	if err != nil {
		return err
	}
	return postRuntimeError(ctx, cfg, baseURL+"/init/error", "Runtime.InitError", initErr.Error())
}

func resolveConfig(opts []Option) (config, string, error) {
	cfg := config{
		apiAddr:         os.Getenv("AWS_LAMBDA_RUNTIME_API"),
		shutdownMargin:  DefaultShutdownMargin,
		maxPayloadBytes: DefaultMaxPayloadBytes,
		reportTimeout:   DefaultReportTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.shutdownMargin < 0 {
		return config{}, "", errors.New("awslambda: shutdownMargin must be non-negative")
	}
	if cfg.maxPayloadBytes <= 0 {
		return config{}, "", errors.New("awslambda: maxPayloadBytes must be positive")
	}
	if cfg.reportTimeout <= 0 {
		return config{}, "", errors.New("awslambda: reportTimeout must be positive")
	}
	if cfg.maxInvocations < 0 {
		return config{}, "", errors.New("awslambda: maxInvocations must be non-negative")
	}
	addr, err := validateRuntimeAPI(cfg.apiAddr)
	if err != nil {
		return config{}, "", err
	}
	if cfg.client == nil {
		cfg.client = &http.Client{
			Transport: &http.Transport{
				// Never route local Lambda Runtime API calls through HTTP_PROXY.
				Proxy: nil,
			},
		}
	}
	return cfg, "http://" + addr + "/" + runtimeAPIVersion + "/runtime", nil
}

func validateRuntimeAPI(raw string) (string, error) {
	addr := strings.TrimSpace(raw)
	if addr == "" {
		return "", errors.New("awslambda: AWS_LAMBDA_RUNTIME_API is empty")
	}
	if strings.Contains(addr, "://") || strings.ContainsAny(addr, "/?#@ \t\r\n") {
		return "", fmt.Errorf("awslambda: invalid runtime API address %q", raw)
	}
	u, err := url.Parse("http://" + addr)
	if err != nil || u.Host != addr || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("awslambda: invalid runtime API address %q", raw)
	}
	return addr, nil
}

func fetchNext(ctx context.Context, client *http.Client, baseURL string, maxBytes int) (Invocation, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/invocation/next", nil)
	if err != nil {
		return Invocation{}, false, fmt.Errorf("awslambda: build /next request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return Invocation{}, false, fmt.Errorf("awslambda: poll /next: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return Invocation{}, false, fmt.Errorf("awslambda: /next returned HTTP %d", resp.StatusCode)
	}

	reqID := strings.TrimSpace(resp.Header.Get(hdrRequestID))
	if reqID == "" || strings.ContainsAny(reqID, "/\\?#\r\n") {
		return Invocation{}, false, fmt.Errorf("awslambda: invalid or missing %s header", hdrRequestID)
	}

	inv := Invocation{
		RequestID:          reqID,
		InvokedFunctionARN: resp.Header.Get(hdrInvokedARN),
		TraceID:            resp.Header.Get(hdrTraceID),
	}
	if rawDeadline := strings.TrimSpace(resp.Header.Get(hdrDeadlineMs)); rawDeadline != "" {
		ms, err := strconv.ParseInt(rawDeadline, 10, 64)
		if err != nil || ms <= 0 {
			return Invocation{}, false, fmt.Errorf("awslambda: invalid %s header %q", hdrDeadlineMs, rawDeadline)
		}
		inv.Deadline = time.UnixMilli(ms).UTC()
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return Invocation{}, false, fmt.Errorf("awslambda: read /next body: %w", err)
	}
	if len(body) > maxBytes {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return inv, true, nil
	}
	inv.Payload = body
	return inv, false, nil
}

func invokeHandler(parent context.Context, margin time.Duration, inv Invocation, handler Handler) (res []byte, herr error, panicked bool) {
	var (
		invCtx context.Context
		cancel context.CancelFunc
	)
	if !inv.Deadline.IsZero() {
		invCtx, cancel = context.WithDeadlineCause(parent, inv.Deadline.Add(-margin), agentloops.ErrInterrupted)
	} else {
		invCtx, cancel = context.WithCancel(parent)
	}
	defer cancel()

	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	res, herr = handler(invCtx, inv)
	return res, herr, false
}

func postInvocationResponse(parent context.Context, cfg config, endpoint string, payload []byte) error {
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	postCtx, cancel := context.WithTimeout(context.WithoutCancel(parent), cfg.reportTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(postCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("awslambda: build /response request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cfg.client.Do(req)
	if err != nil {
		return fmt.Errorf("awslambda: post /response: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("awslambda: /response returned HTTP %d", resp.StatusCode)
	}
	return nil
}

type runtimeErrorPayload struct {
	ErrorMessage string `json:"errorMessage"`
	ErrorType    string `json:"errorType"`
}

func postRuntimeError(parent context.Context, cfg config, endpoint, errType, msg string) error {
	if strings.TrimSpace(msg) == "" {
		msg = errType
	}
	body, err := json.Marshal(runtimeErrorPayload{
		ErrorMessage: msg,
		ErrorType:    errType,
	})
	if err != nil {
		return fmt.Errorf("awslambda: marshal error payload: %w", err)
	}
	postCtx, cancel := context.WithTimeout(context.WithoutCancel(parent), cfg.reportTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(postCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("awslambda: build error request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(hdrErrorType, errType)
	resp, err := cfg.client.Do(req)
	if err != nil {
		return fmt.Errorf("awslambda: post error: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("awslambda: error endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}
