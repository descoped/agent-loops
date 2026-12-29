package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	agentloops "github.com/descoped/agent-loops"
)

const (
	// DefaultMaxWriteBytes is the default maximum file size written or edited by write_file and edit_file.
	DefaultMaxWriteBytes = 256 * 1024
	// DefaultMaxCommandOutputBytes is the default per-stream byte cap for run_command stdout and stderr.
	// A longer stream keeps its head and its tail.
	DefaultMaxCommandOutputBytes = 64 * 1024
	// DefaultCommandTimeout is the default execution timeout for run_command.
	DefaultCommandTimeout = 30 * time.Second
)

var defaultSafeEnvKeys = []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"}

// RWOption configures a ReadWriteSet.
type RWOption func(*ReadWriteSet)

// WithROOptions forwards ReadOnlySet options (such as WithMaxFileBytes, WithMaxEntries,
// and WithMaxMatches) to the composed read-only workspace tools.
func WithROOptions(opts ...Option) RWOption {
	return func(s *ReadWriteSet) {
		s.roOpts = append(s.roOpts, opts...)
	}
}

// WithMaxWriteBytes sets the byte cap for write_file and edit_file.
func WithMaxWriteBytes(n int) RWOption {
	return func(s *ReadWriteSet) {
		s.maxWriteBytes = n
	}
}

// WithAllowedCommands registers the exact executable names that run_command may invoke.
// When omitted or empty, run_command is not registered (fail closed).
// Each name must be a bare command without path separators: a path such as ./mvnw would
// name a file in the workspace, which the model can replace with write_file.
//
// Security note: only the executable name is allowlisted. Allowlisting a build,
// package, or scripting tool (such as go, make, git, npm, or a shell) permits
// arbitrary code execution via repository files or arguments and requires an
// external container or OS-sandbox boundary when working on untrusted repositories.
// On Linux, the first run_command execution also sets process-wide PR_SET_DUMPABLE=0
// on the host process to block same-UID ptrace and /proc/<pid>/mem inspection.
func WithAllowedCommands(cmds ...string) RWOption {
	return func(s *ReadWriteSet) {
		s.rawAllowedCommands = append(s.rawAllowedCommands, cmds...)
	}
}

// WithEnvAllowlist adds extra host environment variable names forwarded to run_command
// in addition to the minimal safe defaults (PATH, HOME, TMPDIR, LANG, LC_ALL).
func WithEnvAllowlist(keys ...string) RWOption {
	return func(s *ReadWriteSet) {
		s.rawEnvAllowlist = append(s.rawEnvAllowlist, keys...)
	}
}

// WithMaxCommandOutputBytes sets the per-stream byte cap for run_command stdout and stderr.
func WithMaxCommandOutputBytes(n int) RWOption {
	return func(s *ReadWriteSet) {
		s.maxCommandOutputBytes = n
	}
}

// WithCommandTimeout sets the maximum duration for a single run_command invocation.
func WithCommandTimeout(d time.Duration) RWOption {
	return func(s *ReadWriteSet) {
		s.commandTimeout = d
	}
}

// ReadWriteSet manages read-only, write, and optional allowlisted command tools
// sharing a single os.Root.
//
// File operations (read_file, list_files, search_text, write_file, edit_file)
// are confined to rootDir via os.Root and reject symlink escapes and .git metadata
// writes. Note that os.Root is not a child-process sandbox: run_command relies on
// an explicit command allowlist, a scrubbed environment, process-group termination
// on timeout/cancel, and (on Linux only) PR_SET_DUMPABLE=0; untrusted workloads
// should additionally run inside an external container or OS sandbox.
type ReadWriteSet struct {
	ro                    *ReadOnlySet
	rootDir               string
	untrusted             bool
	roOpts                []Option
	maxWriteBytes         int
	rawAllowedCommands    []string
	allowedCommands       map[string]struct{}
	rawEnvAllowlist       []string
	envAllowlist          []string
	maxCommandOutputBytes int
	commandTimeout        time.Duration
}

// NewReadWrite opens rootDir once with os.OpenRoot and returns a configured ReadWriteSet.
// When untrusted is true, every tool includes AccessUntrustedInput in its Access mask.
func NewReadWrite(rootDir string, untrusted bool, opts ...RWOption) (*ReadWriteSet, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, errors.New("rootDir must not be empty")
	}
	s := &ReadWriteSet{
		untrusted:             untrusted,
		maxWriteBytes:         DefaultMaxWriteBytes,
		maxCommandOutputBytes: DefaultMaxCommandOutputBytes,
		commandTimeout:        DefaultCommandTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.maxWriteBytes <= 0 {
		return nil, errors.New("maxWriteBytes must be positive")
	}
	if s.maxCommandOutputBytes <= 0 {
		return nil, errors.New("maxCommandOutputBytes must be positive")
	}
	if s.commandTimeout <= 0 {
		return nil, errors.New("commandTimeout must be positive")
	}

	if len(s.rawAllowedCommands) > 0 {
		s.allowedCommands = make(map[string]struct{}, len(s.rawAllowedCommands))
		for _, cmd := range s.rawAllowedCommands {
			if err := validateCommandName(cmd); err != nil {
				return nil, err
			}
			s.allowedCommands[cmd] = struct{}{}
		}
	}

	envSet := make(map[string]struct{}, len(defaultSafeEnvKeys)+len(s.rawEnvAllowlist))
	for _, k := range defaultSafeEnvKeys {
		envSet[k] = struct{}{}
	}
	for _, k := range s.rawEnvAllowlist {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return nil, fmt.Errorf("invalid env allowlist key %q", k)
		}
		envSet[k] = struct{}{}
	}
	s.envAllowlist = make([]string, 0, len(envSet))
	for k := range envSet {
		s.envAllowlist = append(s.envAllowlist, k)
	}
	slices.Sort(s.envAllowlist)

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("eval symlinks for workspace root: %w", err)
	}

	ro, err := NewReadOnly(canonRoot, untrusted, s.roOpts...)
	if err != nil {
		return nil, err
	}
	s.ro = ro
	s.rootDir = canonRoot
	return s, nil
}

// Close releases the underlying os.Root file descriptor shared by all tools in the set.
func (s *ReadWriteSet) Close() error {
	if s == nil || s.ro == nil {
		return nil
	}
	return s.ro.Close()
}

// Tools returns read_file, list_files, search_text, write_file, edit_file, and
// (when WithAllowedCommands is non-empty) run_command.
func (s *ReadWriteSet) Tools() []agentloops.Tool {
	tools := s.ro.Tools()
	tools = append(tools, s.writeFileTool(), s.editFileTool())
	if len(s.allowedCommands) > 0 {
		tools = append(tools, s.runCommandTool())
	}
	return tools
}

func (s *ReadWriteSet) writeAccess() agentloops.Access {
	if s.untrusted {
		return agentloops.AccessWrite | agentloops.AccessUntrustedInput
	}
	return agentloops.AccessWrite
}

func (s *ReadWriteSet) execAccess() agentloops.Access {
	if s.untrusted {
		return agentloops.AccessExec | agentloops.AccessUntrustedInput
	}
	return agentloops.AccessExec
}

type writeFileInput struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type writeFileOutput struct {
	Path         string `json:"path"`
	BytesWritten int    `json:"bytes_written"`
}

func (s *ReadWriteSet) writeFileTool() agentloops.Tool {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"path", "content"},
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Relative slash-separated file path inside the workspace.",
			},
			"content": map[string]any{
				"type":        "string",
				"description": "UTF-8 file content to write atomically.",
			},
		},
	}
	return agentloops.NewTypedTool("write_file", "Atomically write a UTF-8 text file inside the workspace.", schema, s.writeAccess(),
		func(ctx context.Context, in writeFileInput) (writeFileOutput, error) {
			if err := ctx.Err(); err != nil {
				return writeFileOutput{}, err
			}
			cleanPath, err := validateWritePath(in.Path)
			if err != nil {
				return writeFileOutput{}, agentloops.DomainError(err.Error())
			}
			if len(in.Content) > s.maxWriteBytes {
				return writeFileOutput{}, agentloops.DomainError(fmt.Sprintf("content size %d exceeds maximum %d bytes", len(in.Content), s.maxWriteBytes))
			}
			if strings.IndexByte(in.Content, 0) >= 0 {
				return writeFileOutput{}, agentloops.DomainError(fmt.Sprintf("content for %q contains binary NUL byte", cleanPath))
			}

			if err := ensureSafeParentDirs(s.ro.root, cleanPath, true); err != nil {
				return writeFileOutput{}, err
			}

			perm := os.FileMode(0o644)
			if linfo, err := s.ro.root.Lstat(cleanPath); err == nil {
				if linfo.Mode()&os.ModeSymlink != 0 {
					return writeFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q must not be a symlink", cleanPath))
				}
				if !linfo.Mode().IsRegular() {
					return writeFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q is not a regular file", cleanPath))
				}
				if p := linfo.Mode().Perm(); p != 0 {
					perm = p
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				if errors.Is(err, os.ErrClosed) {
					return writeFileOutput{}, err
				}
				return writeFileOutput{}, agentloops.DomainError(fmt.Sprintf("cannot stat %q: %v", cleanPath, err))
			}

			data := []byte(in.Content)
			if err := writeFileAtomic(s.ro.root, cleanPath, data, perm); err != nil {
				return writeFileOutput{}, err
			}
			return writeFileOutput{
				Path:         cleanPath,
				BytesWritten: len(data),
			}, nil
		},
	)
}

type editFileInput struct {
	Path        string `json:"path"`
	Target      string `json:"target"`
	Replacement string `json:"replacement"`
}

type editFileOutput struct {
	Path         string `json:"path"`
	BytesWritten int    `json:"bytes_written"`
}

func (s *ReadWriteSet) editFileTool() agentloops.Tool {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"path", "target", "replacement"},
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Relative slash-separated file path inside the workspace.",
			},
			"target": map[string]any{
				"type":        "string",
				"description": "Non-empty exact substring that must appear exactly once in the file.",
			},
			"replacement": map[string]any{
				"type":        "string",
				"description": "Replacement text for the single matched target.",
			},
		},
	}
	return agentloops.NewTypedTool("edit_file", "Replace a single exact substring in a UTF-8 text file inside the workspace.", schema, s.writeAccess(),
		func(ctx context.Context, in editFileInput) (editFileOutput, error) {
			if err := ctx.Err(); err != nil {
				return editFileOutput{}, err
			}
			if in.Target == "" {
				return editFileOutput{}, agentloops.DomainError("target must not be empty")
			}
			cleanPath, err := validateWritePath(in.Path)
			if err != nil {
				return editFileOutput{}, agentloops.DomainError(err.Error())
			}

			if err := ensureSafeParentDirs(s.ro.root, cleanPath, false); err != nil {
				return editFileOutput{}, err
			}

			linfo, err := s.ro.root.Lstat(cleanPath)
			if err != nil {
				if errors.Is(err, os.ErrClosed) {
					return editFileOutput{}, err
				}
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("cannot stat %q: %v", cleanPath, err))
			}
			if linfo.Mode()&os.ModeSymlink != 0 {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q must not be a symlink", cleanPath))
			}
			if !linfo.Mode().IsRegular() {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q is not a regular file", cleanPath))
			}
			if linfo.Size() > int64(s.maxWriteBytes) {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q size %d exceeds maximum %d bytes", cleanPath, linfo.Size(), s.maxWriteBytes))
			}

			f, err := s.ro.root.Open(cleanPath)
			if err != nil {
				if errors.Is(err, os.ErrClosed) {
					return editFileOutput{}, err
				}
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("cannot open %q: %v", cleanPath, err))
			}
			fInfo, statErr := f.Stat()
			if statErr != nil {
				_ = f.Close()
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("cannot stat %q: %v", cleanPath, statErr))
			}
			if !fInfo.Mode().IsRegular() {
				_ = f.Close()
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q is not a regular file", cleanPath))
			}
			perm := fInfo.Mode().Perm()
			if perm == 0 {
				perm = 0o644
			}

			data, readErr := io.ReadAll(io.LimitReader(f, int64(s.maxWriteBytes)+1))
			_ = f.Close()
			if readErr != nil {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("cannot read %q: %v", cleanPath, readErr))
			}
			if len(data) > s.maxWriteBytes {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q exceeds maximum editable size of %d bytes", cleanPath, s.maxWriteBytes))
			}
			if bytes.IndexByte(data, 0) >= 0 {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q contains binary data", cleanPath))
			}
			if !utf8.Valid(data) {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q is not valid UTF-8 text", cleanPath))
			}

			content := string(data)
			count := strings.Count(content, in.Target)
			if count == 0 {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("target not found in %q", cleanPath))
			}
			if count > 1 {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("target matched %d times in %q; expected exactly 1", count, cleanPath))
			}

			updated := strings.Replace(content, in.Target, in.Replacement, 1)
			if len(updated) > s.maxWriteBytes {
				return editFileOutput{}, agentloops.DomainError(fmt.Sprintf("edited content size %d exceeds maximum %d bytes", len(updated), s.maxWriteBytes))
			}

			outBytes := []byte(updated)
			if err := writeFileAtomic(s.ro.root, cleanPath, outBytes, perm); err != nil {
				return editFileOutput{}, err
			}
			return editFileOutput{
				Path:         cleanPath,
				BytesWritten: len(outBytes),
			}, nil
		},
	)
}

type runCommandInput struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	Dir     string   `json:"dir,omitempty"`
}

type runCommandOutput struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
	// StdoutBytes and StderrBytes are the full sizes of truncated streams.
	StdoutBytes int64 `json:"stdout_bytes,omitempty"`
	StderrBytes int64 `json:"stderr_bytes,omitempty"`
}

func newRunCommandOutput(exitCode int, stdout, stderr *headTailBuffer) runCommandOutput {
	return runCommandOutput{
		ExitCode:    exitCode,
		Stdout:      stdout.String(),
		Stderr:      stderr.String(),
		Truncated:   stdout.truncated() || stderr.truncated(),
		StdoutBytes: stdout.truncatedSize(),
		StderrBytes: stderr.truncatedSize(),
	}
}

func (s *ReadWriteSet) runCommandTool() agentloops.Tool {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"command"},
		"properties": map[string]any{
			"command": map[string]any{
				"type":        "string",
				"description": "Allowlisted bare executable name (no path separators; never invoked via a shell).",
			},
			"args": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Optional argv arguments passed directly to the executable.",
			},
			"dir": map[string]any{
				"type":        "string",
				"description": "Optional relative working directory inside the workspace (defaults to '.').",
			},
		},
	}
	return agentloops.NewTypedTool("run_command", "Run an allowlisted command directly (without a shell) inside the workspace.", schema, s.execAccess(),
		func(ctx context.Context, in runCommandInput) (runCommandOutput, error) {
			if err := ctx.Err(); err != nil {
				return runCommandOutput{}, err
			}
			if err := validateCommandName(in.Command); err != nil {
				return runCommandOutput{}, agentloops.DomainError(err.Error())
			}
			if _, ok := s.allowedCommands[in.Command]; !ok {
				return runCommandOutput{}, agentloops.DomainError(fmt.Sprintf("command %q is not in the allowlist", in.Command))
			}
			for _, arg := range in.Args {
				if strings.ContainsRune(arg, 0) {
					return runCommandOutput{}, agentloops.DomainError("command argument contains NUL byte")
				}
			}

			workDir, err := s.resolveCommandDir(in.Dir)
			if err != nil {
				return runCommandOutput{}, err
			}

			cmdCtx, cancel := context.WithTimeout(ctx, s.commandTimeout)
			defer cancel()

			cmd := exec.CommandContext(cmdCtx, in.Command, in.Args...)
			cmd.Dir = workDir
			cmd.Env = s.buildScrubbedEnv()
			cmd.Stdin = nil
			setProcAttr(cmd)

			stdoutBuf := &headTailBuffer{limit: s.maxCommandOutputBytes}
			stderrBuf := &headTailBuffer{limit: s.maxCommandOutputBytes}
			cmd.Stdout = stdoutBuf
			cmd.Stderr = stderrBuf

			runErr := cmd.Run()
			if runErr != nil {
				if ctx.Err() != nil {
					return runCommandOutput{}, ctx.Err()
				}
				if cmdCtx.Err() != nil {
					return runCommandOutput{}, agentloops.DomainError(fmt.Sprintf("command %q timed out after %s", in.Command, s.commandTimeout))
				}
				var exitErr *exec.ExitError
				if errors.As(runErr, &exitErr) {
					return newRunCommandOutput(exitErr.ExitCode(), stdoutBuf, stderrBuf), nil
				}
				return runCommandOutput{}, agentloops.DomainError(fmt.Sprintf("failed to run %q: %v", in.Command, runErr))
			}

			return newRunCommandOutput(0, stdoutBuf, stderrBuf), nil
		},
	)
}

func (s *ReadWriteSet) resolveCommandDir(rawDir string) (string, error) {
	relDir := "."
	if rawDir != "" {
		var err error
		relDir, err = validateRelPath(rawDir, true)
		if err != nil {
			return "", agentloops.DomainError(err.Error())
		}
	}
	if err := s.ro.ensureDir(relDir); err != nil {
		return "", err
	}
	if relDir != "." {
		if err := ensureSafeDirChain(s.ro.root, relDir, false); err != nil {
			return "", err
		}
	}
	candidate := s.rootDir
	if relDir != "." {
		candidate = filepath.Join(s.rootDir, filepath.FromSlash(relDir))
	}
	canon, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", agentloops.DomainError(fmt.Sprintf("cannot resolve directory %q: %v", relDir, err))
	}
	if !isEqualOrWithinDir(s.rootDir, canon) {
		return "", agentloops.DomainError(fmt.Sprintf("directory %q escapes workspace root", relDir))
	}
	return canon, nil
}

func (s *ReadWriteSet) buildScrubbedEnv() []string {
	env := make([]string, 0, len(s.envAllowlist))
	for _, k := range s.envAllowlist {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func validateCommandName(cmd string) error {
	if cmd == "" {
		return errors.New("command must not be empty")
	}
	if strings.ContainsAny(cmd, "/\\\x00") {
		return fmt.Errorf("invalid command %q: must be a bare executable name without path separators", cmd)
	}
	if strings.TrimSpace(cmd) != cmd {
		return fmt.Errorf("invalid command %q: must not have leading or trailing whitespace", cmd)
	}
	return nil
}

func validateWritePath(p string) (string, error) {
	clean, err := validateRelPath(p, false)
	if err != nil {
		return "", err
	}
	for _, seg := range strings.Split(clean, "/") {
		if isGitDirName(seg) {
			return "", fmt.Errorf("invalid path %q: modifying .git metadata is not allowed", p)
		}
	}
	return clean, nil
}

// isGitDirName reports whether a file system can resolve seg to ".git". HFS+ ignores some Unicode characters in names.
// Windows ignores trailing dots and spaces, opens a stream of the directory after a colon, and has the short name GIT~1.
func isGitDirName(seg string) bool {
	seg = strings.Map(func(r rune) rune {
		switch {
		case r >= 0x200C && r <= 0x200F, r >= 0x202A && r <= 0x202E, r >= 0x206A && r <= 0x206F, r == 0xFEFF:
			return -1
		}
		return r
	}, seg)
	seg, _, _ = strings.Cut(seg, ":")
	seg = strings.TrimRight(seg, ". ")
	return strings.EqualFold(seg, ".git") || strings.EqualFold(seg, "git~1")
}

func ensureSafeParentDirs(root *os.Root, cleanPath string, create bool) error {
	dir := path.Dir(cleanPath)
	if dir == "." {
		return nil
	}
	return ensureSafeDirChain(root, dir, create)
}

func ensureSafeDirChain(root *os.Root, cleanDir string, create bool) error {
	var cur string
	for _, seg := range strings.Split(cleanDir, "/") {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		info, err := root.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if !create {
				return agentloops.DomainError(fmt.Sprintf("directory %q does not exist", cur))
			}
			if mkErr := root.Mkdir(cur, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				if errors.Is(mkErr, os.ErrClosed) {
					return mkErr
				}
				return agentloops.DomainError(fmt.Sprintf("cannot create directory %q: %v", cur, mkErr))
			}
			info, err = root.Lstat(cur)
		}
		if err != nil {
			if errors.Is(err, os.ErrClosed) {
				return err
			}
			return agentloops.DomainError(fmt.Sprintf("cannot stat directory %q: %v", cur, err))
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return agentloops.DomainError(fmt.Sprintf("directory component %q must not be a symlink", cur))
		}
		if !info.IsDir() {
			return agentloops.DomainError(fmt.Sprintf("%q is not a directory", cur))
		}
	}
	return nil
}

func writeFileAtomic(root *os.Root, cleanPath string, data []byte, perm os.FileMode) error {
	dir := path.Dir(cleanPath)
	var (
		f       *os.File
		tmpPath string
	)
	for range 8 {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return fmt.Errorf("generate temp filename: %w", err)
		}
		name := ".agentloops-tmp-" + hex.EncodeToString(rnd[:])
		if dir == "." {
			tmpPath = name
		} else {
			tmpPath = dir + "/" + name
		}
		opened, err := root.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err == nil {
			f = opened
			break
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if errors.Is(err, os.ErrClosed) {
			return err
		}
		return agentloops.DomainError(fmt.Sprintf("cannot create temp file for %q: %v", cleanPath, err))
	}
	if f == nil {
		return agentloops.DomainError(fmt.Sprintf("cannot allocate unique temp file for %q", cleanPath))
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpPath)
		}
	}()

	if len(data) > 0 {
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return agentloops.DomainError(fmt.Sprintf("cannot write %q: %v", cleanPath, err))
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return agentloops.DomainError(fmt.Sprintf("cannot sync %q: %v", cleanPath, err))
	}
	if err := f.Close(); err != nil {
		return agentloops.DomainError(fmt.Sprintf("cannot close %q: %v", cleanPath, err))
	}
	if err := root.Rename(tmpPath, cleanPath); err != nil {
		if errors.Is(err, os.ErrClosed) {
			return err
		}
		return agentloops.DomainError(fmt.Sprintf("cannot commit %q: %v", cleanPath, err))
	}
	cleanup = false
	return nil
}

func isEqualOrWithinDir(rootDir, p string) bool {
	rel, err := filepath.Rel(rootDir, p)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// headTailBuffer keeps the first and the last bytes of a stream, up to limit bytes together,
// so the error at the end of a long build log is kept.
type headTailBuffer struct {
	head, tail []byte
	limit      int
	total      int64
}

func (b *headTailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.total += int64(n)
	take := min(n, b.limit/2-len(b.head))
	b.head = append(b.head, p[:take]...)
	p = p[take:]

	tailLimit := b.limit - b.limit/2
	b.tail = append(b.tail, p[max(0, len(p)-tailLimit):]...)
	if len(b.tail) > 2*tailLimit { // Trim rarely, so that small writes stay cheap.
		b.tail = append(b.tail[:0], b.tail[len(b.tail)-tailLimit:]...)
	}
	return n, nil
}

func (b *headTailBuffer) truncated() bool { return b.total > int64(b.limit) }

// truncatedSize returns the full size of a truncated stream, and 0 for a complete one.
func (b *headTailBuffer) truncatedSize() int64 {
	if b.truncated() {
		return b.total
	}
	return 0
}

func (b *headTailBuffer) String() string {
	if !b.truncated() {
		return strings.ToValidUTF8(string(b.head)+string(b.tail), "\uFFFD")
	}
	tail := b.tail[len(b.tail)-(b.limit-b.limit/2):]
	for i := 0; i < utf8.UTFMax-1 && len(tail) > 0 && !utf8.RuneStart(tail[0]); i++ {
		tail = tail[1:]
	}
	return strings.ToValidUTF8(string(trimIncompleteUTF8(b.head)), "\uFFFD") +
		fmt.Sprintf("\n...[truncated: %d bytes in total]...\n", b.total) +
		strings.ToValidUTF8(string(tail), "\uFFFD")
}
