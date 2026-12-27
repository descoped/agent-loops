package agentloops

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	llmclient "github.com/descoped/llm-client/go"
)

const (
	DefaultMaxToolOutputBytes    = 32 * 1024
	DefaultMaxToolMediaBytes     = 4 * 1024 * 1024
	DefaultMaxTotalMediaBytes    = 16 * 1024 * 1024
	DefaultMaxMediaBlocksPerTurn = 8
	DefaultKillSwitchPoll        = 10 * time.Second
)

var (
	ErrNotFound        = errors.New("not found")
	ErrVersionConflict = errors.New("version conflict")
	ErrInterrupted     = errors.New("run interrupted")
	ErrWallClock       = errors.New("wall-clock budget exceeded")
	ErrKilled          = errors.New("halted by kill switch")
)

// StopReason classifies why a loop or verified run terminated.
type StopReason string

const (
	StopCompleted          StopReason = "completed"
	StopShortCircuited     StopReason = "short_circuited"
	StopNeedsApproval      StopReason = "needs_approval"
	StopKillSwitched       StopReason = "kill_switched"
	StopMaxTurns           StopReason = "max_turns"
	StopMaxTokens          StopReason = "max_tokens"
	StopTimeout            StopReason = "timeout"
	StopVerificationFailed StopReason = "verification_failed"
	StopInterrupted        StopReason = "interrupted"
	StopError              StopReason = "error"
)

func (r StopReason) ExitCode() int {
	switch r {
	case StopCompleted, StopShortCircuited:
		return 0
	case StopNeedsApproval:
		return 2
	case StopKillSwitched:
		return 3
	case StopMaxTurns, StopMaxTokens, StopTimeout:
		return 4
	case StopVerificationFailed:
		return 5
	case StopInterrupted:
		return 6
	case StopError:
		return 1
	default:
		return 1
	}
}

// Access is a bitmask of tool side-effect and trust flags. Read-only is zero.
type Access uint8

const (
	AccessWrite Access = 1 << iota
	AccessExec
	AccessEgress
	AccessUntrustedInput
)

func (a Access) IsReadOnly() bool { return a&(AccessWrite|AccessExec|AccessEgress) == 0 }

// ProviderToolAccess returns the conservative Access bitmask for a provider-executed tool.
// Unknown or nil provider tools fail closed with all access flags set.
func ProviderToolAccess(pt llmclient.ProviderTool) Access {
	switch pt.(type) {
	case llmclient.ToolSearchTool:
		return 0
	case llmclient.FileSearchTool:
		return AccessUntrustedInput
	case llmclient.WebSearchTool, llmclient.WebFetchTool:
		return AccessEgress | AccessUntrustedInput
	case llmclient.CodeExecutionTool:
		return AccessExec
	case llmclient.MCPTool:
		return AccessWrite | AccessExec | AccessEgress | AccessUntrustedInput
	default: // nil or any future unknown ProviderTool fails closed
		return AccessWrite | AccessExec | AccessEgress | AccessUntrustedInput
	}
}

// Duration wraps time.Duration for human-readable non-negative JSON strings ("30s", "2m").
type Duration time.Duration

func (d Duration) Std() time.Duration           { return time.Duration(d) }
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }
func (d *Duration) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*d = 0
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string: %w", err)
	}
	if s == "" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil || parsed < 0 {
		return fmt.Errorf("invalid non-negative duration %q", s)
	}
	*d = Duration(parsed)
	return nil
}

// Reserve holds back tokens and turns from Maker so Checker always has room.
type Reserve struct {
	Tokens uint64 `json:"tokens,omitempty"`
	Turns  int    `json:"turns,omitempty"`
}

// Budget defines hard mechanical limits for a run.
type Budget struct {
	MaxTurns int `json:"max_turns"`
	// MaxTotalTokens caps cumulative input + output tokens across the run (0 = unlimited).
	MaxTotalTokens uint64 `json:"max_total_tokens"`
	// MaxOutputTokens caps cumulative output tokens across the run (0 = unlimited).
	MaxOutputTokens uint64 `json:"max_output_tokens,omitempty"`
	// MaxWebSearchRequests caps cumulative server-side web search requests across authoring turns
	// (0 = unlimited). Checked between turns; reaching the cap stops authoring with StopMaxTokens
	// while keeping the checker reserve intact in RunVerified.
	MaxWebSearchRequests uint64   `json:"max_web_search_requests,omitempty"`
	MaxWallClock         Duration `json:"max_wall_clock"`
	MaxToolCalls         int      `json:"max_tool_calls,omitempty"`
	MaxToolOutputBytes   int      `json:"max_tool_output_bytes,omitempty"`
	// MaxToolMediaBytes caps encoded media bytes per tool result (base64 text length or URL length; 0 uses DefaultMaxToolMediaBytes).
	MaxToolMediaBytes int `json:"max_tool_media_bytes,omitempty"`
	// MaxTotalMediaBytes caps cumulative encoded media bytes across the run (0 uses DefaultMaxTotalMediaBytes).
	MaxTotalMediaBytes    int      `json:"max_total_media_bytes,omitempty"`
	MaxMediaBlocksPerTurn int      `json:"max_media_blocks_per_turn,omitempty"`
	ToolTimeout           Duration `json:"tool_timeout,omitempty"`
	MaxRevisions          int      `json:"max_revisions,omitempty"`
	CheckerReserve        Reserve  `json:"checker_reserve,omitzero"`
	KillSwitchPoll        Duration `json:"kill_switch_poll,omitempty"`
}

func (b Budget) EffectiveMaxToolOutputBytes() int {
	return cmp.Or(max(b.MaxToolOutputBytes, 0), DefaultMaxToolOutputBytes)
}
func (b Budget) EffectiveMaxToolMediaBytes() int {
	return cmp.Or(max(b.MaxToolMediaBytes, 0), DefaultMaxToolMediaBytes)
}
func (b Budget) EffectiveMaxTotalMediaBytes() int {
	return cmp.Or(max(b.MaxTotalMediaBytes, 0), DefaultMaxTotalMediaBytes)
}
func (b Budget) EffectiveMaxMediaBlocksPerTurn() int {
	return cmp.Or(max(b.MaxMediaBlocksPerTurn, 0), DefaultMaxMediaBlocksPerTurn)
}
func (b Budget) EffectiveKillSwitchPoll() time.Duration {
	return cmp.Or(max(b.KillSwitchPoll.Std(), 0), DefaultKillSwitchPoll)
}

type Usage struct {
	InputTokens       uint64        `json:"input_tokens"`
	CachedInputTokens uint64        `json:"cached_input_tokens"`
	OutputTokens      uint64        `json:"output_tokens"`
	WebSearchRequests uint64        `json:"web_search_requests,omitempty"`
	MediaBytes        int           `json:"media_bytes,omitempty"`
	Turns             int           `json:"turns"`
	ToolCalls         int           `json:"tool_calls"`
	Revisions         int           `json:"revisions"`
	Duration          time.Duration `json:"duration"`
}

func (u Usage) TotalTokens() uint64 { return u.InputTokens + u.OutputTokens }

type ToolOutput struct {
	Content string
	IsError bool
	// Media holds images/documents returned by the tool; bounded by Budget media byte/block limits and rejected when IsError is true.
	Media []llmclient.MediaBlock
	Data  map[string]any
	// Final ends the loop: the other tool calls of the turn still run, then RunLoop returns StopCompleted with Content
	// as the artifact and makes no further model call. Content must be JSON when LoopConfig.ArtifactSchema is set.
	// Media and Data stay in the conversation only. Ignored when IsError is true and in checker runs.
	Final bool
}

type KillStatus struct {
	Halted bool
	Reason string
}

type Document struct {
	Key     string
	Content []byte
	Version string
}

type Fact struct {
	ID         string            `json:"id"`
	Subject    string            `json:"subject"`
	Predicate  string            `json:"predicate"`
	Object     string            `json:"object"`
	Source     string            `json:"source"`
	ObservedAt time.Time         `json:"observed_at"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

type FactQuery struct {
	IDs       []string
	Subject   string
	Predicate string
	Source    string
	Limit     int
}

type Artifact struct {
	Format    string            `json:"format"`
	Content   string            `json:"content"`
	Citations []string          `json:"citations,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	// Media carries optional host-attached visual/PDF evidence for Visual Maker != Checker
	// verification (attached by hosts calling verify.Checker.Verify directly or via a wrapping
	// Verifier; excluded from JSON serialization so base64 blobs are never dumped into text).
	Media []llmclient.MediaBlock `json:"-"`
}

type ArtifactSchema struct {
	Name        string
	Description string
	Format      string
	Schema      map[string]any
}

type Issue struct {
	Severity    string `json:"severity"`
	Code        string `json:"code"`
	Message     string `json:"message"`
	EvidenceRef string `json:"evidence_ref,omitempty"`
}

type Verdict struct {
	Passed   bool    `json:"passed"`
	Verifier string  `json:"verifier"`
	Summary  string  `json:"summary"`
	Issues   []Issue `json:"issues,omitempty"`
}

type TraceEventKind string

const (
	TraceRunStart      TraceEventKind = "run_start"
	TraceRunEnd        TraceEventKind = "run_end"
	TraceTurnStart     TraceEventKind = "turn_start"
	TraceTurnEnd       TraceEventKind = "turn_end"
	TraceToolStart     TraceEventKind = "tool_start"
	TraceToolEnd       TraceEventKind = "tool_end"
	TraceVerifyStart   TraceEventKind = "verify_start"
	TraceVerifyEnd     TraceEventKind = "verify_end"
	TraceRouteFallback TraceEventKind = "route_fallback"
	TraceLlmAttempt    TraceEventKind = "llm_attempt"
	TraceLlmCall       TraceEventKind = "llm_call"
	TraceCompaction    TraceEventKind = "compaction"
	TraceKillSwitch    TraceEventKind = "kill_switch"
	TraceStateSaved    TraceEventKind = "state_saved"
)

type TraceEvent struct {
	RunID          string                 `json:"run_id"`
	ThreadID       string                 `json:"thread_id,omitempty"`
	TurnIndex      int                    `json:"turn_index,omitempty"`
	Kind           TraceEventKind         `json:"kind"`
	Timestamp      time.Time              `json:"timestamp"`
	Model          string                 `json:"model,omitempty"`
	ProviderKind   llmclient.ProviderKind `json:"provider_kind,omitempty"`
	ToolName       string                 `json:"tool_name,omitempty"`
	Usage          *Usage                 `json:"usage,omitempty"`
	SettledCostUSD string                 `json:"settled_cost_usd,omitempty"`
	StopReason     StopReason             `json:"stop_reason,omitempty"`
	Message        string                 `json:"message,omitempty"`
	Details        map[string]any         `json:"details,omitempty"`
}

type TurnPhase string

const (
	TurnPhaseInitial      TurnPhase = "initial"
	TurnPhaseToolFollowup TurnPhase = "tool_followup"
	TurnPhaseFinalize     TurnPhase = "finalize"
	TurnPhaseRevision     TurnPhase = "revision"
	TurnPhaseChecker      TurnPhase = "checker"
)

type TurnContext struct {
	TurnIndex             int
	Revision              int
	Phase                 TurnPhase
	ProviderKind          llmclient.ProviderKind
	ContextWindow         uint64
	Usage                 Usage
	LastFinishReason      llmclient.FinishReason
	ConsecutiveToolErrors int
	LastModel             string
}

// TurnTarget specifies model alias and per-turn options (no tools; system/tools are fixed per conversation).
type TurnTarget struct {
	ModelOrAlias    string
	MaxTokens       uint32
	ReasoningEffort llmclient.ReasoningEffort
	Sampling        llmclient.Sampling
	ToolChoice      llmclient.ToolChoice
	ResponseFormat  llmclient.ResponseFormat
	// ProviderOptions forwards vendor-specific top-level fields (trusted host config outside Access/AcceptUntrustedExec; refused on checker turns and cleared on cross-kind turn-0 failover).
	ProviderOptions map[string]any
	PromptCaching   bool
	// Stream enables streaming for this turn; setting either RoleConfig.Stream or TurnTarget.Stream enables streaming.
	Stream bool
}

type RunRequest struct {
	RunID                string
	IdempotencyKey       string
	ThreadID             string
	Prompt               Prompt
	Messages             []llmclient.Message
	MessagesProviderKind llmclient.ProviderKind
	MessagesProfileID    string
}

type RunResult struct {
	RunID      string
	StopReason StopReason
	// Artifact is valid only when StopReason is StopCompleted or StopNeedsApproval.
	Artifact     Artifact
	Verdicts     []Verdict
	Messages     []llmclient.Message
	ProviderKind llmclient.ProviderKind
	ProfileID    string
	ContainerID  string
	Usage        Usage
	TraceDropped uint64
	Unverified   bool
	Err          error
}
