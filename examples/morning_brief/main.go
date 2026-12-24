// Command morning_brief picks the five Hacker News stories that best match your interests and says why.
//
// It is the smallest complete example of a useful agent: one model, no tools, and a check in ordinary code.
//
//	go run ./examples/morning_brief                                        # offline: sample stories, recorded answers
//	go run ./examples/morning_brief --live                                 # today's front page, Anthropic
//	go run ./examples/morning_brief --live --interests "Rust, astronomy"
//	go run ./examples/morning_brief --live --provider openai               # or gemini
//	go run ./examples/morning_brief --live --provider ollama --model NAME  # a local model, no key
//
// The key comes from ANTHROPIC_API_KEY, OPENAI_API_KEY or GEMINI_API_KEY, or else from llm-client's secrets directory:
// a file such as anthropic-api-key in LLM_CLIENT_SECRETS_DIR (default ~/.config/llm-client/secrets).
//
// Briefs and traces are saved in the --state directory (default: agent-loops/morning-brief in the user cache directory).
// There is one brief per day and set of interests: running again prints the saved one, and --state with another directory
// writes a new one. A file named KILL in that directory stops the run.
//
// The exit code is the run's StopReason.ExitCode(): 0 for a brief, new or saved, and 3 when the kill switch is set.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	llmclient "github.com/descoped/llm-client/go"
)

const (
	sampleDate       = "2026-12-24"
	defaultInterests = "Go, distributed systems, databases, AI agents and developer tools"
	defaultModel     = "claude-haiku-5-5"
)

func main() { os.Exit(run()) }

func run() int {
	live := flag.Bool("live", false, "read today's front page and call a model")
	interests := flag.String("interests", defaultInterests, "what you want to read about (with --live)")
	provider := flag.String("provider", "anthropic", "anthropic, openai, gemini or ollama (with --live)")
	model := flag.String("model", "", "model name (with --live; default: a small model of the provider)")
	stateDir := flag.String("state", "", "directory for saved briefs and traces (with --live; default: the user cache directory)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	configure := offlineConfig
	if *live {
		configure = func() (briefConfig, func(), error) { return liveConfig(*provider, *model, *interests, *stateDir) }
	}
	cfg, cleanup, err := configure()
	if err != nil {
		fmt.Fprintln(os.Stderr, "morning_brief:", err)
		return 1
	}
	defer cleanup()

	text, res, err := writeBrief(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "morning_brief: %s: %v\n", res.StopReason, err)
		return max(res.StopReason.ExitCode(), 1)
	}
	fmt.Print(text)
	fmt.Fprintf(os.Stderr, "\n%s (model calls: %d, revisions: %d, tokens: %d)\n",
		res.StopReason, res.Usage.Turns, res.Usage.Revisions, res.Usage.TotalTokens())
	return res.StopReason.ExitCode()
}

func offlineConfig() (briefConfig, func(), error) {
	raw, err := embeddedFS.ReadFile("cassettes/anthropic.json")
	if err != nil {
		return briefConfig{}, nil, err
	}
	var cassette llmclient.LlmCassette
	if err := json.Unmarshal(raw, &cassette); err != nil {
		return briefConfig{}, nil, fmt.Errorf("decode cassette: %w", err)
	}
	dir, err := os.MkdirTemp("", "morning-brief-*")
	if err != nil {
		return briefConfig{}, nil, err
	}
	prov := llmclient.NewReplayProvider(llmclient.ProviderKindAnthropic, cassette)
	return sampleConfig(dir, prov), func() { _ = prov.Close(); _ = os.RemoveAll(dir) }, nil
}

func sampleConfig(dir string, prov llmclient.Provider) briefConfig {
	return briefConfig{
		StateDir: dir, Date: sampleDate, Interests: defaultInterests, Provider: prov, Model: defaultModel,
		Stories: func(context.Context) ([]story, error) {
			raw, err := embeddedFS.ReadFile("frontpage.json")
			if err != nil {
				return nil, err
			}
			return parseFrontPage(raw)
		},
	}
}

func liveConfig(provider, model, interests, stateDir string) (briefConfig, func(), error) {
	if strings.TrimSpace(interests) == "" {
		return briefConfig{}, nil, errors.New("--interests must not be empty")
	}
	if stateDir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return briefConfig{}, nil, err
		}
		stateDir = filepath.Join(cache, "agent-loops", "morning-brief")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return briefConfig{}, nil, err
	}
	prov, model, err := openProvider(provider, model)
	if err != nil {
		return briefConfig{}, nil, err
	}
	return briefConfig{
		StateDir: stateDir, Date: time.Now().Format(time.DateOnly), Interests: interests, Provider: prov, Model: model,
		Stories: func(ctx context.Context) ([]story, error) { return fetchFrontPage(ctx, frontPageURL) },
	}, func() { _ = prov.Close() }, nil
}

func openProvider(name, model string) (llmclient.Provider, string, error) {
	var open func(string, ...llmclient.DirectOption) (llmclient.Provider, error)
	var small string
	switch name {
	case "anthropic":
		open, small = llmclient.Anthropic, defaultModel
	case "openai":
		open, small = llmclient.OpenAI, "gpt-6-luna"
	case "gemini":
		open, small = llmclient.Gemini, "gemini-3.5-flash-lite"
	case "ollama":
		if model == "" {
			return nil, "", errors.New("--provider ollama needs --model (see `ollama list`)")
		}
		prov, err := llmclient.OpenAICompatible("http://127.0.0.1:11434", "")
		return prov, model, err
	default:
		return nil, "", fmt.Errorf("unknown provider %q", name)
	}
	if model == "" {
		model = small
	}
	key, err := apiKey(name)
	if err != nil {
		return nil, "", err
	}
	prov, err := open(key)
	return prov, model, err
}

// apiKey finds a provider's key where llm-client's own live tests do: the environment first, then the secrets directory.
func apiKey(provider string) (string, error) {
	env := strings.ToUpper(provider) + "_API_KEY"
	if key := strings.TrimSpace(os.Getenv(env)); key != "" {
		return key, nil
	}
	dir := os.Getenv("LLM_CLIENT_SECRETS_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config", "llm-client", "secrets")
	}
	raw, err := os.ReadFile(filepath.Join(dir, provider+"-api-key"))
	if err != nil {
		return "", fmt.Errorf("%s is not set, and: %w", env, err)
	}
	if key := strings.TrimSpace(string(raw)); key != "" {
		return key, nil
	}
	return "", fmt.Errorf("%s is not set, and the key file is empty", env)
}
