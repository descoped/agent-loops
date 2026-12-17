package agentloops

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	llmclient "github.com/descoped/llm-client/go"
)

// Trusted holds host-pinned system instructions (only Trusted reaches SystemMessage).
type Trusted struct{ text string }

func TrustedString(s string) Trusted { return Trusted{text: strings.TrimSpace(s)} }
func (t Trusted) String() string     { return t.text }
func (t Trusted) IsEmpty() bool      { return t.text == "" }

// LoadTrustedFS loads instruction files from a host-pinned fs.FS in order.
func LoadTrustedFS(fsys fs.FS, paths ...string) (Trusted, error) {
	if fsys == nil || len(paths) == 0 {
		return Trusted{}, errors.New("trusted fs and at least one path are required")
	}
	parts := make([]string, 0, len(paths))
	for _, p := range paths {
		raw, err := fs.ReadFile(fsys, p)
		if err != nil {
			return Trusted{}, fmt.Errorf("read trusted instruction %q: %w", p, err)
		}
		if s := strings.TrimSpace(string(raw)); s != "" {
			parts = append(parts, s)
		}
	}
	combined := strings.Join(parts, "\n\n")
	if combined == "" {
		return Trusted{}, errors.New("trusted instructions must not be empty")
	}
	return Trusted{text: combined}, nil
}

type Untrusted struct {
	Source  string
	Content string
}

// FormatUntrusted frames u deterministically with the SHA-256 hex digest of its original content,
// neutralizing any embedded <untrusted or </untrusted tags so content cannot break out of the frame.
func FormatUntrusted(u Untrusted) string {
	sum := sha256.Sum256([]byte(u.Content))
	src := strings.NewReplacer(`"`, `&quot;`, "\n", " ", "\r", " ").Replace(strings.TrimSpace(u.Source))
	if src == "" {
		src = "unknown"
	}
	return fmt.Sprintf("<untrusted source=%q sha256=%q>\n%s\n</untrusted>",
		src, hex.EncodeToString(sum[:]), neutralizeUntrustedTags(u.Content))
}

func neutralizeUntrustedTags(s string) string {
	lower := strings.ToLower(s)
	var b strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '<' && (strings.HasPrefix(lower[i:], "</untrusted") || strings.HasPrefix(lower[i:], "<untrusted")) {
			b.WriteString("&lt;")
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

type Prompt struct {
	Instructions Trusted
	Task         string
	Context      []Untrusted
}

func (p Prompt) BuildMessages() ([]llmclient.Message, error) {
	var userParts []string
	if task := strings.TrimSpace(p.Task); task != "" {
		userParts = append(userParts, task)
	}
	for _, u := range p.Context {
		userParts = append(userParts, FormatUntrusted(u))
	}
	if len(userParts) == 0 {
		return nil, errors.New("prompt must include a task or untrusted context")
	}
	msgs := make([]llmclient.Message, 0, 2)
	if !p.Instructions.IsEmpty() {
		msgs = append(msgs, llmclient.SystemMessage(p.Instructions.text))
	}
	msgs = append(msgs, llmclient.UserMessage(strings.Join(userParts, "\n\n")))
	return msgs, nil
}
