package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	agentloops "github.com/descoped/agent-loops"
)

const (
	defaultLockTimeout  = 5 * time.Second
	defaultStaleLockTTL = 30 * time.Second
	minLockBackoff      = 5 * time.Millisecond
	maxLockBackoff      = 50 * time.Millisecond
)

var _ agentloops.StateStore = (*FSStateStore)(nil)

// FSOption configures FSStateStore.
type FSOption func(*FSStateStore)

// WithLockTimeout sets how long Save waits to acquire the per-key lockfile.
func WithLockTimeout(d time.Duration) FSOption {
	return func(s *FSStateStore) {
		s.lockTimeout = d
	}
}

// WithStaleLockTTL sets the age after which an existing lockfile is treated as stale and reclaimed.
// Locks are not refreshed while held, so this TTL should exceed the worst-case duration of a single Save.
func WithStaleLockTTL(d time.Duration) FSOption {
	return func(s *FSStateStore) {
		s.staleLockTTL = d
	}
}

// FSStateStore persists versioned documents under a local root directory using
// O_CREATE|O_EXCL lockfiles and atomic temp-file renames for cross-process CAS.
// Document.Version is the SHA-256 hex digest of the stored content bytes, so
// reverting content (A -> B -> A) yields the original version string.
type FSStateStore struct {
	rootDir      string
	lockTimeout  time.Duration
	staleLockTTL time.Duration
}

// NewFSStateStore creates an FSStateStore rooted at rootDir.
func NewFSStateStore(rootDir string, opts ...FSOption) (*FSStateStore, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, errors.New("rootDir must not be empty")
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve rootDir: %w", err)
	}
	if err := os.MkdirAll(absRoot, 0o700); err != nil {
		return nil, fmt.Errorf("create rootDir: %w", err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("stat rootDir: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("rootDir %q is not a directory", rootDir)
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("eval symlinks for rootDir: %w", err)
	}

	s := &FSStateStore{
		rootDir:      canonRoot,
		lockTimeout:  defaultLockTimeout,
		staleLockTTL: defaultStaleLockTTL,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.lockTimeout <= 0 {
		return nil, errors.New("lockTimeout must be positive")
	}
	if s.staleLockTTL <= 0 {
		return nil, errors.New("staleLockTTL must be positive")
	}
	return s, nil
}

func validateFSKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("state key must not be empty")
	}
	if strings.ContainsRune(key, 0) {
		return fmt.Errorf("invalid state key %q: contains NUL byte", key)
	}
	if strings.ContainsRune(key, '\\') {
		return fmt.Errorf("invalid state key %q: contains backslash", key)
	}
	if strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") || filepath.IsAbs(key) {
		return fmt.Errorf("invalid state key %q: must be relative without leading or trailing slash", key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid state key %q: contains invalid path segment %q", key, seg)
		}
		if strings.HasSuffix(seg, ".lock") {
			return fmt.Errorf("invalid state key %q: reserved .lock suffix in segment %q", key, seg)
		}
		if strings.HasPrefix(seg, ".tmp-") {
			return fmt.Errorf("invalid state key %q: reserved .tmp- prefix in segment %q", key, seg)
		}
	}
	if path.Clean(key) != key {
		return fmt.Errorf("invalid state key %q: must be clean slash path", key)
	}
	return nil
}

func (s *FSStateStore) resolveTarget(key string) (string, error) {
	if err := validateFSKey(key); err != nil {
		return "", err
	}
	target := filepath.Join(s.rootDir, filepath.FromSlash(key))
	if !isWithinRoot(s.rootDir, target) {
		return "", fmt.Errorf("state key %q escapes root directory", key)
	}
	return target, nil
}

func isWithinRoot(rootDir, p string) bool {
	rel, err := filepath.Rel(rootDir, p)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isEqualOrWithinRoot(rootDir, p string) bool {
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

func (s *FSStateStore) verifyDirContainment(dir string) error {
	canonDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve state directory: %w", err)
	}
	if !isEqualOrWithinRoot(s.rootDir, canonDir) {
		return errors.New("state directory escapes root directory")
	}
	return nil
}

// Load reads key from rootDir and returns its content and SHA-256 hex version,
// or agentloops.ErrNotFound when absent.
func (s *FSStateStore) Load(ctx context.Context, key string) (agentloops.Document, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.Document{}, err
	}
	target, err := s.resolveTarget(key)
	if err != nil {
		return agentloops.Document{}, err
	}
	if err := s.verifyDirContainment(filepath.Dir(target)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return agentloops.Document{}, agentloops.ErrNotFound
		}
		return agentloops.Document{}, err
	}
	linfo, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return agentloops.Document{}, agentloops.ErrNotFound
		}
		return agentloops.Document{}, fmt.Errorf("stat state %q: %w", key, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return agentloops.Document{}, fmt.Errorf("state %q must not be a symlink", key)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return agentloops.Document{}, agentloops.ErrNotFound
		}
		return agentloops.Document{}, fmt.Errorf("read state %q: %w", key, err)
	}
	return agentloops.Document{
		Key:     key,
		Content: data,
		Version: sha256Hex(data),
	}, nil
}

func (s *FSStateStore) ensureSafeDir(key string) (string, error) {
	dirRel := path.Dir(key)
	if dirRel == "." {
		return s.rootDir, nil
	}
	cur := s.rootDir
	for _, seg := range strings.Split(dirRel, "/") {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.Mkdir(cur, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return "", fmt.Errorf("create state parent dir: %w", mkErr)
			}
			info, err = os.Lstat(cur)
		}
		if err != nil {
			return "", fmt.Errorf("stat state parent dir: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("state directory component %q must not be a symlink", seg)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("state directory component %q is not a directory", seg)
		}
	}
	if err := s.verifyDirContainment(cur); err != nil {
		return "", err
	}
	return cur, nil
}

// Save atomically persists doc under a per-key lockfile, enforcing CAS semantics.
func (s *FSStateStore) Save(ctx context.Context, doc agentloops.Document) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	target, err := s.resolveTarget(doc.Key)
	if err != nil {
		return "", err
	}
	dir, err := s.ensureSafeDir(doc.Key)
	if err != nil {
		return "", err
	}

	lockPath := target + ".lock"
	release, err := s.acquireLock(ctx, doc.Key, lockPath)
	if err != nil {
		return "", err
	}
	defer release()

	if linfo, err := os.Lstat(target); err == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("state %q must not be a symlink", doc.Key)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat existing state %q: %w", doc.Key, err)
	}

	existing, err := os.ReadFile(target)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if doc.Version != "" {
			return "", agentloops.ErrVersionConflict
		}
	case err != nil:
		return "", fmt.Errorf("read existing state %q: %w", doc.Key, err)
	default:
		if doc.Version == "" || sha256Hex(existing) != doc.Version {
			return "", agentloops.ErrVersionConflict
		}
	}

	if err := writeAtomic(dir, target, doc.Content); err != nil {
		return "", fmt.Errorf("write state %q: %w", doc.Key, err)
	}
	return sha256Hex(doc.Content), nil
}

func (s *FSStateStore) acquireLock(ctx context.Context, key, lockPath string) (func(), error) {
	deadline := time.Now().Add(s.lockTimeout)
	backoff := minLockBackoff

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			acquiredInfo, statErr := f.Stat()
			_, _ = fmt.Fprintf(f, "pid=%d\n", os.Getpid())
			_ = f.Close()
			return func() {
				if statErr != nil {
					_ = os.Remove(lockPath)
					return
				}
				if curInfo, err := os.Lstat(lockPath); err == nil && os.SameFile(acquiredInfo, curInfo) {
					_ = os.Remove(lockPath)
				}
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("acquire lock %q: %w", key, err)
		}

		// Reclaim lockfile if its mtime exceeds staleLockTTL.
		if info, statErr := os.Lstat(lockPath); statErr == nil && time.Since(info.ModTime()) > s.staleLockTTL {
			if s.reclaimStaleLock(lockPath, info) {
				continue
			}
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("acquire lock %q: timed out after %s", key, s.lockTimeout)
		}
		wait := min(backoff, remaining)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, maxLockBackoff)
	}
}

func (s *FSStateStore) reclaimStaleLock(lockPath string, staleInfo os.FileInfo) bool {
	reclaimPath := lockPath + ".reclaim"
	rf, err := os.OpenFile(reclaimPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		// If a previous reclaimer crashed holding .reclaim past staleLockTTL, clear it.
		if errors.Is(err, os.ErrExist) {
			if rInfo, statErr := os.Lstat(reclaimPath); statErr == nil && time.Since(rInfo.ModTime()) > s.staleLockTTL {
				_ = os.Remove(reclaimPath)
			}
		}
		return false
	}
	reclaimInfo, rStatErr := rf.Stat()
	_ = rf.Close()
	defer func() {
		if rStatErr != nil {
			_ = os.Remove(reclaimPath)
			return
		}
		if cur, err := os.Lstat(reclaimPath); err == nil && os.SameFile(reclaimInfo, cur) {
			_ = os.Remove(reclaimPath)
		}
	}()

	curInfo, err := os.Lstat(lockPath)
	if err != nil || !os.SameFile(staleInfo, curInfo) || time.Since(curInfo.ModTime()) <= s.staleLockTTL {
		return false
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tombstone := fmt.Sprintf("%s.stale-%d-%s", lockPath, os.Getpid(), hex.EncodeToString(rnd[:]))
	if err := os.Rename(lockPath, tombstone); err != nil {
		return false
	}
	if tombInfo, err := os.Lstat(tombstone); err == nil && os.SameFile(staleInfo, tombInfo) {
		_ = os.Remove(tombstone)
	}
	return true
}

func writeAtomic(dir, target string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if len(data) > 0 {
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("write temp file: %w", err)
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	// Parent directory fsync is intentionally omitted for local harness use;
	// the file contents are synced before the atomic rename.
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	cleanup = false
	return nil
}
