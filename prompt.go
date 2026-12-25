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
	// Media holds untrusted user-turn images or PDFs framed alongside Content.
	// Trusted instructions remain strictly text-only.
	Media []llmclient.MediaBlock
}

// FormatUntrusted frames u deterministically with the SHA-256 hex digest of its original content
// (and media_sha256 digests when u.Media is present), neutralizing any embedded <untrusted or
// </untrusted tags so content cannot break out of the frame.
func FormatUntrusted(u Untrusted) string {
	sum := sha256.Sum256([]byte(u.Content))
	src := strings.NewReplacer(`"`, `&quot;`, "\n", " ", "\r", " ").Replace(strings.TrimSpace(u.Source))
	if src == "" {
		src = "unknown"
	}
	mediaAttr := ""
	if len(u.Media) > 0 {
		digests := make([]string, len(u.Media))
		for i, m := range u.Media {
			digests[i] = mediaBlockSHA256(m)
		}
		mediaAttr = fmt.Sprintf(" media_sha256=%q", strings.Join(digests, ","))
	}
	return fmt.Sprintf("<untrusted source=%q sha256=%q%s>\n%s\n</untrusted>",
		neutralizeUntrustedTags(src), hex.EncodeToString(sum[:]), mediaAttr, neutralizeUntrustedTags(u.Content))
}

func mediaSourceInfo(m llmclient.MediaBlock) (payload string, size int, ok bool) {
	var src llmclient.MediaSource
	switch b := m.(type) {
	case llmclient.ImageBlock:
		src = b.Source
	case llmclient.DocumentBlock:
		src = b.Source
	default:
		return "", 0, false
	}
	switch s := src.(type) {
	case llmclient.Base64Source:
		return s.MediaType + ":" + s.Data, len(s.Data), true
	case llmclient.URLSource:
		return s.URL, len(s.URL), true
	default:
		return "", 0, false
	}
}

func mediaBlockSHA256(m llmclient.MediaBlock) string {
	payload, _, _ := mediaSourceInfo(m)
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func neutralizeUntrustedTags(s string) string {
	var b strings.Builder
	for i := range len(s) {
		if s[i] == '<' && (hasPrefixFold(s[i:], "</untrusted") || hasPrefixFold(s[i:], "<untrusted")) {
			b.WriteString("&lt;")
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// hasPrefixFold compares bytes of the original text. A lowered copy of the text has other byte positions: some
// characters, such as U+212A, change length.
func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

type Prompt struct {
	Instructions Trusted
	Task         string
	Context      []Untrusted
}

func (p Prompt) BuildMessages() ([]llmclient.Message, error) {
	hasMedia := false
	for _, u := range p.Context {
		if len(u.Media) > 0 {
			if _, ok := mediaBlocksBytes(u.Media); !ok {
				return nil, errors.New("untrusted media contains unsupported or nil block")
			}
			hasMedia = true
		}
	}
	task := strings.TrimSpace(p.Task)
	if task == "" && len(p.Context) == 0 {
		return nil, errors.New("prompt must include a task or untrusted context")
	}
	msgs := make([]llmclient.Message, 0, 2)
	if !p.Instructions.IsEmpty() {
		msgs = append(msgs, llmclient.SystemMessage(p.Instructions.text))
	}
	if !hasMedia {
		userParts := make([]string, 0, 1+len(p.Context))
		if task != "" {
			userParts = append(userParts, task)
		}
		for _, u := range p.Context {
			userParts = append(userParts, FormatUntrusted(u))
		}
		msgs = append(msgs, llmclient.UserMessage(strings.Join(userParts, "\n\n")))
		return msgs, nil
	}
	blocks := make([]llmclient.ContentBlock, 0, 1+len(p.Context)*2)
	if task != "" {
		blocks = append(blocks, llmclient.TextBlock{Text: task})
	}
	for _, u := range p.Context {
		blocks = append(blocks, llmclient.TextBlock{Text: FormatUntrusted(u)})
		for _, m := range u.Media {
			blocks = append(blocks, m)
		}
	}
	msgs = append(msgs, llmclient.Message{Role: llmclient.RoleUser, Content: blocks})
	return msgs, nil
}
