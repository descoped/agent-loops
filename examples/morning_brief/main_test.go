package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentloops "github.com/descoped/agent-loops"
	llmclient "github.com/descoped/llm-client/go"
)

// scriptedProvider answers with fixed texts. It is the source of the checked-in cassette.
type scriptedProvider struct {
	llmclient.NoCalls
	answers []string
}

func (p *scriptedProvider) Name() string                 { return "scripted" }
func (p *scriptedProvider) Kind() llmclient.ProviderKind { return llmclient.ProviderKindAnthropic }
func (p *scriptedProvider) AuthMode() llmclient.ProviderAuthMode {
	return llmclient.AuthModeUnspecified
}
func (p *scriptedProvider) Chat() (llmclient.Chat, bool) { return p, true }
func (p *scriptedProvider) MinOutputTokens() uint32      { return 1 }
func (p *scriptedProvider) Close() error                 { return nil }
func (p *scriptedProvider) Capabilities() llmclient.ChatCapabilitySet {
	return llmclient.NewChatCapabilitySet(llmclient.CapabilityToolUse, llmclient.CapabilityStructuredOutputs)
}
func (p *scriptedProvider) ListModels(context.Context) ([]llmclient.ModelInfo, error) {
	return nil, nil
}
func (p *scriptedProvider) DispatchStream(context.Context, llmclient.LlmRequest) (*llmclient.ChunkStream, error) {
	return nil, llmclient.NewCapabilityUnsupportedError(llmclient.CapabilityStreaming)
}
func (p *scriptedProvider) Dispatch(context.Context, llmclient.LlmRequest) (*llmclient.LlmResponse, error) {
	if len(p.answers) == 0 {
		return nil, llmclient.NewInternalError("no scripted answer left")
	}
	text := p.answers[0]
	p.answers = p.answers[1:]
	in, out := uint64(600), uint64(120)
	return &llmclient.LlmResponse{
		ModelID:      defaultModel,
		Content:      []llmclient.ContentBlock{llmclient.TextBlock{Text: text}},
		FinishReason: llmclient.FinishReasonEndTurn{},
		Usage:        &llmclient.TokenUsage{InputTokens: &in, OutputTokens: &out},
	}, nil
}

const (
	goodPicks = `{"picks":[` +
		`{"id":"101","why":"You follow Go, and this looks at how its garbage collector works."},` +
		`{"id":"103","why":"Delivery guarantees are a classic distributed systems question."},` +
		`{"id":"104","why":"Other developers discuss how they test AI agents."},` +
		`{"id":"105","why":"A database you may already use, in an unusual role."},` +
		`{"id":"107","why":"A developer tool that takes a different approach to debugging."}]}`
	thinking = "Go, distributed systems, AI agents, databases and developer tools each have a story on the list."
)

func answersWithOneMistake() []string {
	// The first answer invents a story (999), so the verifier asks for a revision.
	return []string{thinking, strings.Replace(goodPicks, `"id":"107"`, `"id":"999"`, 1), thinking, goodPicks}
}

func TestMorningBriefEndToEndOffline(t *testing.T) {
	if os.Getenv("RECORD_CASSETTES") == "1" {
		rec := llmclient.NewRecordingProvider(&scriptedProvider{answers: answersWithOneMistake()})
		if _, _, err := writeBrief(context.Background(), sampleConfig(t.TempDir(), rec)); err != nil {
			t.Fatalf("record: %v", err)
		}
		raw, err := json.MarshalIndent(rec.IntoCassette("morning-brief"), "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join("cassettes", "anthropic.json"), append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	cfg, cleanup, err := offlineConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	text, res, err := writeBrief(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != agentloops.StopCompleted || res.Usage.Revisions != 1 || res.Usage.Turns != 4 {
		t.Fatalf("stop=%s revisions=%d turns=%d, want completed, 1 and 4", res.StopReason, res.Usage.Revisions, res.Usage.Turns)
	}
	for _, want := range []string{
		"1. A tour of the new Go garbage collector",
		"https://go.example.com/gc-tour",
		"https://news.ycombinator.com/item?id=104", // Ask HN has no link of its own
		"5. A debugger that runs backwards",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("brief lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "999") {
		t.Errorf("the invented story reached the brief:\n%s", text)
	}

	// The same day and interests again: the saved brief, no stories fetched and no model called.
	cfg.Provider = &scriptedProvider{}
	fetch := cfg.Stories
	cfg.Stories = func(context.Context) ([]story, error) { return nil, errors.New("must not fetch") }
	again, res, err := writeBrief(context.Background(), cfg)
	if err != nil || again != text || res.StopReason != agentloops.StopShortCircuited || res.Usage.TotalTokens() != 0 {
		t.Fatalf("second run = %s, %d tokens, err %v", res.StopReason, res.Usage.TotalTokens(), err)
	}

	// Other interests on the same day: a new brief.
	cfg.Interests, cfg.Stories = "Astronomy", fetch
	cfg.Provider = &scriptedProvider{answers: []string{thinking, goodPicks}}
	if _, res, err = writeBrief(context.Background(), cfg); err != nil || res.StopReason != agentloops.StopCompleted {
		t.Fatalf("other interests = %s, err %v", res.StopReason, err)
	}
}

func TestRepeatedMistakesSaveNothing(t *testing.T) {
	bad := `{"picks":[{"id":"999","why":"Invented."}]}`
	cfg := sampleConfig(t.TempDir(), &scriptedProvider{answers: []string{thinking, bad, thinking, bad, thinking, bad}})
	text, res, err := writeBrief(context.Background(), cfg)
	if text != "" || res.StopReason != agentloops.StopVerificationFailed || err == nil || !strings.Contains(err.Error(), `"999"`) {
		t.Fatalf("got text %q, stop %s, err %v", text, res.StopReason, err)
	}
	// The failure is not remembered: the next run can still write today's brief.
	cfg.Provider = &scriptedProvider{answers: []string{thinking, goodPicks}}
	if _, res, err = writeBrief(context.Background(), cfg); err != nil || res.StopReason != agentloops.StopCompleted {
		t.Fatalf("retry: stop %s, err %v", res.StopReason, err)
	}
}

func TestPicksVerifier(t *testing.T) {
	stories, err := sampleConfig("", nil).Stories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ content, code string }{
		"good":         {goodPicks, ""},
		"unknown id":   {strings.Replace(goodPicks, `"101"`, `"101 A tour"`, 1), "unknown_story"},
		"duplicate":    {strings.Replace(goodPicks, `"101"`, `"103"`, 1), "duplicate_story"},
		"too few":      {`{"picks":[]}`, "wrong_count"},
		"empty reason": {strings.Replace(goodPicks, "Other developers discuss how they test AI agents.", " ", 1), "bad_reason"},
		"long reason":  {strings.Replace(goodPicks, "Other developers", strings.Repeat("x", maxWhyRunes), 1), "bad_reason"},
		"not picks":    {`[]`, "invalid_json"},
	} {
		t.Run(name, func(t *testing.T) {
			v, err := picksVerifier{stories: byID(stories)}.Verify(context.Background(), agentloops.Artifact{Content: tc.content}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.code == "" {
				if !v.Passed {
					t.Fatalf("refused: %+v", v.Issues)
				}
				return
			}
			if v.Passed || len(v.Issues) != 1 || v.Issues[0].Code != tc.code {
				t.Fatalf("verdict %+v, want one issue %q", v, tc.code)
			}
		})
	}
}

func TestFetchFrontPage(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"hits":[
			{"objectID":"1","title":"Two\nlines \u001b[31mred","url":"https://a.example.com/x","points":3,"num_comments":2},
			{"objectID":"2","title":"Script link","url":"javascript:alert(1)"},
			{"objectID":"3","title":""}]}`))
	}))
	defer srv.Close()

	got, err := fetchFrontPage(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	want := []story{
		{ID: "1", Title: "Two lines [31mred", Site: "a.example.com", Points: 3, Comments: 2, URL: "https://a.example.com/x"},
		{ID: "2", Title: "Script link", Site: "news.ycombinator.com", URL: "https://news.ycombinator.com/item?id=2"},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	status = http.StatusServiceUnavailable
	if _, err := fetchFrontPage(context.Background(), srv.URL); err == nil {
		t.Fatal("a 503 was accepted")
	}
}

func TestAPIKeySources(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LLM_CLIENT_SECRETS_DIR", dir)
	t.Setenv("OPENAI_API_KEY", "")
	if _, err := apiKey("openai"); err == nil {
		t.Fatal("a missing key was accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "openai-api-key"), []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := apiKey("openai"); err != nil || key != "from-file" {
		t.Fatalf("got %q, %v", key, err)
	}
	t.Setenv("OPENAI_API_KEY", "from-env")
	if key, err := apiKey("openai"); err != nil || key != "from-env" {
		t.Fatalf("got %q, %v", key, err)
	}
}
