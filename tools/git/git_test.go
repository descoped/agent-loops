package git_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agentloops "github.com/descoped/agent-loops"
	"github.com/descoped/agent-loops/tools/git"
)

func toolByName(t *testing.T, tools []agentloops.Tool, name string) agentloops.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Definition().Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Ada",
		"GIT_AUTHOR_EMAIL=ada@example.com",
		"GIT_COMMITTER_NAME=Ada",
		"GIT_COMMITTER_EMAIL=ada@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("hello Ada\n"), 0o600); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	runGit(t, dir, "add", "a.txt", "b.txt")
	runGit(t, dir, "commit", "-m", "initial commit")
	return dir
}

func TestWorktreeLifecycle(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	wtParent := t.TempDir()

	// Create a worktree on a new branch.
	wt1 := filepath.Join(wtParent, "wt-new")
	if err := git.CreateWorktree(ctx, repo, wt1, "feat/wt-new"); err != nil {
		t.Fatalf("CreateWorktree new branch: %v", err)
	}
	gotBranch := strings.TrimSpace(runGit(t, wt1, "rev-parse", "--abbrev-ref", "HEAD"))
	if gotBranch != "feat/wt-new" {
		t.Fatalf("worktree branch = %q, want feat/wt-new", gotBranch)
	}

	// Dirty the worktree and verify RemoveWorktree forcibly removes it.
	if err := os.WriteFile(filepath.Join(wt1, "dirty.txt"), []byte("untracked"), 0o600); err != nil {
		t.Fatalf("write dirty: %v", err)
	}
	if err := git.RemoveWorktree(ctx, repo, wt1); err != nil {
		t.Fatalf("RemoveWorktree dirty: %v", err)
	}
	if _, err := os.Stat(wt1); !os.IsNotExist(err) {
		t.Fatalf("worktree dir %s still exists after removal (err=%v)", wt1, err)
	}

	// Create a worktree checking out the existing local branch.
	wt2 := filepath.Join(wtParent, "wt-existing")
	if err := git.CreateWorktree(ctx, repo, wt2, "feat/wt-new"); err != nil {
		t.Fatalf("CreateWorktree existing branch: %v", err)
	}
	gotBranch = strings.TrimSpace(runGit(t, wt2, "rev-parse", "--abbrev-ref", "HEAD"))
	if gotBranch != "feat/wt-new" {
		t.Fatalf("existing branch worktree = %q, want feat/wt-new", gotBranch)
	}
	if err := git.RemoveWorktree(ctx, repo, wt2); err != nil {
		t.Fatalf("RemoveWorktree wt2: %v", err)
	}

	// Create a detached HEAD worktree when branch is empty.
	wt3 := filepath.Join(wtParent, "wt-detached")
	if err := git.CreateWorktree(ctx, repo, wt3, ""); err != nil {
		t.Fatalf("CreateWorktree detached: %v", err)
	}
	gotBranch = strings.TrimSpace(runGit(t, wt3, "rev-parse", "--abbrev-ref", "HEAD"))
	if gotBranch != "HEAD" {
		t.Fatalf("detached worktree HEAD = %q, want HEAD", gotBranch)
	}
	if err := git.RemoveWorktree(ctx, repo, wt3); err != nil {
		t.Fatalf("RemoveWorktree wt3: %v", err)
	}

	// Hooks of the repository do not run.
	hookRan := filepath.Join(wtParent, "hook-ran")
	hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
	if err := os.MkdirAll(filepath.Dir(hook), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+hookRan+"'\n"), 0o700); err != nil { //nolint:gosec // a hook must be executable
		t.Fatal(err)
	}
	if err := git.CreateWorktree(ctx, repo, filepath.Join(wtParent, "wt-hook"), "feat/hook"); err != nil {
		t.Fatalf("CreateWorktree with a hook: %v", err)
	}
	if _, err := os.Stat(hookRan); !os.IsNotExist(err) {
		t.Fatalf("the post-checkout hook ran (err=%v)", err)
	}

	// Reject flag-injection and invalid branch names.
	for _, badBranch := range []string{"-f", "--orphan", "bad..branch", "has space"} {
		if err := git.CreateWorktree(ctx, repo, filepath.Join(wtParent, "bad"), badBranch); err == nil {
			t.Errorf("CreateWorktree(%q) unexpectedly succeeded", badBranch)
		}
	}
}

func TestReadOnlyToolsAccessAndSchemas(t *testing.T) {
	repo := initTestRepo(t)

	trusted, err := git.NewReadOnlyTools(repo, false)
	if err != nil {
		t.Fatalf("NewReadOnlyTools trusted: %v", err)
	}
	if trusted.Access() != 0 || !trusted.Access().IsReadOnly() {
		t.Fatalf("trusted Access() = %v, want 0 (read-only)", trusted.Access())
	}
	if len(trusted.Tools()) != 3 {
		t.Fatalf("expected 3 git tools, got %d", len(trusted.Tools()))
	}
	for _, tool := range trusted.Tools() {
		if tool.Access() != 0 || !tool.Access().IsReadOnly() {
			t.Fatalf("trusted tool %q Access() = %v, want 0", tool.Definition().Name, tool.Access())
		}
		schema, ok := tool.Definition().InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("tool %q InputSchema is %T, want map[string]any", tool.Definition().Name, tool.Definition().InputSchema)
		}
		if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
			t.Fatalf("tool %q must set additionalProperties: false, got %+v", tool.Definition().Name, schema)
		}
	}

	untrusted, err := git.NewReadOnlyTools(repo, true)
	if err != nil {
		t.Fatalf("NewReadOnlyTools untrusted: %v", err)
	}
	if untrusted.Access() != agentloops.AccessUntrustedInput || !untrusted.Access().IsReadOnly() {
		t.Fatalf("untrusted Access() = %v, want AccessUntrustedInput (read-only)", untrusted.Access())
	}
	for _, tool := range untrusted.Tools() {
		if tool.Access() != agentloops.AccessUntrustedInput || !tool.Access().IsReadOnly() {
			t.Fatalf("untrusted tool %q Access() = %v, want AccessUntrustedInput", tool.Definition().Name, tool.Access())
		}
	}

	// Unknown JSON fields rejected cleanly.
	statusTool := toolByName(t, trusted.Tools(), "git_status")
	out, err := statusTool.Execute(context.Background(), json.RawMessage(`{"extra":true}`))
	if err != nil || !out.IsError {
		t.Fatalf("expected recoverable error for unknown field, got out=%+v err=%v", out, err)
	}

	// Invalid constructor options fail cleanly.
	if _, err := git.NewReadOnlyTools("", false); err == nil {
		t.Fatalf("expected error on empty repoDir")
	}
	if _, err := git.NewReadOnlyTools(repo, false, git.WithMaxOutputBytes(0)); err == nil {
		t.Fatalf("expected error on non-positive maxOutputBytes")
	}
	if _, err := git.NewReadOnlyTools(repo, false, git.WithTimeout(0)); err == nil {
		t.Fatalf("expected error on non-positive timeout")
	}
}

func TestGitInspectToolsHappyPathAndSecurity(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)

	// Clean repository status must be empty.
	cleanTools, err := git.NewReadOnlyTools(repo, false)
	if err != nil {
		t.Fatalf("NewReadOnlyTools clean: %v", err)
	}
	cleanOut, err := toolByName(t, cleanTools.Tools(), "git_status").Execute(ctx, json.RawMessage(`{}`))
	if err != nil || cleanOut.IsError {
		t.Fatalf("clean git_status failed: out=%+v err=%v", cleanOut, err)
	}
	var cleanRes struct {
		Output    string `json:"output"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(cleanOut.Content), &cleanRes); err != nil {
		t.Fatalf("decode clean git_status: %v", err)
	}
	if cleanRes.Output != "" || cleanRes.Truncated {
		t.Fatalf("expected empty clean git_status, got %+v", cleanRes)
	}

	// Add a second commit so git_log has multiple entries.
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("line1\nline2\nline3\n"), 0o600); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	runGit(t, repo, "add", "a.txt")
	runGit(t, repo, "commit", "-m", "second commit on a")

	// Create staged change on b.txt, unstaged change on a.txt, and untracked file.
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("hello Ada staged\n"), 0o600); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	runGit(t, repo, "add", "b.txt")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("line1\nline2-mod\nline3\n"), 0o600); err != nil {
		t.Fatalf("modify a.txt: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "nested"), 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "nested/new.txt"), []byte("untracked\n"), 0o600); err != nil {
		t.Fatalf("write nested/new.txt: %v", err)
	}

	// Ensure secret and dangerous ambient GIT_* env vars are scrubbed and cannot hijack or leak.
	t.Setenv("OPENAI_API_KEY", "secret-openai-git-test")
	t.Setenv("GIT_DIR", "/nonexistent/scrubbed-git-dir")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.pager=false'")

	gs, err := git.NewReadOnlyTools(repo, true, git.WithTimeout(10*time.Second))
	if err != nil {
		t.Fatalf("NewReadOnlyTools: %v", err)
	}
	tools := gs.Tools()
	statusTool := toolByName(t, tools, "git_status")
	diffTool := toolByName(t, tools, "git_diff")
	logTool := toolByName(t, tools, "git_log")

	var res struct {
		Output    string `json:"output"`
		Truncated bool   `json:"truncated"`
	}

	// git_status reports staged, modified, and untracked files deterministically (-uall).
	out, err := statusTool.Execute(ctx, json.RawMessage(`{}`))
	if err != nil || out.IsError {
		t.Fatalf("git_status failed: out=%+v err=%v", out, err)
	}
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("decode git_status: %v", err)
	}
	for _, want := range []string{" M a.txt", "M  b.txt", "?? nested/new.txt"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("git_status missing %q in:\n%s", want, res.Output)
		}
	}

	// git_diff unstaged shows a.txt change, not b.txt staged change.
	out, err = diffTool.Execute(ctx, json.RawMessage(`{}`))
	if err != nil || out.IsError {
		t.Fatalf("git_diff unstaged failed: out=%+v err=%v", out, err)
	}
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("decode git_diff: %v", err)
	}
	if !strings.Contains(res.Output, "+line2-mod") || strings.Contains(res.Output, "hello Ada staged") {
		t.Fatalf("unexpected unstaged diff:\n%s", res.Output)
	}

	// An unstaged git_diff lists untracked files, limited to the path when there is one.
	for args, want := range map[string][]string{
		`{}`:                        {"nested/new.txt"},
		`{"path":"nested"}`:         {"nested/new.txt"},
		`{"path":"nested/new.txt"}`: {"nested/new.txt"},
		`{"path":"a.txt"}`:          nil,
		`{"staged":true}`:           nil,
	} {
		if d := gitDiff(t, diffTool, args); !slices.Equal(d.Untracked, want) || d.UntrackedTruncated {
			t.Fatalf("git_diff %s untracked = %v (truncated=%v), want %v", args, d.Untracked, d.UntrackedTruncated, want)
		}
	}

	// A set opened on a subdirectory names untracked files from the top of the repository, as the diff does.
	subSet, err := git.NewReadOnlyTools(filepath.Join(repo, "nested"), true)
	if err != nil {
		t.Fatalf("NewReadOnlyTools nested: %v", err)
	}
	if d := gitDiff(t, toolByName(t, subSet.Tools(), "git_diff"), `{}`); !slices.Equal(d.Untracked, []string{"nested/new.txt"}) {
		t.Fatalf("git_diff from a subdirectory: untracked = %v", d.Untracked)
	}

	// git_diff staged shows b.txt staged change.
	out, err = diffTool.Execute(ctx, json.RawMessage(`{"staged":true,"path":"b.txt"}`))
	if err != nil || out.IsError {
		t.Fatalf("git_diff staged failed: out=%+v err=%v", out, err)
	}
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("decode git_diff staged: %v", err)
	}
	if !strings.Contains(res.Output, "+hello Ada staged") {
		t.Fatalf("unexpected staged diff:\n%s", res.Output)
	}

	// git_log default and with limit + path filter.
	out, err = logTool.Execute(ctx, json.RawMessage(`{"limit":1,"path":"a.txt"}`))
	if err != nil || out.IsError {
		t.Fatalf("git_log failed: out=%+v err=%v", out, err)
	}
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("decode git_log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(res.Output), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 log line, got %d: %q", len(lines), res.Output)
	}
	fields := strings.Split(lines[0], "\t")
	if len(fields) != 3 || fields[2] != "second commit on a" {
		t.Fatalf("unexpected log format fields=%v", fields)
	}

	// git_log caps limit > 100 cleanly and rejects limit <= 0.
	out, err = logTool.Execute(ctx, json.RawMessage(`{"limit":500}`))
	if err != nil || out.IsError {
		t.Fatalf("git_log capped limit failed: out=%+v err=%v", out, err)
	}
	for _, badLimit := range []string{`{"limit":0}`, `{"limit":-5}`} {
		out, err = logTool.Execute(ctx, json.RawMessage(badLimit))
		if err != nil || !out.IsError {
			t.Fatalf("git_log %s expected recoverable error, got out=%+v err=%v", badLimit, out, err)
		}
	}

	// Flag-injection and path-traversal inputs rejected on git_diff and git_log.
	badPaths := []string{
		"--exec=id",
		"-p",
		"./--exec=id",
		":!a.txt",
		"../outside.txt",
		"/etc/passwd",
		`a\b.txt`,
		".",
	}
	for _, p := range badPaths {
		arg, _ := json.Marshal(map[string]any{"path": p})
		for _, tool := range []agentloops.Tool{diffTool, logTool} {
			out, err = tool.Execute(ctx, arg)
			if err != nil {
				t.Errorf("%s(%q) returned infra error %v, want recoverable DomainError", tool.Definition().Name, p, err)
				continue
			}
			if !out.IsError {
				t.Errorf("%s(%q) unexpectedly succeeded: %s", tool.Definition().Name, p, out.Content)
			}
		}
	}

	// Output truncation works cleanly with small cap.
	gsSmall, err := git.NewReadOnlyTools(repo, false, git.WithMaxOutputBytes(24))
	if err != nil {
		t.Fatalf("NewReadOnlyTools small: %v", err)
	}
	out, err = toolByName(t, gsSmall.Tools(), "git_log").Execute(ctx, json.RawMessage(`{}`))
	if err != nil || out.IsError {
		t.Fatalf("git_log small cap failed: out=%+v err=%v", out, err)
	}
	if err := json.Unmarshal([]byte(out.Content), &res); err != nil {
		t.Fatalf("decode truncated git_log: %v", err)
	}
	if !res.Truncated || !strings.Contains(res.Output, "...[truncated]") {
		t.Fatalf("expected truncated git_log output, got %+v", res)
	}
}

type diffResult struct {
	Output             string   `json:"output"`
	Untracked          []string `json:"untracked"`
	UntrackedTruncated bool     `json:"untracked_truncated"`
}

func gitDiff(t *testing.T, tool agentloops.Tool, args string) diffResult {
	t.Helper()
	out, err := tool.Execute(context.Background(), json.RawMessage(args))
	if err != nil || out.IsError {
		t.Fatalf("git_diff %s failed: out=%+v err=%v", args, out, err)
	}
	var d diffResult
	if err := json.Unmarshal([]byte(out.Content), &d); err != nil {
		t.Fatalf("decode git_diff %s: %v", args, err)
	}
	return d
}

func TestGitDiffCapsUntrackedFiles(t *testing.T) {
	// The list is capped, by count and by the output limit, and says so.
	many := t.TempDir()
	runGit(t, many, "init", "-q")
	for i := range 101 {
		if err := os.WriteFile(filepath.Join(many, fmt.Sprintf("æ %03d.txt", i)), []byte("x\n"), 0o600); err != nil {
			t.Fatalf("write untracked file: %v", err)
		}
	}
	for _, tc := range []struct{ maxBytes, want int }{{64 * 1024, 100}, {40, 2}} {
		set, err := git.NewReadOnlyTools(many, true, git.WithMaxOutputBytes(tc.maxBytes))
		if err != nil {
			t.Fatalf("NewReadOnlyTools many: %v", err)
		}
		d := gitDiff(t, toolByName(t, set.Tools(), "git_diff"), `{}`)
		if len(d.Untracked) != tc.want || !d.UntrackedTruncated || d.Untracked[0] != "æ 000.txt" {
			t.Fatalf("limit %d: %d untracked files (truncated=%v): %q", tc.maxBytes, len(d.Untracked), d.UntrackedTruncated, d.Untracked)
		}
	}
}

// git status refreshes the index when a file's timestamp changed, unless optional locks are off.
func TestGitStatusDoesNotWriteTheIndex(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "-q")
	file, index := filepath.Join(repo, "a.txt"), filepath.Join(repo, ".git", "index")
	if err := os.WriteFile(file, []byte("a\n"), 0o600); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	runGit(t, repo, "add", "a.txt")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatalf("change the timestamp: %v", err)
	}
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("read the index: %v", err)
	}
	set, err := git.NewReadOnlyTools(repo, true)
	if err != nil {
		t.Fatalf("NewReadOnlyTools: %v", err)
	}
	if out, err := toolByName(t, set.Tools(), "git_status").Execute(context.Background(), json.RawMessage(`{}`)); err != nil || out.IsError {
		t.Fatalf("git_status failed: out=%+v err=%v", out, err)
	}
	after, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("read the index: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("git_status wrote the index")
	}
}
