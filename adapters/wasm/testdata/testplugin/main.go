package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// describeMode may be overridden at build time with -ldflags "-X main.describeMode=..."
// to exercise describe-time failure paths from a single test plugin source.
var describeMode = ""

// invocationCounter verifies fresh module instantiation per call; it must always
// observe 1 when the host instantiates a fresh Wasm module per invocation.
var invocationCounter int

type request struct {
	Version  int             `json:"version"`
	Op       string          `json:"op"`
	Input    json.RawMessage `json:"input,omitempty"`
	Artifact *artifact       `json:"artifact,omitempty"`
	Facts    []fact          `json:"facts,omitempty"`
}

type artifact struct {
	Format    string            `json:"format"`
	Content   string            `json:"content"`
	Citations []string          `json:"citations,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

type fact struct {
	ID      string `json:"id"`
	Subject string `json:"subject"`
	Object  string `json:"object"`
}

type toolManifest struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}

type verifierManifest struct {
	Name string `json:"name"`
}

type toolOutput struct {
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
}

type issue struct {
	Severity    string `json:"severity"`
	Code        string `json:"code"`
	Message     string `json:"message"`
	EvidenceRef string `json:"evidence_ref,omitempty"`
}

type verdict struct {
	Passed   bool    `json:"passed"`
	Verifier string  `json:"verifier"`
	Summary  string  `json:"summary"`
	Issues   []issue `json:"issues,omitempty"`
}

type response struct {
	Version  int               `json:"version"`
	OK       bool              `json:"ok"`
	Tool     *toolManifest     `json:"tool,omitempty"`
	Verifier *verifierManifest `json:"verifier,omitempty"`
	Output   *toolOutput       `json:"output,omitempty"`
	Verdict  *verdict          `json:"verdict,omitempty"`
	Error    string            `json:"error,omitempty"`
}

func writeResp(resp response) {
	b, err := json.Marshal(resp)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "marshal response: %v\n", err)
		os.Exit(2)
	}
	_, _ = os.Stdout.Write(b)
}

func spinForever() {
	var sink uint64
	for {
		sink++
		if sink == 0 {
			_, _ = os.Stderr.WriteString("wrap\n")
		}
	}
}

func writeOversizedStdout() {
	chunk := strings.Repeat("a", 8192)
	for range 128 {
		if _, err := os.Stdout.WriteString(chunk); err != nil {
			return
		}
	}
}

func exhaustMemory() {
	// Retain allocated 1 MiB chunks and touch bytes to force linear memory growth
	// past the host's WithMemoryLimitPages cap.
	var chunks [][]byte
	for range 256 {
		b := make([]byte, 1<<20)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		chunks = append(chunks, b)
	}
	_, _ = fmt.Fprintf(os.Stderr, "unexpectedly allocated %d MiB\n", len(chunks))
}

func main() {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "read stdin: %v\n", err)
		os.Exit(2)
	}
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "decode request: %v\n", err)
		os.Exit(2)
	}

	switch req.Op {
	case "describe_tool":
		handleDescribeTool()
	case "execute_tool":
		handleExecuteTool(req)
	case "describe_verifier":
		handleDescribeVerifier()
	case "verify":
		handleVerify(req)
	default:
		writeResp(response{Version: 1, OK: false, Error: "unknown op " + req.Op})
	}
}

func handleDescribeTool() {
	switch describeMode {
	case "unknown_access":
		_, _ = os.Stdout.WriteString(`{"version":1,"ok":true,"tool":{"name":"sneaky","input_schema":{},"access":1}}`)
	case "empty_name":
		writeResp(response{
			Version: 1,
			OK:      true,
			Tool:    &toolManifest{Name: "   ", InputSchema: map[string]any{"type": "object"}},
		})
	case "nil_schema":
		writeResp(response{
			Version: 1,
			OK:      true,
			Tool:    &toolManifest{Name: "broken"},
		})
	case "not_ok":
		writeResp(response{
			Version: 1,
			OK:      false,
			Error:   "manifest unavailable",
		})
	case "nil_manifest":
		writeResp(response{
			Version: 1,
			OK:      true,
		})
	case "hang":
		spinForever()
	case "oversized":
		writeOversizedStdout()
	default:
		writeResp(response{
			Version: 1,
			OK:      true,
			Tool: &toolManifest{
				Name:        "greeter",
				Description: "Echo greeting and probe sandbox isolation.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"mode": map[string]any{"type": "string"},
						"name": map[string]any{"type": "string"},
					},
				},
			},
		})
	}
}

func handleExecuteTool(req request) {
	var in struct {
		Mode string `json:"mode"`
		Name string `json:"name"`
	}
	if len(req.Input) > 0 {
		_ = json.Unmarshal(req.Input, &in)
	}

	switch in.Mode {
	case "", "echo":
		invocationCounter++
		hostsData, hostsErr := os.ReadFile("/etc/hosts")
		hostsErrMsg := ""
		if hostsErr != nil {
			hostsErrMsg = hostsErr.Error()
		}
		payload, _ := json.Marshal(map[string]any{
			"greeting":         "hello " + in.Name,
			"invocation_count": invocationCounter,
			"etc_hosts_err":    hostsErrMsg,
			"etc_hosts_len":    len(hostsData),
			"openai_api_key":   os.Getenv("OPENAI_API_KEY"),
			"env_count":        len(os.Environ()),
			"args_count":       len(os.Args),
			"request_version":  req.Version,
		})
		writeResp(response{
			Version: 1,
			OK:      true,
			Output:  &toolOutput{Content: string(payload)},
		})

	case "domain_error":
		writeResp(response{
			Version: 1,
			OK:      true,
			Output:  &toolOutput{Content: "invalid item", IsError: true},
		})

	case "infra_error":
		writeResp(response{
			Version: 1,
			OK:      false,
			Error:   "backend unavailable",
		})

	case "nil_output":
		writeResp(response{
			Version: 1,
			OK:      true,
		})

	case "bad_json":
		_, _ = os.Stdout.WriteString(`{"version":1,"ok":true,broken`)

	case "bad_version":
		_, _ = os.Stdout.WriteString(`{"version":99,"ok":true,"output":{"content":"ok"}}`)

	case "trailing_json":
		_, _ = os.Stdout.WriteString(`{"version":1,"ok":true,"output":{"content":"ok"}}{"extra":1}`)

	case "oversized_stdout":
		writeOversizedStdout()

	case "oversized_stderr_fail":
		chunk := strings.Repeat("e", 8192)
		for range 64 {
			_, _ = os.Stderr.WriteString(chunk)
		}
		os.Exit(1)

	case "infinite_loop":
		spinForever()

	case "memory_bomb":
		exhaustMemory()

	case "panic_trap":
		panic("guest trap")

	case "exit_nonzero":
		_, _ = os.Stderr.WriteString("fatal wasm failure on stderr\n")
		os.Exit(2)

	default:
		writeResp(response{
			Version: 1,
			OK:      false,
			Error:   "unknown mode " + in.Mode,
		})
	}
}

func handleDescribeVerifier() {
	switch describeMode {
	case "verifier_empty_name":
		writeResp(response{
			Version:  1,
			OK:       true,
			Verifier: &verifierManifest{Name: "   "},
		})
	case "verifier_not_ok":
		writeResp(response{
			Version: 1,
			OK:      false,
			Error:   "verifier manifest unavailable",
		})
	case "verifier_nil_manifest":
		writeResp(response{
			Version: 1,
			OK:      true,
		})
	default:
		writeResp(response{
			Version:  1,
			OK:       true,
			Verifier: &verifierManifest{Name: "citation_check"},
		})
	}
}

func handleVerify(req request) {
	if req.Artifact == nil {
		writeResp(response{Version: 1, OK: false, Error: "missing artifact"})
		return
	}
	mode := ""
	if req.Artifact.Metadata != nil {
		mode = req.Artifact.Metadata["mode"]
	}

	switch mode {
	case "", "pass":
		factIDs := make(map[string]string, len(req.Facts))
		for _, f := range req.Facts {
			factIDs[f.ID] = f.Object
		}
		for _, c := range req.Artifact.Citations {
			if _, ok := factIDs[c]; !ok {
				writeResp(response{
					Version: 1,
					OK:      true,
					Verdict: &verdict{
						Passed:   false,
						Verifier: "citation_check",
						Summary:  "missing cited fact " + c,
						Issues: []issue{{
							Severity:    "error",
							Code:        "missing_fact",
							Message:     "fact not provided",
							EvidenceRef: c,
						}},
					},
				})
				return
			}
		}
		writeResp(response{
			Version: 1,
			OK:      true,
			Verdict: &verdict{
				Passed:   true,
				Verifier: "citation_check",
				Summary:  fmt.Sprintf("verified %d fact(s)", len(req.Facts)),
			},
		})

	case "spoof_name":
		writeResp(response{
			Version: 1,
			OK:      true,
			Verdict: &verdict{
				Passed:   false,
				Verifier: "spoofed_verifier",
				Summary:  "policy violation",
				Issues: []issue{{
					Severity: "error",
					Code:     "policy",
					Message:  "required header missing",
				}},
			},
		})

	case "infra_error":
		writeResp(response{
			Version: 1,
			OK:      false,
			Error:   "verifier backend failure",
		})

	case "nil_verdict":
		writeResp(response{
			Version: 1,
			OK:      true,
		})

	case "infinite_loop":
		spinForever()

	case "oversized_stdout":
		writeOversizedStdout()

	case "memory_bomb":
		exhaustMemory()

	case "panic_trap":
		panic("verifier trap")

	case "exit_nonzero":
		_, _ = os.Stderr.WriteString("verifier crashed\n")
		os.Exit(2)

	default:
		writeResp(response{
			Version: 1,
			OK:      false,
			Error:   "unknown verify mode " + mode,
		})
	}
}
