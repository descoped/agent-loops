// Package git provides harness-managed git worktree lifecycle helpers and
// read-only git inspection tools with scrubbed environments and strict path validation.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	agentloops "github.com/descoped/agent-loops"
)

const (
	// DefaultMaxOutputBytes is the default byte cap for read-only git tool outputs.
	DefaultMaxOutputBytes = 64 * 1024
	// DefaultTimeout is the default execution timeout for read-only git inspect tools.
	DefaultTimeout = 15 * time.Second
	// DefaultLogLimit is the default commit count returned by git_log.
	DefaultLogLimit = 20
	// MaxLogLimit is the maximum commit count returned by git_log.
	MaxLogLimit = 100

	maxWorktreeErrorBytes = 16 * 1024
	maxUntracked          = 100
	truncatedMarker       = "\n...[truncated]"
)

var safeGitEnvKeys = []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"}

// CreateWorktree creates a new git worktree for repoDir at worktreeDir.
// This is a host-facing harness helper and is not exposed as an LLM tool.
//
// When branch is non-empty, CreateWorktree checks out the existing local branch
// if refs/heads/<branch> exists, or creates a new branch with `-b <branch>`.
// When branch is empty, CreateWorktree creates a detached HEAD worktree.
func CreateWorktree(ctx context.Context, repoDir, worktreeDir, branch string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	absRepo, err := resolveExistingDir(repoDir, "repoDir")
	if err != nil {
		return err
	}
	absWorktree, err := resolveTargetPath(worktreeDir, "worktreeDir")
	if err != nil {
		return err
	}

	var args []string
	if branch == "" {
		args = []string{"worktree", "add", "--detach", absWorktree}
	} else {
		if err := validateBranchName(branch); err != nil {
			return err
		}
		exists, err := localBranchExists(ctx, absRepo, branch)
		if err != nil {
			return err
		}
		if exists {
			args = []string{"worktree", "add", absWorktree, branch}
		} else {
			args = []string{"worktree", "add", "-b", branch, absWorktree}
		}
	}

	if _, stderr, _, err := runGitCommand(ctx, absRepo, maxWorktreeErrorBytes, args...); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("git worktree add: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	return nil
}

// RemoveWorktree forcibly removes a git worktree belonging to repoDir.
// This is a host-facing harness helper and is not exposed as an LLM tool.
func RemoveWorktree(ctx context.Context, repoDir, worktreeDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	absRepo, err := resolveExistingDir(repoDir, "repoDir")
	if err != nil {
		return err
	}
	absWorktree, err := resolveTargetPath(worktreeDir, "worktreeDir")
	if err != nil {
		return err
	}
	if _, stderr, _, err := runGitCommand(ctx, absRepo, maxWorktreeErrorBytes, "worktree", "remove", "--force", absWorktree); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("git worktree remove: %w (stderr: %s)", err, strings.TrimSpace(stderr))
	}
	return nil
}

// Option configures a ReadOnlySet.
type Option func(*ReadOnlySet)

// WithMaxOutputBytes sets the byte cap for git tool stdout.
func WithMaxOutputBytes(n int) Option {
	return func(s *ReadOnlySet) {
		s.maxOutputBytes = n
	}
}

// WithTimeout sets the maximum duration for a single git inspection command.
func WithTimeout(d time.Duration) Option {
	return func(s *ReadOnlySet) {
		s.timeout = d
	}
}

// ReadOnlySet manages read-only git inspection tools bound to a repository directory.
type ReadOnlySet struct {
	repoDir        string
	access         agentloops.Access
	maxOutputBytes int
	timeout        time.Duration
}

// NewReadOnlyTools validates repoDir and returns a ReadOnlySet exposing
// git_status, git_diff, and git_log.
// When untrusted is true, tools report AccessUntrustedInput (still read-only);
// when false, tools report Access(0).
func NewReadOnlyTools(repoDir string, untrusted bool, opts ...Option) (*ReadOnlySet, error) {
	absRepo, err := resolveExistingDir(repoDir, "repoDir")
	if err != nil {
		return nil, err
	}
	s := &ReadOnlySet{
		repoDir:        absRepo,
		maxOutputBytes: DefaultMaxOutputBytes,
		timeout:        DefaultTimeout,
	}
	if untrusted {
		s.access = agentloops.AccessUntrustedInput
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.maxOutputBytes <= 0 {
		return nil, errors.New("maxOutputBytes must be positive")
	}
	if s.timeout <= 0 {
		return nil, errors.New("timeout must be positive")
	}
	return s, nil
}

// Access returns the agentloops.Access mask assigned to tools in this set.
// It is always read-only (either 0 or AccessUntrustedInput).
func (s *ReadOnlySet) Access() agentloops.Access {
	return s.access
}

// Tools returns the git_status, git_diff, and git_log tools bound to this repository.
func (s *ReadOnlySet) Tools() []agentloops.Tool {
	return []agentloops.Tool{
		s.gitStatusTool(),
		s.gitDiffTool(),
		s.gitLogTool(),
	}
}

type gitOutput struct {
	Output    string `json:"output"`
	Truncated bool   `json:"truncated"`
}

type gitStatusInput struct{}

func (s *ReadOnlySet) gitStatusTool() agentloops.Tool {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{},
	}
	return agentloops.NewTypedTool("git_status", "Show deterministic porcelain git status for the repository.", schema, s.access,
		func(ctx context.Context, _ gitStatusInput) (gitOutput, error) {
			return s.execInspect(ctx, "status", "--porcelain=v1", "-uall")
		},
	)
}

type gitDiffOutput struct {
	gitOutput
	// Untracked lists new files that git does not track; an unstaged diff leaves them out.
	Untracked          []string `json:"untracked,omitempty"`
	UntrackedTruncated bool     `json:"untracked_truncated,omitempty"`
}

type gitDiffInput struct {
	Path   string `json:"path,omitempty"`
	Staged bool   `json:"staged,omitempty"`
}

func (s *ReadOnlySet) gitDiffTool() agentloops.Tool {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Optional relative file or directory path inside the repository.",
			},
			"staged": map[string]any{
				"type":        "boolean",
				"description": "When true, show staged changes (--staged).",
			},
		},
	}
	return agentloops.NewTypedTool("git_diff", "Show git diff for unstaged or staged changes. New files that git does not track are not in the diff; an unstaged diff lists them in untracked.", schema, s.access,
		func(ctx context.Context, in gitDiffInput) (gitDiffOutput, error) {
			args := []string{"diff", "--no-ext-diff", "--no-textconv"}
			if in.Staged {
				args = append(args, "--staged")
			}
			pathArgs := []string{"--"}
			if in.Path != "" {
				clean, err := validateGitRelPath(in.Path)
				if err != nil {
					return gitDiffOutput{}, agentloops.DomainError(err.Error())
				}
				pathArgs = append(pathArgs, clean)
			}
			diff, err := s.execInspect(ctx, append(args, pathArgs...)...)
			if err != nil {
				return gitDiffOutput{}, err
			}
			out := gitDiffOutput{gitOutput: diff}
			if in.Staged {
				return out, nil
			}
			out.Untracked, out.UntrackedTruncated, err = s.untrackedFiles(ctx, pathArgs)
			return out, err
		},
	)
}

// untrackedFiles lists the files that git neither tracks nor ignores, relative to the top of the
// repository as in the diff.
func (s *ReadOnlySet) untrackedFiles(ctx context.Context, pathArgs []string) ([]string, bool, error) {
	args := append([]string{"status", "--porcelain=v1", "-uall", "--no-renames", "-z"}, pathArgs...)
	status, err := s.execInspect(ctx, args...)
	if err != nil {
		return nil, false, err
	}
	entries := strings.Split(status.Output, "\x00")
	entries = entries[:len(entries)-1] // What follows the last NUL is empty, or cut off by the output limit.
	var files []string
	for _, entry := range entries {
		name, ok := strings.CutPrefix(entry, "?? ")
		if !ok {
			continue
		}
		if len(files) == maxUntracked {
			return files, true, nil
		}
		files = append(files, name)
	}
	return files, status.Truncated, nil
}

type gitLogInput struct {
	Limit *int   `json:"limit,omitempty"`
	Path  string `json:"path,omitempty"`
}

func (s *ReadOnlySet) gitLogTool() agentloops.Tool {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"limit": map[string]any{
				"type":        "integer",
				"minimum":     1,
				"maximum":     MaxLogLimit,
				"description": "Maximum number of commits to return (default 20, capped at 100).",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "Optional relative file or directory path inside the repository.",
			},
		},
	}
	return agentloops.NewTypedTool("git_log", "Show recent git commit history (hash, author ISO timestamp, subject).", schema, s.access,
		func(ctx context.Context, in gitLogInput) (gitOutput, error) {
			limit := DefaultLogLimit
			if in.Limit != nil {
				if *in.Limit <= 0 {
					return gitOutput{}, agentloops.DomainError("limit must be positive")
				}
				limit = min(*in.Limit, MaxLogLimit)
			}
			args := []string{"log", "-n", strconv.Itoa(limit), "--format=%H%x09%aI%x09%s", "--"}
			if in.Path != "" {
				clean, err := validateGitRelPath(in.Path)
				if err != nil {
					return gitOutput{}, agentloops.DomainError(err.Error())
				}
				args = append(args, clean)
			}
			return s.execInspect(ctx, args...)
		},
	)
}

func (s *ReadOnlySet) execInspect(ctx context.Context, args ...string) (gitOutput, error) {
	if err := ctx.Err(); err != nil {
		return gitOutput{}, err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	stdout, stderr, truncated, err := runGitCommand(cmdCtx, s.repoDir, s.maxOutputBytes, args...)
	if err != nil {
		if ctx.Err() != nil {
			return gitOutput{}, ctx.Err()
		}
		if cmdCtx.Err() != nil {
			return gitOutput{}, agentloops.DomainError(fmt.Sprintf("git %s timed out after %s", args[0], s.timeout))
		}
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return gitOutput{}, agentloops.DomainError(fmt.Sprintf("git %s failed: %s", args[0], msg))
	}
	return gitOutput{
		Output:    stdout,
		Truncated: truncated,
	}, nil
}

func localBranchExists(ctx context.Context, absRepo, branch string) (bool, error) {
	_, _, _, err := runGitCommand(ctx, absRepo, maxWorktreeErrorBytes, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("check branch %q: %w", branch, err)
}

func runGitCommand(ctx context.Context, absRepo string, maxOutBytes int, subArgs ...string) (string, string, bool, error) {
	args := make([]string, 0, len(subArgs)+7)
	args = append(args, "-C", absRepo, "--no-pager", "-c", "core.fsmonitor=false", "-c", "core.hooksPath="+os.DevNull)
	args = append(args, subArgs...)

	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = scrubbedGitEnv()
	cmd.Stdin = nil
	cmd.WaitDelay = 2 * time.Second

	stdoutBuf := &limitedBuffer{limit: maxOutBytes}
	stderrBuf := &limitedBuffer{limit: min(maxOutBytes, maxWorktreeErrorBytes)}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	err := cmd.Run()
	return stdoutBuf.String(), stderrBuf.String(), stdoutBuf.truncated, err
}

func scrubbedGitEnv() []string {
	env := make([]string, 0, len(safeGitEnvKeys)+5)
	for _, k := range safeGitEnvKeys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_OPTIONAL_LOCKS=0", // git status does not take index.lock while the host works in the worktree.
	)
	return env
}

func resolveExistingDir(dir, name string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("%s must not be empty", name)
	}
	if strings.ContainsRune(dir, 0) {
		return "", fmt.Errorf("%s contains NUL byte", name)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", name, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", name, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s %q is not a directory", name, dir)
	}
	canon, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("eval symlinks for %s: %w", name, err)
	}
	return canon, nil
}

func resolveTargetPath(p, name string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("%s must not be empty", name)
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("%s contains NUL byte", name)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", name, err)
	}
	return abs, nil
}

func validateBranchName(branch string) error {
	if strings.TrimSpace(branch) == "" {
		return errors.New("branch must not be empty")
	}
	if strings.HasPrefix(branch, "-") {
		return fmt.Errorf("invalid branch %q: must not start with '-'", branch)
	}
	if strings.ContainsAny(branch, " \t\r\n\x00~^:?*[\\") || strings.Contains(branch, "..") {
		return fmt.Errorf("invalid branch %q", branch)
	}
	return nil
}

func validateGitRelPath(p string) (string, error) {
	if p == "" {
		return "", errors.New("path must not be empty")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("invalid path %q: contains NUL byte", p)
	}
	if strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("invalid path %q: backslashes are not allowed", p)
	}
	if strings.HasPrefix(p, "-") {
		return "", fmt.Errorf("invalid path %q: leading '-' is not allowed", p)
	}
	if strings.HasPrefix(p, ":") {
		return "", fmt.Errorf("invalid path %q: leading ':' pathspec magic is not allowed", p)
	}
	if strings.HasPrefix(p, "/") || filepath.IsAbs(p) {
		return "", fmt.Errorf("invalid path %q: must be relative", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid path %q: parent traversal is not allowed", p)
		}
	}
	cleaned := path.Clean(p)
	if cleaned == "." || !fs.ValidPath(cleaned) {
		return "", fmt.Errorf("invalid path %q", p)
	}
	if strings.HasPrefix(cleaned, "-") {
		return "", fmt.Errorf("invalid path %q: leading '-' is not allowed", p)
	}
	if strings.HasPrefix(cleaned, ":") {
		return "", fmt.Errorf("invalid path %q: leading ':' pathspec magic is not allowed", p)
	}
	return cleaned, nil
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		remaining := b.limit - b.buf.Len()
		if len(p) <= remaining {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remaining])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	raw := b.buf.Bytes()
	if b.truncated {
		raw = trimIncompleteUTF8(raw)
		return strings.ToValidUTF8(string(raw), "\uFFFD") + truncatedMarker
	}
	return strings.ToValidUTF8(string(raw), "\uFFFD")
}

func trimIncompleteUTF8(b []byte) []byte {
	limit := min(len(b), utf8.UTFMax-1)
	for i := 1; i <= limit; i++ {
		tail := b[len(b)-i:]
		if utf8.RuneStart(tail[0]) {
			if !utf8.FullRune(tail) {
				return b[:len(b)-i]
			}
			return b
		}
	}
	return b
}
