package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/lifecycle"
	"github.com/descoped/agent-loops/store"
	gittools "github.com/descoped/agent-loops/tools/git"
	"github.com/descoped/agent-loops/tools/workspace"
	"github.com/descoped/agent-loops/verify"
	llmclient "github.com/descoped/llm-client/go"
)

//go:embed prompts/* cassettes/*.json
var embeddedFS embed.FS

const routerConfigJSON = `{
	"profiles": [
		{"id": "anthropic", "kind": "anthropic"},
		{"id": "openai", "kind": "openai"}
	],
	"catalog": [
		{
			"provider": "anthropic",
			"id": "claude-sonnet-4-6",
			"aliases": ["maker-model"],
			"context_window": 200000,
			"max_output": 8192,
			"capabilities": ["tool_use", "structured_outputs", "streaming"]
		},
		{
			"provider": "openai",
			"id": "gpt-5.4",
			"aliases": ["checker-model"],
			"context_window": 128000,
			"max_output": 8192,
			"capabilities": ["tool_use", "structured_outputs", "streaming"]
		}
	],
	"roles": {
		"maker": {"target": "maker-model", "max_tokens": 1024, "require_tool_use": true},
		"checker": {"target": "checker-model", "max_tokens": 1024, "require_tool_use": true}
	}
}`

const (
	sampleGoMod = "module example.com/calc\n\ngo 1.26\n"
	sampleAddGo = `package calc

// Add returns the sum of a and b.
func Add(a, b int) int {
	return a + b + 1
}
`
	sampleAddTestGo = `package calc

import "testing"

func TestAdd(t *testing.T) {
	if got := Add(2, 3); got != 5 {
		t.Fatalf("Add(2, 3) = %d, want 5", got)
	}
	if got := Add(-1, 1); got != 0 {
		t.Fatalf("Add(-1, 1) = %d, want 0", got)
	}
}
`
)

var (
	goTestElapsedRe     = regexp.MustCompile(`(\t)(?:[0-9]+\.[0-9]+s|\(cached\))(\r?\n|$)`)
	goTestCaseElapsedRe = regexp.MustCompile(`\([0-9]+\.[0-9]+s\)`)
)

type maintenanceOptions struct {
	StateDir           string
	RepoDir            string
	WorktreeDir        string
	Branch             string
	IdempotencyKey     string
	RunID              string
	Now                func() time.Time
	Live               bool
	Providers          map[string]llmclient.Provider
	Credentials        map[string]*llmclient.ProviderCredential
	StreamOut          io.Writer
	NormalizeCmdOutput bool
}

type maintenanceOutcome struct {
	Result      agentloops.RunResult
	Checkpoint  lifecycle.ApprovalCheckpoint
	StateKey    string
	TracePath   string
	WorktreeDir string
}

func maintenanceArtifactSchema() *agentloops.ArtifactSchema {
	return &agentloops.ArtifactSchema{
		Name:        "code_maintenance_summary",
		Description: "Markdown summary of the code fix and test verification citing verified fact IDs.",
		Format:      "markdown",
		Schema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"content", "citations"},
			"properties": map[string]any{
				"content":   map[string]any{"type": "string"},
				"citations": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
	}
}

func parseRouterConfig(live bool) (agentloops.RouterConfig, error) {
	rc, err := agentloops.ParseRouterConfig([]byte(routerConfigJSON))
	if err != nil {
		return agentloops.RouterConfig{}, err
	}
	if live {
		maker := rc.Roles["maker"]
		maker.Stream = true
		rc.Roles["maker"] = maker
	}
	return rc, nil
}

func loadReplayProviders() (map[string]llmclient.Provider, error) {
	load := func(path string, kind llmclient.ProviderKind) (llmclient.Provider, error) {
		raw, err := fs.ReadFile(embeddedFS, path)
		if err != nil {
			return nil, fmt.Errorf("read cassette %s: %w", path, err)
		}
		var cas llmclient.LlmCassette
		if err := json.Unmarshal(raw, &cas); err != nil {
			return nil, fmt.Errorf("decode cassette %s: %w", path, err)
		}
		return llmclient.NewReplayProvider(kind, cas), nil
	}
	anth, err := load("cassettes/anthropic.json", llmclient.ProviderKindAnthropic)
	if err != nil {
		return nil, err
	}
	oai, err := load("cassettes/openai.json", llmclient.ProviderKindOpenAI)
	if err != nil {
		return nil, err
	}
	return map[string]llmclient.Provider{
		"anthropic": anth,
		"openai":    oai,
	}, nil
}

func loadLiveCredentials(getenv func(string) string) (map[string]*llmclient.ProviderCredential, error) {
	anthKey := strings.TrimSpace(getenv("ANTHROPIC_API_KEY"))
	if anthKey == "" {
		return nil, errors.New("missing ANTHROPIC_API_KEY environment variable for --live mode")
	}
	oaiKey := strings.TrimSpace(getenv("OPENAI_API_KEY"))
	if oaiKey == "" {
		return nil, errors.New("missing OPENAI_API_KEY environment variable for --live mode")
	}
	anthCred, err := llmclient.NewAPIKeyCredential(anthKey)
	if err != nil {
		return nil, fmt.Errorf("anthropic credential: %w", err)
	}
	oaiCred, err := llmclient.NewAPIKeyCredential(oaiKey)
	if err != nil {
		_ = anthCred.Close()
		return nil, fmt.Errorf("openai credential: %w", err)
	}
	return map[string]*llmclient.ProviderCredential{
		"anthropic": anthCred,
		"openai":    oaiCred,
	}, nil
}

func initSampleRepo(ctx context.Context, repoDir string) error {
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		return fmt.Errorf("mkdir repo: %w", err)
	}
	files := map[string]string{
		"go.mod":      sampleGoMod,
		"add.go":      sampleAddGo,
		"add_test.go": sampleAddTestGo,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(body), 0o600); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}

	gitEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"TMPDIR=" + os.Getenv("TMPDIR"),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Ada",
		"GIT_AUTHOR_EMAIL=ada@example.com",
		"GIT_COMMITTER_NAME=Ada",
		"GIT_COMMITTER_EMAIL=ada@example.com",
		"GIT_AUTHOR_DATE=2026-12-17T10:00:00Z",
		"GIT_COMMITTER_DATE=2026-12-17T10:00:00Z",
	}
	runGit := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = gitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	if err := runGit("init", "-b", "main"); err != nil {
		return err
	}
	if err := runGit("add", "go.mod", "add.go", "add_test.go"); err != nil {
		return err
	}
	return runGit("commit", "-m", "Initial calc package")
}

// normalizingCommandTool wraps workspace's run_command tool so go test timing
// suffixes remain deterministic under RFC 8785 cassette replay while executing
// the real `go test` binary inside the worktree.
type normalizingCommandTool struct {
	inner agentloops.Tool
}

func (t normalizingCommandTool) Definition() llmclient.ToolDefinition { return t.inner.Definition() }
func (t normalizingCommandTool) Access() agentloops.Access            { return t.inner.Access() }
func (t normalizingCommandTool) Execute(ctx context.Context, input json.RawMessage) (agentloops.ToolOutput, error) {
	out, err := t.inner.Execute(ctx, input)
	if err != nil || out.IsError {
		return out, err
	}
	out.Content = normalizeCommandJSON(out.Content)
	return out, nil
}

func normalizeCommandJSON(raw string) string {
	var payload struct {
		ExitCode  int    `json:"exit_code"`
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return raw
	}
	payload.Stdout = normalizeGoTestTiming(payload.Stdout)
	payload.Stderr = normalizeGoTestTiming(payload.Stderr)
	encoded, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	return string(encoded)
}

func normalizeGoTestTiming(s string) string {
	s = goTestElapsedRe.ReplaceAllString(s, "${1}0.000s${2}")
	s = goTestCaseElapsedRe.ReplaceAllString(s, "(0.00s)")
	return s
}

func printStreamChunk(w io.Writer) func(context.Context, string, int, llmclient.StreamingChunk) {
	return func(_ context.Context, _ string, _ int, chunk llmclient.StreamingChunk) {
		switch c := chunk.(type) {
		case llmclient.TextDeltaChunk:
			_, _ = fmt.Fprint(w, c.Text)
		case llmclient.ToolUseStartChunk:
			_, _ = fmt.Fprintf(w, "\n[tool:%s]\n", c.Name)
		}
	}
}

func runMaintenance(ctx context.Context, opts maintenanceOptions) (out maintenanceOutcome, cleanup func(context.Context) error, err error) {
	noopCleanup := func(context.Context) error { return nil }
	if opts.Now == nil {
		opts.Now = time.Now
	}

	stateStore, err := store.NewFSStateStore(filepath.Join(opts.StateDir, "state"))
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("state store: %w", err)
	}
	claim, err := lifecycle.ClaimRun(ctx, stateStore, opts.IdempotencyKey, opts.RunID, time.Hour, opts.Now)
	if err != nil {
		if errors.Is(err, lifecycle.ErrClaimed) {
			return maintenanceOutcome{
				Result: agentloops.RunResult{RunID: opts.RunID, StopReason: agentloops.StopShortCircuited},
			}, noopCleanup, nil
		}
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("claim run: %w", err)
	}
	defer func() {
		// The saved draft is this run's result; approval happens outside it. A failed run releases its key for a retry.
		end := lifecycle.CompleteRun
		if err != nil {
			end = lifecycle.ReleaseRun
		}
		err = errors.Join(err, end(ctx, stateStore, claim))
	}()

	if err := gittools.CreateWorktree(ctx, opts.RepoDir, opts.WorktreeDir, opts.Branch); err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("create worktree: %w", err)
	}
	cleanupWorktree := func(c context.Context) error {
		return gittools.RemoveWorktree(c, opts.RepoDir, opts.WorktreeDir)
	}
	removeOnErr := true
	defer func() {
		if removeOnErr {
			_ = cleanupWorktree(context.WithoutCancel(ctx))
		}
	}()

	factsPath := filepath.Join(opts.StateDir, "facts.jsonl")
	factStore, err := store.NewJSONLFactStore(factsPath)
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("fact store: %w", err)
	}
	existingFacts, err := factStore.Query(ctx, agentloops.FactQuery{})
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("query facts: %w", err)
	}
	if len(existingFacts) == 0 {
		baseTime := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		if err := factStore.Append(ctx, agentloops.Fact{
			ID:         "fact-bug-1",
			Subject:    "calc.Add",
			Predicate:  "defect",
			Object:     "Add(a, b) in add.go returns a + b + 1 instead of a + b, failing TestAdd",
			Source:     "issue-tracker",
			ObservedAt: baseTime,
		}); err != nil {
			return maintenanceOutcome{}, noopCleanup, fmt.Errorf("seed facts: %w", err)
		}
	}

	// Allowlisting `go` inside the temporary worktree is a local demo convenience,
	// not an OS sandbox; untrusted repositories require an external container or VM.
	// In --live mode, also forward GOPROXY (defaulting to "off" in run()) and GOFLAGS
	// so the demo cannot fetch external modules over the network unexpectedly.
	rwOpts := []workspace.RWOption{workspace.WithAllowedCommands("go")}
	if opts.Live {
		rwOpts = append(rwOpts, workspace.WithEnvAllowlist("GOPROXY", "GOFLAGS"))
	}
	wsRW, err := workspace.NewReadWrite(opts.WorktreeDir, false, rwOpts...)
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("open read-write workspace: %w", err)
	}
	defer func() { _ = wsRW.Close() }()

	gitRO, err := gittools.NewReadOnlyTools(opts.WorktreeDir, false)
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("open read-only git tools: %w", err)
	}

	makerTools := make([]agentloops.Tool, 0, len(wsRW.Tools())+len(gitRO.Tools()))
	for _, tool := range wsRW.Tools() {
		if opts.NormalizeCmdOutput && tool.Definition().Name == "run_command" {
			makerTools = append(makerTools, normalizingCommandTool{inner: tool})
			continue
		}
		makerTools = append(makerTools, tool)
	}
	makerTools = append(makerTools, gitRO.Tools()...)

	rc, err := parseRouterConfig(opts.Live)
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("router config: %w", err)
	}
	tracePath := filepath.Join(opts.StateDir, "trace-"+opts.RunID+".jsonl")
	traceSink, err := store.NewJSONLTraceSink(tracePath)
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("trace sink: %w", err)
	}

	var router *agentloops.Router
	if opts.Live {
		router, err = agentloops.NewRouter(rc, opts.Credentials, traceSink, opts.RunID)
	} else {
		router, err = agentloops.NewRouterFromProviders(rc, opts.Providers, traceSink, opts.RunID)
	}
	if err != nil {
		_ = traceSink.Close(ctx)
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("router: %w", err)
	}
	defer func() { _ = router.Close() }()

	makerInstructions, err := agentloops.LoadTrustedFS(embeddedFS, "prompts/maker.txt")
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("maker prompt: %w", err)
	}
	checkerInstructions, err := agentloops.LoadTrustedFS(embeddedFS, "prompts/checker.txt")
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("checker prompt: %w", err)
	}

	// Checker receives ONLY read-only git inspection tools (git_status, git_diff, git_log).
	checker, err := verify.NewChecker(verify.CheckerConfig{
		Name:         "checker",
		Router:       router,
		TurnSelector: agentloops.StaticTurn("checker", 1024),
		Instructions: checkerInstructions,
		Tools:        gitRO.Tools(),
	})
	if err != nil {
		return maintenanceOutcome{}, noopCleanup, fmt.Errorf("checker: %w", err)
	}

	var onChunk func(context.Context, string, int, llmclient.StreamingChunk)
	if opts.Live && opts.StreamOut != nil {
		onChunk = printStreamChunk(opts.StreamOut)
	}

	killSwitch := store.NewFileKillSwitch(filepath.Join(opts.StateDir, "KILL"))
	res := agentloops.RunVerified(ctx, agentloops.VerifiedConfig{
		Maker: agentloops.LoopConfig{
			Name:           "local-code-maintenance",
			Router:         router,
			TurnSelector:   agentloops.StaticTurn("maker", 1024),
			Tools:          makerTools,
			ArtifactSchema: maintenanceArtifactSchema(),
			Budget: agentloops.Budget{
				MaxTurns:       16,
				MaxTotalTokens: 64000,
				MaxWallClock:   agentloops.Duration(2 * time.Minute),
				MaxRevisions:   1,
				CheckerReserve: agentloops.Reserve{Tokens: 8000, Turns: 4},
			},
			KillSwitch:    killSwitch,
			TraceSink:     traceSink,
			TraceRequired: true,
			OnChunk:       onChunk,
		},
		Verifiers: []agentloops.Verifier{
			verify.NewFactVerifier(verify.WithRequireCitations(true)),
			checker,
		},
		Facts:     factStore,
		NeedsGate: true,
	}, agentloops.RunRequest{
		RunID:          opts.RunID,
		IdempotencyKey: opts.IdempotencyKey,
		Prompt: agentloops.Prompt{
			Instructions: makerInstructions,
			Task:         "Bug report (fact-bug-1): Add(a, b) in add.go has an off-by-one bug. Inspect add.go, fix it with edit_file, run `go test -count=1 ./...` with run_command, and return a concise markdown summary artifact citing fact-bug-1.",
		},
	})
	if res.StopReason != agentloops.StopNeedsApproval {
		var runErr error
		if res.Err != nil {
			runErr = fmt.Errorf("expected StopNeedsApproval, got %s: %w", res.StopReason, res.Err)
		} else {
			runErr = fmt.Errorf("expected StopNeedsApproval, got %s", res.StopReason)
		}
		return maintenanceOutcome{Result: res, TracePath: tracePath, WorktreeDir: opts.WorktreeDir}, noopCleanup, runErr
	}

	stateKey := "maintenance/" + opts.IdempotencyKey + ".md"
	ver, err := stateStore.Save(ctx, agentloops.Document{
		Key:     stateKey,
		Content: []byte(res.Artifact.Content),
	})
	if err != nil {
		return maintenanceOutcome{Result: res, TracePath: tracePath, WorktreeDir: opts.WorktreeDir}, noopCleanup,
			fmt.Errorf("save maintenance summary: %w", err)
	}
	ts := opts.Now().UTC()
	cp := lifecycle.ApprovalCheckpoint{
		RunID:          opts.RunID,
		IdempotencyKey: opts.IdempotencyKey,
		ArtifactHash:   lifecycle.HashArtifact(res.Artifact),
		StateKey:       stateKey,
		StateVersion:   ver,
		CreatedAt:      ts,
		ExpiresAt:      ts.Add(24 * time.Hour),
	}
	cpBytes, err := json.Marshal(cp)
	if err != nil {
		return maintenanceOutcome{Result: res, TracePath: tracePath, WorktreeDir: opts.WorktreeDir}, noopCleanup,
			fmt.Errorf("marshal checkpoint: %w", err)
	}
	if _, err := stateStore.Save(ctx, agentloops.Document{
		Key:     "checkpoints/" + opts.RunID + ".json",
		Content: cpBytes,
	}); err != nil {
		return maintenanceOutcome{Result: res, TracePath: tracePath, WorktreeDir: opts.WorktreeDir}, noopCleanup,
			fmt.Errorf("save checkpoint: %w", err)
	}

	removeOnErr = false
	return maintenanceOutcome{
		Result:      res,
		Checkpoint:  cp,
		StateKey:    stateKey,
		TracePath:   tracePath,
		WorktreeDir: opts.WorktreeDir,
	}, cleanupWorktree, nil
}

func run() int {
	live := flag.Bool("live", false, "run against live Anthropic and OpenAI APIs using ANTHROPIC_API_KEY and OPENAI_API_KEY with streaming enabled")
	flag.Parse()

	ctx := context.Background()
	tmp, err := os.MkdirTemp("", "agent-loops-maintenance-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "temp dir: %v\n", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	repoDir := filepath.Join(tmp, "repo")
	worktreeDir := filepath.Join(tmp, "worktree")
	if err := initSampleRepo(ctx, repoDir); err != nil {
		fmt.Fprintf(os.Stderr, "init sample repo: %v\n", err)
		return 1
	}

	opts := maintenanceOptions{
		StateDir:       filepath.Join(tmp, "state"),
		RepoDir:        repoDir,
		WorktreeDir:    worktreeDir,
		Branch:         "fix/add-off-by-one",
		IdempotencyKey: "maintenance-calc-add-1",
		RunID:          "run-maintenance-1",
		Now:            time.Now,
		Live:           *live,
	}
	if *live {
		if os.Getenv("GOPROXY") == "" {
			_ = os.Setenv("GOPROXY", "off")
		}
		creds, err := loadLiveCredentials(os.Getenv)
		if err != nil {
			fmt.Fprintf(os.Stderr, "live credentials: %v\n", err)
			return 1
		}
		// Ensure credentials are wiped even if runMaintenance fails before NewRouter.
		defer func() {
			for _, c := range creds {
				_ = c.Close()
			}
		}()
		opts.Credentials = creds
		opts.StreamOut = os.Stdout
	} else {
		providers, err := loadReplayProviders()
		if err != nil {
			fmt.Fprintf(os.Stderr, "load cassettes: %v\n", err)
			return 1
		}
		opts.Providers = providers
		opts.NormalizeCmdOutput = true
	}

	out, cleanup, err := runMaintenance(ctx, opts)
	defer func() { _ = cleanup(ctx) }()
	if err != nil {
		fmt.Fprintf(os.Stderr, "maintenance failed: %v\n", err)
		return 1
	}
	if *live {
		fmt.Println()
	}
	fmt.Printf("stop=%s turns=%d tool_calls=%d checkpoint=%s\n%s\n",
		out.Result.StopReason, out.Result.Usage.Turns, out.Result.Usage.ToolCalls, out.Checkpoint.ArtifactHash[:12], out.Result.Artifact.Content)
	return 0
}

func main() {
	os.Exit(run())
}
