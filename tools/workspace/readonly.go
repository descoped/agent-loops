// Package workspace provides read-only and read-write workspace tools confined
// to a directory via Go's os.Root, preventing path traversal and symlink escapes.
package workspace

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

const (
	// DefaultMaxFileBytes is the default maximum bytes returned by read_file and scanned by search_text.
	DefaultMaxFileBytes = 64 * 1024
	// DefaultMaxMediaBytes is the default maximum raw file bytes returned by read_media (2 MiB).
	DefaultMaxMediaBytes = 2 * 1024 * 1024
	// DefaultMaxEntries is the default maximum entries returned by list_files.
	DefaultMaxEntries = 500
	// DefaultMaxMatches is the default maximum matches returned by search_text.
	DefaultMaxMatches = 100

	// maxNotSearched caps the paths that search_text reports as not searched.
	maxNotSearched = 100
)

// Option configures a ReadOnlySet.
type Option func(*ReadOnlySet)

// WithMaxFileBytes sets the byte cap for read_file and the per-file size limit for search_text.
func WithMaxFileBytes(n int) Option {
	return func(s *ReadOnlySet) {
		s.maxFileBytes = n
	}
}

// WithMaxEntries sets the maximum number of file paths returned by list_files.
func WithMaxEntries(n int) Option {
	return func(s *ReadOnlySet) {
		s.maxEntries = n
	}
}

// WithMaxMatches sets the maximum number of line matches returned by search_text.
func WithMaxMatches(n int) Option {
	return func(s *ReadOnlySet) {
		s.maxMatches = n
	}
}

// WithMaxMediaBytes sets the maximum raw file size accepted by read_media.
func WithMaxMediaBytes(n int) Option {
	return func(s *ReadOnlySet) {
		s.maxMediaBytes = n
	}
}

// ReadOnlySet manages a set of read-only workspace tools confined to an os.Root.
type ReadOnlySet struct {
	root          *os.Root
	access        agentloops.Access
	maxFileBytes  int
	maxMediaBytes int
	maxEntries    int
	maxMatches    int
}

// NewReadOnly opens rootDir with os.OpenRoot and returns a configured ReadOnlySet.
// When untrusted is true, tools report AccessUntrustedInput (still read-only);
// when false, tools report Access(0).
func NewReadOnly(rootDir string, untrusted bool, opts ...Option) (*ReadOnlySet, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, errors.New("rootDir must not be empty")
	}
	s := &ReadOnlySet{
		maxFileBytes:  DefaultMaxFileBytes,
		maxMediaBytes: DefaultMaxMediaBytes,
		maxEntries:    DefaultMaxEntries,
		maxMatches:    DefaultMaxMatches,
	}
	if untrusted {
		s.access = agentloops.AccessUntrustedInput
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.maxFileBytes <= 0 {
		return nil, errors.New("maxFileBytes must be positive")
	}
	if s.maxMediaBytes <= 0 {
		return nil, errors.New("maxMediaBytes must be positive")
	}
	if s.maxEntries <= 0 {
		return nil, errors.New("maxEntries must be positive")
	}
	if s.maxMatches <= 0 {
		return nil, errors.New("maxMatches must be positive")
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	s.root = root
	return s, nil
}

// Close releases the underlying os.Root file descriptor.
func (s *ReadOnlySet) Close() error {
	if s == nil || s.root == nil {
		return nil
	}
	return s.root.Close()
}

// Access returns the agentloops.Access mask assigned to tools in this set.
// It is always read-only (either 0 or AccessUntrustedInput).
func (s *ReadOnlySet) Access() agentloops.Access {
	return s.access
}

// Tools returns the read_file, list_files, and search_text tools bound to this workspace.
// Use ReadMediaTool to opt in to image/PDF reading (read_media) confined to the same os.Root.
func (s *ReadOnlySet) Tools() []agentloops.Tool {
	return []agentloops.Tool{
		s.readFileTool(),
		s.listFilesTool(),
		s.searchTextTool(),
	}
}

// ReadMediaTool returns a read-only os.Root-confined tool ("read_media") that reads
// allowlisted images (PNG, JPEG, GIF, WebP) and PDFs into ToolOutput.Media.
func (s *ReadOnlySet) ReadMediaTool() agentloops.Tool {
	return &readMediaTool{set: s}
}

type readMediaTool struct {
	set *ReadOnlySet
}

func (t *readMediaTool) Definition() llmclient.ToolDefinition {
	return llmclient.ToolDefinition{
		Name:        "read_media",
		Description: "Read an image (PNG, JPEG, GIF, WebP) or PDF file inside the workspace as media.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"path"},
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Relative slash-separated image or PDF path inside the workspace.",
				},
			},
		},
	}
}

func (t *readMediaTool) Access() agentloops.Access { return t.set.access }

func (t *readMediaTool) Execute(ctx context.Context, raw json.RawMessage) (agentloops.ToolOutput, error) {
	if err := ctx.Err(); err != nil {
		return agentloops.ToolOutput{}, err
	}
	var in readFileInput
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return agentloops.ToolOutput{Content: fmt.Sprintf("invalid arguments for \"read_media\": %v", err), IsError: true}, nil
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return agentloops.ToolOutput{Content: "invalid arguments for \"read_media\": unexpected trailing data", IsError: true}, nil
	}
	cleanPath, err := validateRelPath(in.Path, false)
	if err != nil {
		return agentloops.ToolOutput{Content: err.Error(), IsError: true}, nil
	}
	extMIME, ok := allowedMediaExt(cleanPath)
	if !ok {
		return agentloops.ToolOutput{Content: fmt.Sprintf("unsupported media file extension for %q (allowed: png, jpg, jpeg, gif, webp, pdf)", cleanPath), IsError: true}, nil
	}
	info, err := t.set.root.Lstat(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return agentloops.ToolOutput{}, err
		}
		return agentloops.ToolOutput{Content: fmt.Sprintf("cannot stat %q: %v", cleanPath, err), IsError: true}, nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return agentloops.ToolOutput{Content: fmt.Sprintf("%q must be a regular non-symlink file", cleanPath), IsError: true}, nil
	}
	f, err := t.set.root.Open(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return agentloops.ToolOutput{}, err
		}
		return agentloops.ToolOutput{Content: fmt.Sprintf("cannot open %q: %v", cleanPath, err), IsError: true}, nil
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return agentloops.ToolOutput{}, err
		}
		return agentloops.ToolOutput{Content: fmt.Sprintf("cannot stat %q: %v", cleanPath, err), IsError: true}, nil
	}
	if !finfo.Mode().IsRegular() {
		return agentloops.ToolOutput{Content: fmt.Sprintf("%q is not a regular file", cleanPath), IsError: true}, nil
	}

	data, err := io.ReadAll(io.LimitReader(f, int64(t.set.maxMediaBytes)+1))
	if err != nil {
		return agentloops.ToolOutput{Content: fmt.Sprintf("cannot read %q: %v", cleanPath, err), IsError: true}, nil
	}
	if len(data) == 0 {
		return agentloops.ToolOutput{Content: fmt.Sprintf("%q is empty", cleanPath), IsError: true}, nil
	}
	if len(data) > t.set.maxMediaBytes {
		return agentloops.ToolOutput{Content: fmt.Sprintf("%q exceeds max media size %d bytes", cleanPath, t.set.maxMediaBytes), IsError: true}, nil
	}
	if !matchesMediaMagic(extMIME, data) {
		return agentloops.ToolOutput{Content: fmt.Sprintf("%q file content does not match %s", cleanPath, extMIME), IsError: true}, nil
	}
	b64 := base64.StdEncoding.EncodeToString(data)
	var block llmclient.MediaBlock
	if extMIME == "application/pdf" {
		fn := path.Base(cleanPath)
		block = llmclient.DocumentBlock{Source: llmclient.Base64Source{MediaType: extMIME, Data: b64}, Filename: &fn}
	} else {
		block = llmclient.ImageBlock{Source: llmclient.Base64Source{MediaType: extMIME, Data: b64}}
	}
	meta, _ := json.Marshal(map[string]any{"path": cleanPath, "media_type": extMIME, "bytes": len(data)})
	return agentloops.ToolOutput{Content: string(meta), Media: []llmclient.MediaBlock{block}}, nil
}

func allowedMediaExt(rel string) (string, bool) {
	switch strings.ToLower(path.Ext(rel)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".gif":
		return "image/gif", true
	case ".webp":
		return "image/webp", true
	case ".pdf":
		return "application/pdf", true
	default:
		return "", false
	}
}

func matchesMediaMagic(wantMIME string, data []byte) bool {
	if wantMIME == "application/pdf" {
		return bytes.HasPrefix(data, []byte("%PDF-"))
	}
	return http.DetectContentType(data) == wantMIME
}

type readFileInput struct {
	Path string `json:"path"`
}

type readFileOutput struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
}

func (s *ReadOnlySet) readFileTool() agentloops.Tool {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"path"},
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Relative slash-separated file path inside the workspace.",
			},
		},
	}
	return agentloops.NewTypedTool("read_file", "Read a UTF-8 text file inside the workspace.", schema, s.access,
		func(ctx context.Context, in readFileInput) (readFileOutput, error) {
			if err := ctx.Err(); err != nil {
				return readFileOutput{}, err
			}
			cleanPath, err := validateRelPath(in.Path, false)
			if err != nil {
				return readFileOutput{}, agentloops.DomainError(err.Error())
			}
			info, err := s.root.Stat(cleanPath)
			if err != nil {
				if errors.Is(err, os.ErrClosed) {
					return readFileOutput{}, err
				}
				return readFileOutput{}, agentloops.DomainError(fmt.Sprintf("cannot stat %q: %v", cleanPath, err))
			}
			if !info.Mode().IsRegular() {
				return readFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q is not a regular file", cleanPath))
			}

			f, err := s.root.Open(cleanPath)
			if err != nil {
				if errors.Is(err, os.ErrClosed) {
					return readFileOutput{}, err
				}
				return readFileOutput{}, agentloops.DomainError(fmt.Sprintf("cannot open %q: %v", cleanPath, err))
			}
			defer func() { _ = f.Close() }()

			fInfo, err := f.Stat()
			if err != nil {
				return readFileOutput{}, agentloops.DomainError(fmt.Sprintf("cannot stat %q: %v", cleanPath, err))
			}
			if !fInfo.Mode().IsRegular() {
				return readFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q is not a regular file", cleanPath))
			}

			data, err := io.ReadAll(io.LimitReader(f, int64(s.maxFileBytes)+1))
			if err != nil {
				return readFileOutput{}, agentloops.DomainError(fmt.Sprintf("cannot read %q: %v", cleanPath, err))
			}
			if bytes.IndexByte(data, 0) >= 0 {
				return readFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q contains binary data", cleanPath))
			}
			truncated := false
			if len(data) > s.maxFileBytes {
				truncated = true
				data = trimIncompleteUTF8(data[:s.maxFileBytes])
			}
			if !utf8.Valid(data) {
				return readFileOutput{}, agentloops.DomainError(fmt.Sprintf("%q is not valid UTF-8 text", cleanPath))
			}
			return readFileOutput{
				Path:      cleanPath,
				Content:   string(data),
				Truncated: truncated,
			}, nil
		},
	)
}

type listFilesInput struct {
	Dir string `json:"dir,omitempty"`
}

type listFilesOutput struct {
	Entries   []string `json:"entries"`
	Truncated bool     `json:"truncated"`
}

func (s *ReadOnlySet) listFilesTool() agentloops.Tool {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"dir": map[string]any{
				"type":        "string",
				"description": "Optional relative directory inside the workspace (defaults to '.').",
			},
		},
	}
	return agentloops.NewTypedTool("list_files", "List relative file paths under a workspace directory.", schema, s.access,
		func(ctx context.Context, in listFilesInput) (listFilesOutput, error) {
			if err := ctx.Err(); err != nil {
				return listFilesOutput{}, err
			}
			dir := "."
			if in.Dir != "" {
				var err error
				dir, err = validateRelPath(in.Dir, true)
				if err != nil {
					return listFilesOutput{}, agentloops.DomainError(err.Error())
				}
			}
			if err := s.ensureDir(dir); err != nil {
				return listFilesOutput{}, err
			}

			entries := []string{}
			truncated := false
			err := fs.WalkDir(s.root.FS(), dir, func(p string, d fs.DirEntry, walkErr error) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if walkErr != nil {
					if p == dir {
						return agentloops.DomainError(fmt.Sprintf("cannot access %q: %v", dir, walkErr))
					}
					return nil
				}
				if p == dir || d.IsDir() {
					return nil
				}
				if d.Type()&fs.ModeSymlink != 0 {
					ok, err := s.isSafeSymlinkFile(p)
					if err != nil {
						return err
					}
					if !ok {
						return nil
					}
				} else if !d.Type().IsRegular() {
					return nil
				}
				if len(entries) >= s.maxEntries {
					truncated = true
					return fs.SkipAll
				}
				entries = append(entries, p)
				return nil
			})
			if err != nil {
				return listFilesOutput{}, err
			}
			slices.Sort(entries)
			return listFilesOutput{
				Entries:   entries,
				Truncated: truncated,
			}, nil
		},
	)
}

// Match represents a single matching line returned by search_text.
type Match struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type searchTextInput struct {
	Query string `json:"query"`
	Dir   string `json:"dir,omitempty"`
}

type searchTextOutput struct {
	Matches   []Match `json:"matches"`
	Truncated bool    `json:"truncated"`
	// NotSearched lists files over the size limit, and files and directories that cannot be read.
	NotSearched          []string `json:"not_searched,omitempty"`
	NotSearchedTruncated bool     `json:"not_searched_truncated,omitempty"`
}

func (o *searchTextOutput) addNotSearched(p string) {
	if len(o.NotSearched) >= maxNotSearched {
		o.NotSearchedTruncated = true
		return
	}
	o.NotSearched = append(o.NotSearched, p)
}

var errFileTooLarge = errors.New("file exceeds the size limit")

func (s *ReadOnlySet) searchTextTool() agentloops.Tool {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"query"},
		"properties": map[string]any{
			"query": map[string]any{
				"type":        "string",
				"description": "Non-empty substring to search for.",
			},
			"dir": map[string]any{
				"type":        "string",
				"description": "Optional relative directory inside the workspace (defaults to '.').",
			},
		},
	}
	return agentloops.NewTypedTool("search_text", "Search UTF-8 text files inside the workspace for a substring. Files that are too large to search are listed in not_searched.", schema, s.access,
		func(ctx context.Context, in searchTextInput) (searchTextOutput, error) {
			if err := ctx.Err(); err != nil {
				return searchTextOutput{}, err
			}
			if in.Query == "" {
				return searchTextOutput{}, agentloops.DomainError("query must not be empty")
			}
			dir := "."
			if in.Dir != "" {
				var err error
				dir, err = validateRelPath(in.Dir, true)
				if err != nil {
					return searchTextOutput{}, agentloops.DomainError(err.Error())
				}
			}
			if err := s.ensureDir(dir); err != nil {
				return searchTextOutput{}, err
			}

			out := searchTextOutput{Matches: []Match{}}
			err := fs.WalkDir(s.root.FS(), dir, func(p string, d fs.DirEntry, walkErr error) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if walkErr != nil {
					if p == dir {
						return agentloops.DomainError(fmt.Sprintf("cannot access %q: %v", dir, walkErr))
					}
					out.addNotSearched(p)
					return nil
				}
				if d.IsDir() {
					return nil
				}
				if d.Type()&fs.ModeSymlink != 0 {
					ok, err := s.isSafeSymlinkFile(p)
					if err != nil {
						return err
					}
					if !ok {
						return nil
					}
				} else if !d.Type().IsRegular() {
					return nil
				}
				fileMatches, capped, err := s.searchFile(p, in.Query, s.maxMatches-len(out.Matches))
				if err != nil {
					if errors.Is(err, os.ErrClosed) {
						return err
					}
					out.addNotSearched(p)
					return nil
				}
				out.Matches = append(out.Matches, fileMatches...)
				if capped {
					out.Truncated = true
					return fs.SkipAll
				}
				return nil
			})
			if err != nil {
				return searchTextOutput{}, err
			}
			return out, nil
		},
	)
}

func (s *ReadOnlySet) isSafeSymlinkFile(relPath string) (bool, error) {
	info, err := s.root.Stat(relPath)
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return false, err
		}
		return false, nil
	}
	return info.Mode().IsRegular(), nil
}

func (s *ReadOnlySet) ensureDir(dir string) error {
	info, err := s.root.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return err
		}
		return agentloops.DomainError(fmt.Sprintf("cannot open directory %q: %v", dir, err))
	}
	if !info.IsDir() {
		return agentloops.DomainError(fmt.Sprintf("%q is not a directory", dir))
	}
	return nil
}

func (s *ReadOnlySet) searchFile(relPath, query string, remaining int) ([]Match, bool, error) {
	f, err := s.root.Open(relPath)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, err
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(s.maxFileBytes)+1))
	if err != nil {
		return nil, false, err
	}
	// Skip binary files containing NUL bytes, before the size check: only text files are reported.
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, false, nil
	}
	if len(data) > s.maxFileBytes {
		return nil, false, errFileTooLarge
	}

	var found []Match
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if !strings.Contains(line, query) {
			continue
		}
		if len(found) >= remaining {
			return found, true, nil
		}
		found = append(found, Match{
			Path: relPath,
			Line: i + 1,
			Text: line,
		})
	}
	return found, false, nil
}

func validateRelPath(p string, allowDot bool) (string, error) {
	if p == "" {
		return "", errors.New("path must not be empty")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("invalid path %q: contains NUL byte", p)
	}
	if strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("invalid path %q: backslashes are not allowed", p)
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
	if cleaned == "." && !allowDot {
		return "", fmt.Errorf("invalid path %q: must refer to a file", p)
	}
	if !fs.ValidPath(cleaned) {
		return "", fmt.Errorf("invalid path %q", p)
	}
	return cleaned, nil
}

func trimIncompleteUTF8(b []byte) []byte {
	// Trim at most 3 trailing bytes if they form an incomplete UTF-8 sequence.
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
