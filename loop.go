package agentloops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	llmclient "github.com/descoped/llm-client/go"
)

const finalizeUserPrompt = "Return the final artifact."

// LoopConfig configures a bounded append-only agent loop.
type LoopConfig struct {
	Name                string
	Router              *Router
	SingleProvider      llmclient.Provider
	TurnSelector        TurnSelector
	Tools               []Tool
	ProviderTools       []llmclient.ProviderTool
	ArtifactSchema      *ArtifactSchema
	Budget              Budget
	KillSwitch          KillSwitch
	TraceSink           TraceSink
	SpanStarter         SpanStarter
	TraceRequired       bool
	Compactor           ContextCompactor
	AcceptUntrustedExec bool
	OnChunk             func(ctx context.Context, runID string, turnIndex int, chunk llmclient.StreamingChunk)
}

// RunLoop executes a bounded append-only tool/finalize loop and returns a RunResult.
func RunLoop(ctx context.Context, cfg LoopConfig, req RunRequest) (res RunResult) {
	ctx = cmp.Or(ctx, context.Background())
	fail := func(r StopReason, err error) RunResult { res.StopReason, res.Err = r, err; return res }
	res.RunID = req.RunID
	toolMap, sysMsg, convMsgs, err := prepareLoop(cfg, req)
	if err != nil {
		return fail(StopError, err)
	}
	shared, isShared := SharedRunFromContext(ctx)
	tracker := cmp.Or(shared.Tracker, NewBudgetTracker(cfg.Budget))
	runID, threadID, sink, spans, ks, isChecker, gctx := cmp.Or(shared.RunID, req.RunID), cmp.Or(shared.ThreadID, req.ThreadID), cmp.Or(shared.TraceSink, cfg.TraceSink), cmp.Or(shared.SpanStarter, cfg.SpanStarter), cmp.Or(shared.KillSwitch, cfg.KillSwitch), shared.IsChecker, ctx
	var stopGuard func()
	var endRunSpan func(error, map[string]any)
	if !isShared {
		gctx, _, stopGuard = StartGuard(ctx, cfg.Budget, ks)
		gctx, endRunSpan = startSpan(gctx, spans, "agent.run", map[string]any{"loop": cfg.Name, "run_id": runID})
	}
	emit := func(ev TraceEvent) { emitTrace(gctx, sink, runID, threadID, ev) }
	if !isShared {
		emit(TraceEvent{Kind: TraceRunStart, Message: cfg.Name})
	}
	var activeKind llmclient.ProviderKind
	var activeProfile, activeContainer, containerProfile, coerceTool, lastModel string
	var toolDefs []llmclient.ToolDefinition
	var ctxWindow, prevConvTokens uint64
	var lastFinish llmclient.FinishReason
	sysAccounted, accountedMsgs, toolErrs, retriedTrunc, finalizing, finalizeCoerced := false, 0, 0, false, false, false
	allMsgs := func() []llmclient.Message {
		if sysMsg == nil {
			return slices.Clone(convMsgs)
		}
		return append([]llmclient.Message{*sysMsg}, convMsgs...)
	}
	defer func() {
		res.RunID, res.Usage, res.Messages, res.ProviderKind, res.ProfileID, res.ContainerID = runID, tracker.Usage(), allMsgs(), activeKind, activeProfile, activeContainer
		if cfg.Router != nil {
			res.TraceDropped = cfg.Router.TraceDropped()
		}
		if !isShared {
			finishTraceRun(ctx, gctx, sink, runID, threadID, stopGuard, cfg.TraceRequired, &res)
			endRunSpan(res.Err, runSpanAttrs(cfg.Name, res))
		}
	}()
	if a := toolAccess(cfg.Tools, cfg.ProviderTools); isChecker && !a.IsReadOnly() {
		return fail(StopError, fmt.Errorf("checker refuses non-read-only tools and provider tools (access=%d)", a))
	}
	if err := checkPromptMedia(req.Prompt, tracker); err != nil {
		return fail(StopError, err)
	}

	stopOrErr := func() StopReason { r, _ := StopReasonFromContext(gctx); return cmp.Or(r, StopError) }
	phase := TurnPhaseInitial
	if isChecker {
		phase = TurnPhaseChecker
	} else if shared.Revision > 0 {
		phase = TurnPhaseRevision
	}
	opaqueEntry := hasOpaqueBlocks(req.Messages)

	for turn := 0; ; turn++ {
		if r, err, stopped := checkRunLive(gctx, ks, sink, runID, threadID, turn); stopped {
			return fail(r, err)
		}
		if r, ok := tracker.CheckTurn(isChecker); !ok {
			return fail(r, nil)
		}
		tc := TurnContext{TurnIndex: turn, Revision: shared.Revision, Phase: phase, ProviderKind: activeKind, ContextWindow: ctxWindow, Usage: tracker.Usage(), LastFinishReason: lastFinish, ConsecutiveToolErrors: toolErrs, LastModel: lastModel}
		_, wasPaused := lastFinish.(llmclient.FinishReasonPaused)
		if cfg.Compactor != nil && turn > 0 && !finalizing && !wasPaused {
			compacted, err := cfg.Compactor.Compact(gctx, slices.Clone(convMsgs), tc)
			if err != nil {
				return fail(stopOrErr(), err)
			}
			if compacted != nil {
				convMsgs, prevConvTokens, sysAccounted, accountedMsgs = stripThinking(compacted), 0, false, 0
				emit(TraceEvent{TurnIndex: turn, Kind: TraceCompaction, ProviderKind: activeKind})
			}
		}
		target, err := cfg.TurnSelector.SelectTurn(gctx, tc)
		if err != nil {
			return fail(stopOrErr(), err)
		}
		if isChecker && len(target.ProviderOptions) > 0 {
			return fail(StopError, errors.New("checker turns cannot set provider_options"))
		}
		if isChecker && cfg.Router != nil && cfg.Router.DistinctCheckerEnabled() && target.ModelOrAlias != cfg.Router.CheckerRole() {
			return fail(StopError, fmt.Errorf("checker must use router checker role %q, got %q", cfg.Router.CheckerRole(), target.ModelOrAlias))
		}
		candidates, err := resolveLoopCandidates(cfg, target.ModelOrAlias, activeKind, activeProfile)
		if err != nil {
			return fail(StopError, err)
		}
		route := candidates[0]
		if turn == 0 {
			if opaqueEntry || req.MessagesProviderKind != "" {
				if req.MessagesProviderKind == "" || !sameFamily(route, req.MessagesProviderKind, req.MessagesProfileID) {
					return fail(StopError, fmt.Errorf("messages provider (%q/%q) does not match turn-0 route (%q/%q)", req.MessagesProviderKind, req.MessagesProfileID, route.ProviderKind, route.ProfileID))
				}
				activeKind, activeProfile = route.ProviderKind, route.ProfileID
				if cfg.Router != nil {
					candidates, err = cfg.Router.resolveCandidates(target.ModelOrAlias, activeKind, activeProfile)
					if err != nil {
						return fail(StopError, err)
					}
					route = candidates[0]
				}
			}
			for _, t := range cfg.Tools {
				toolDefs = append(toolDefs, t.Definition())
			}
			if cfg.ArtifactSchema != nil && slices.ContainsFunc(candidates, func(c ResolvedRoute) bool {
				return !c.Chat.Capabilities().Has(llmclient.CapabilityStructuredOutputs)
			}) {
				name := strings.TrimSpace(cfg.ArtifactSchema.Name)
				if _, dup := toolMap[name]; dup {
					return fail(StopError, fmt.Errorf("artifact finalize tool %q collides with registered tool", name))
				}
				def, _ := llmclient.CoerceViaToolUse(name, cmp.Or(strings.TrimSpace(cfg.ArtifactSchema.Description), "Return the final structured artifact."), cfg.ArtifactSchema.Schema)
				toolDefs, coerceTool = append(toolDefs, def), name
			}
		}
		if finalizing {
			if route.Chat.Capabilities().Has(llmclient.CapabilityStructuredOutputs) {
				finalizeCoerced = false
				target.ResponseFormat, target.ToolChoice = llmclient.ResponseFormatJSONSchema{Name: cfg.ArtifactSchema.Name, Schema: cfg.ArtifactSchema.Schema}, llmclient.ToolChoiceNone{}
			} else if coerceTool != "" {
				finalizeCoerced = true
				target.ResponseFormat, target.ToolChoice = nil, llmclient.ToolChoiceTool{Name: coerceTool}
			} else {
				return fail(StopError, fmt.Errorf("finalize model %q lacks structured_outputs capability", route.CanonicalModel))
			}
		}
		if cfg.Router != nil {
			if rc, ok := cfg.Router.RoleConfig(target.ModelOrAlias); ok {
				target.MaxTokens = cmp.Or(target.MaxTokens, rc.MaxTokens)
				target.ReasoningEffort = cmp.Or(target.ReasoningEffort, rc.ReasoningEffort)
				target.Stream = target.Stream || rc.Stream
			}
		}
		if target.Stream {
			for _, c := range candidates {
				if !c.Chat.Capabilities().Has(llmclient.CapabilityStreaming) {
					return fail(StopError, fmt.Errorf("stream target %q lacks streaming capability", c.CanonicalModel))
				}
			}
		}
		if target.MaxTokens == 0 {
			return fail(StopError, errors.New("max_tokens must be greater than zero"))
		}
		appended := encodedBytes(convMsgs[accountedMsgs:]...)
		if !sysAccounted && sysMsg != nil {
			appended += encodedBytes(*sysMsg)
		}
		clamped, ok := tracker.ClampMaxTokens(target.MaxTokens, prevConvTokens, appended, route.Chat.MinOutputTokens(), isChecker)
		if !ok {
			return fail(StopMaxTokens, errors.New("token budget insufficient for next turn"))
		}
		var reasoning *llmclient.ReasoningEffort
		if target.ReasoningEffort != "" {
			re := target.ReasoningEffort
			reasoning = &re
		}
		llmReq := llmclient.LlmRequest{
			Model: route.CanonicalModel, Messages: allMsgs(), MaxTokens: clamped, Tools: slices.Clone(toolDefs), ProviderTools: providerToolsForTurn(cfg.ProviderTools, activeContainer, containerProfile, route.ProviderKind, route.ProfileID),
			ToolChoice: target.ToolChoice, ResponseFormat: target.ResponseFormat, Sampling: target.Sampling, Reasoning: reasoning, PromptCaching: target.PromptCaching, ProviderOptions: maps.Clone(target.ProviderOptions),
		}
		emit(TraceEvent{TurnIndex: turn, Kind: TraceTurnStart, Model: route.CanonicalModel, ProviderKind: route.ProviderKind})
		var stopLoop bool
		func() {
			turnCtx, endTurnSpan := startSpan(gctx, spans, "agent.turn", map[string]any{
				"loop": cfg.Name, "turn": turn, "phase": string(phase), "target": target.ModelOrAlias, "is_checker": isChecker, "clamped_max_tokens": clamped,
			})
			var turnErr error
			var turnEndAttrs map[string]any
			defer func() { endTurnSpan(turnErr, turnEndAttrs) }()
			setFail := func(r StopReason, err error) { turnErr, stopLoop = err, true; res = fail(r, err) }
			finish := func(r StopReason, a Artifact, err error) { res.Artifact = a; setFail(r, err) }

			var chunkCb func(llmclient.StreamingChunk)
			if target.Stream && cfg.OnChunk != nil {
				chunkCb = func(c llmclient.StreamingChunk) { cfg.OnChunk(turnCtx, runID, turn, c) }
			}
			var resp *llmclient.LlmResponse
			used := route
			if cfg.Router != nil {
				dsr := shared
				dsr.RunID, dsr.ThreadID, dsr.TraceSink, dsr.SpanStarter = runID, threadID, sink, spans
				resp, used, err = cfg.Router.dispatchCandidates(WithSharedRun(turnCtx, dsr), candidates, llmReq, turn, target.Stream, chunkCb)
			} else {
				resp, _, err = dispatchOne(turnCtx, route.Chat, llmReq, target.Stream, chunkCb)
			}
			if err != nil {
				if cause := context.Cause(gctx); cause != nil {
					err = fmt.Errorf("%w: %w", cause, err)
				}
				setFail(stopOrErr(), err)
				return
			}
			if activeKind == "" {
				activeKind, activeProfile = used.ProviderKind, used.ProfileID
			}
			if cid := resp.ContainerID(); cid != nil && *cid != "" {
				activeContainer, containerProfile = *cid, used.ProfileID
			}
			ctxWindow = cmp.Or(used.Spec.ContextWindow, ctxWindow)
			turnTokens := tracker.RecordTurn(resp.Usage)
			convMsgs = append(convMsgs, resp.ToAssistantMessage())
			if resp.Usage != nil && resp.Usage.InputTokens != nil && resp.Usage.OutputTokens != nil {
				prevConvTokens, sysAccounted, accountedMsgs = turnTokens, true, len(convMsgs)
			}
			lastFinish, lastModel = resp.FinishReason, cmp.Or(strings.TrimSpace(resp.ModelID), used.CanonicalModel)
			_, isPaused := resp.FinishReason.(llmclient.FinishReasonPaused)
			turnEndAttrs = map[string]any{"finish_reason": resp.FinishReason.FinishReasonKind(), "paused": isPaused}
			u := tracker.Usage()
			endEv := TraceEvent{TurnIndex: turn, Kind: TraceTurnEnd, Model: lastModel, ProviderKind: used.ProviderKind, Usage: &u}
			if resp.UpstreamRoute != nil && resp.UpstreamRoute.SettledCostUSD != nil {
				endEv.SettledCostUSD = *resp.UpstreamRoute.SettledCostUSD
			}
			if fr, ok := resp.FinishReason.(llmclient.FinishReasonFiltered); ok && fr.Reason != nil {
				endEv.Details = map[string]any{"safety_category": fr.Reason.SafetyCategoryKind()}
			}
			emit(endEv)

			switch fr := resp.FinishReason.(type) {
			case llmclient.FinishReasonFiltered:
				setFail(StopError, fmt.Errorf("response filtered: %v", fr.Reason))
			case llmclient.FinishReasonMalformedOutput:
				setFail(StopError, errors.New("provider reported malformed output"))
			case llmclient.FinishReasonMaxTokens:
				if uses := resp.ToolUses(); !finalizing && len(uses) > 0 && !retriedTrunc {
					retriedTrunc, phase = true, TurnPhaseToolFollowup
					blocks := make([]llmclient.ToolResultBlock, len(uses))
					for i, tu := range uses {
						blocks[i] = llmclient.ToolResultBlock{ToolUseID: tu.ID, Output: "tool call truncated by max_tokens; retry concisely", IsError: true}
					}
					msg, mErr := llmclient.ToolResultsMessage(blocks...)
					if mErr != nil {
						setFail(StopError, mErr)
						return
					}
					convMsgs = append(convMsgs, msg)
					return
				}
				setFail(StopMaxTokens, nil)
			case llmclient.FinishReasonToolUse:
				if finalizing && finalizeCoerced {
					finish(extractArtifact(resp, cfg.ArtifactSchema, coerceTool))
					return
				}
				uses := resp.ToolUses()
				if len(uses) == 0 {
					setFail(StopError, errors.New("tool_use finish reason with no tool_use blocks"))
					return
				}
				var final *ToolOutput
				results, errs, turnMediaBlocks := make([]llmclient.ToolResultBlock, 0, len(uses)), 0, 0
				for _, call := range uses {
					if r, err, stopped := checkRunLive(gctx, ks, sink, runID, threadID, turn); stopped {
						setFail(r, err)
						return
					}
					if coerceTool != "" && call.Name == coerceTool {
						finish(extractArtifact(resp, cfg.ArtifactSchema, coerceTool))
						return
					}
					if !tracker.RecordToolCall() {
						setFail(StopMaxTurns, errors.New("max tool calls reached"))
						return
					}
					tool, ok := toolMap[call.Name]
					if !ok {
						errs, results = errs+1, append(results, llmclient.ToolResultBlock{ToolUseID: call.ID, Output: fmt.Sprintf("unknown tool %q", call.Name), IsError: true})
						continue
					}
					rawIn, mErr := json.RawMessage(`{}`), error(nil)
					if call.Input != nil {
						rawIn, mErr = json.Marshal(call.Input)
					}
					if mErr != nil {
						errs, results = errs+1, append(results, llmclient.ToolResultBlock{ToolUseID: call.ID, Output: fmt.Sprintf("invalid tool input JSON: %v", mErr), IsError: true})
						continue
					}
					emit(TraceEvent{TurnIndex: turn, Kind: TraceToolStart, ToolName: call.Name})
					toolSpanCtx, endToolSpan := startSpan(turnCtx, spans, "agent.tool", map[string]any{"loop": cfg.Name, "tool": call.Name})
					tctx, cancel := toolSpanCtx, context.CancelFunc(func() {})
					if timeout := EffectiveToolTimeout(toolSpanCtx, cfg.Budget); timeout > 0 {
						tctx, cancel = context.WithTimeout(toolSpanCtx, timeout)
					}
					out, tErr := tool.Execute(tctx, rawIn)
					toolTimedOut := tErr != nil && gctx.Err() == nil && errors.Is(tctx.Err(), context.DeadlineExceeded)
					cancel()
					if tErr != nil {
						emit(TraceEvent{TurnIndex: turn, Kind: TraceToolEnd, ToolName: call.Name})
						if toolTimedOut {
							endToolSpan(tErr, map[string]any{"outcome": "timeout"})
							errs, results = errs+1, append(results, llmclient.ToolResultBlock{ToolUseID: call.ID, Output: "tool timed out", IsError: true})
							continue
						}
						endToolSpan(tErr, map[string]any{"outcome": "fatal"})
						setFail(stopOrErr(), fmt.Errorf("tool %q: %w", call.Name, tErr))
						return
					}
					acceptedMedia, toolDetails := enforceToolMedia(&out, tracker, &turnMediaBlocks)
					emit(TraceEvent{TurnIndex: turn, Kind: TraceToolEnd, ToolName: call.Name, Details: toolDetails})
					outcome := "ok"
					if out.IsError {
						errs, outcome = errs+1, "domain_error"
					} else if out.Final && !isChecker { // a verdict comes from the checker model, never from its tools
						final = &out
					}
					outText := truncateToolOutput(out.Content, cfg.Budget.EffectiveMaxToolOutputBytes())
					endToolSpan(nil, map[string]any{"outcome": outcome, "output_bytes": len(outText), "truncated": len(out.Content) > len(outText), "media_bytes": toolDetails["media_bytes"]})
					results = append(results, llmclient.ToolResultBlock{ToolUseID: call.ID, Output: outText, IsError: out.IsError, Media: acceptedMedia, Data: maps.Clone(out.Data)})
				}
				msg, mErr := llmclient.ToolResultsMessage(results...)
				if mErr != nil {
					setFail(StopError, mErr)
					return
				}
				convMsgs, phase = append(convMsgs, msg), TurnPhaseToolFollowup
				if errs == 0 {
					toolErrs = 0
				}
				toolErrs += errs
				if final != nil {
					finish(decodeArtifact([]byte(final.Content), cfg.ArtifactSchema))
				}
			case llmclient.FinishReasonPaused:
			case llmclient.FinishReasonEndTurn, llmclient.FinishReasonStopSequence:
				if cfg.ArtifactSchema != nil && !finalizing {
					finalizing, phase, convMsgs = true, TurnPhaseFinalize, append(convMsgs, llmclient.UserMessage(finalizeUserPrompt))
					return
				}
				finCoerce := ""
				if finalizeCoerced {
					finCoerce = coerceTool
				}
				finish(extractArtifact(resp, cfg.ArtifactSchema, finCoerce))
			default:
				setFail(StopError, fmt.Errorf("unexpected finish reason %T", resp.FinishReason))
			}
		}()
		if stopLoop {
			return res
		}
	}
}

func prepareLoop(cfg LoopConfig, req RunRequest) (map[string]Tool, *llmclient.Message, []llmclient.Message, error) {
	if strings.TrimSpace(req.RunID) == "" || (cfg.Router == nil) == (cfg.SingleProvider == nil) || cfg.TurnSelector == nil {
		return nil, nil, nil, errors.New("RunLoop requires run_id, TurnSelector, and exactly one of Router or SingleProvider")
	}
	if err := cfg.Budget.Validate(); err != nil {
		return nil, nil, nil, err
	}
	if cfg.ArtifactSchema != nil && (strings.TrimSpace(cfg.ArtifactSchema.Name) == "" || cfg.ArtifactSchema.Schema == nil) {
		return nil, nil, nil, errors.New("ArtifactSchema requires non-empty name and schema")
	}
	tools := make(map[string]Tool, len(cfg.Tools))
	for _, t := range cfg.Tools {
		if t == nil || strings.TrimSpace(t.Definition().Name) == "" {
			return nil, nil, nil, errors.New("tools must be non-nil with non-empty names")
		}
		name := strings.TrimSpace(t.Definition().Name)
		if _, dup := tools[name]; dup {
			return nil, nil, nil, fmt.Errorf("duplicate tool name %q", name)
		}
		tools[name] = t
	}
	if err := checkUntrustedExec(cfg.Tools, cfg.ProviderTools, cfg.AcceptUntrustedExec); err != nil {
		return nil, nil, nil, err
	}
	var sys *llmclient.Message
	conv := slices.Clone(req.Messages)
	if len(conv) > 0 && conv[0].Role == llmclient.RoleSystem {
		s := conv[0]
		sys, conv = &s, conv[1:]
	} else if !req.Prompt.Instructions.IsEmpty() {
		s := llmclient.SystemMessage(req.Prompt.Instructions.String())
		sys = &s
	}
	if len(conv) == 0 || strings.TrimSpace(req.Prompt.Task) != "" || len(req.Prompt.Context) > 0 {
		built, err := req.Prompt.BuildMessages()
		if err != nil {
			return nil, nil, nil, err
		}
		for _, m := range built {
			if m.Role != llmclient.RoleSystem {
				conv = append(conv, m)
			}
		}
	}
	if len(conv) == 0 || slices.ContainsFunc(conv, func(m llmclient.Message) bool { return m.Role == llmclient.RoleSystem }) {
		return nil, nil, nil, errors.New("conversation requires non-system messages and allows system message only at index 0")
	}
	return tools, sys, conv, nil
}

func resolveLoopCandidates(cfg LoopConfig, modelOrAlias string, activeKind llmclient.ProviderKind, activeProfile string) ([]ResolvedRoute, error) {
	if cfg.Router != nil {
		return cfg.Router.resolveCandidates(modelOrAlias, activeKind, activeProfile)
	}
	if strings.TrimSpace(modelOrAlias) == "" {
		return nil, errors.New("model_or_alias must not be empty")
	}
	chat, ok := cfg.SingleProvider.Chat()
	if !ok {
		return nil, fmt.Errorf("single provider %q does not support chat", cfg.SingleProvider.Kind())
	}
	r := ResolvedRoute{CanonicalModel: modelOrAlias, ProviderKind: cfg.SingleProvider.Kind(), Provider: cfg.SingleProvider, Chat: chat}
	if activeKind != "" && !sameFamily(r, activeKind, activeProfile) {
		return nil, fmt.Errorf("mid-conversation provider switch (%q -> %q) forbidden", activeKind, r.ProviderKind)
	}
	return []ResolvedRoute{r}, nil
}

func encodedBytes(msgs ...llmclient.Message) int {
	n := 0
	for _, m := range msgs {
		b, _ := json.Marshal(m)
		n += len(b)
	}
	return n
}

func extractArtifact(resp *llmclient.LlmResponse, schema *ArtifactSchema, coerceTool string) (StopReason, Artifact, error) {
	raw := []byte(resp.Text())
	if coerceTool != "" {
		extracted, err := llmclient.ExtractCoercedResponse(resp, coerceTool)
		if err != nil {
			return StopError, Artifact{}, fmt.Errorf("extract coerced artifact: %w", err)
		}
		if raw, err = json.Marshal(extracted); err != nil {
			return StopError, Artifact{}, err
		}
	}
	return decodeArtifact(raw, schema)
}

// decodeArtifact returns raw as plain text without a schema, and requires JSON with one.
func decodeArtifact(raw []byte, schema *ArtifactSchema) (StopReason, Artifact, error) {
	if schema == nil {
		return StopCompleted, Artifact{Format: "text", Content: string(raw)}, nil
	}
	if !json.Valid(raw) {
		return StopError, Artifact{}, errors.New("artifact is not valid JSON")
	}
	format := cmp.Or(strings.TrimSpace(schema.Format), "json")
	var probe map[string]any
	if json.Unmarshal(raw, &probe) == nil {
		if c, ok := probe["content"].(string); ok && onlyArtifactKeys(probe) {
			var art Artifact
			if err := json.Unmarshal(raw, &art); err != nil {
				return StopError, Artifact{}, fmt.Errorf("decode artifact: %w", err)
			}
			art.Content, art.Format = c, format
			return StopCompleted, art, nil
		}
	}
	return StopCompleted, Artifact{Format: format, Content: string(raw)}, nil
}

func onlyArtifactKeys(m map[string]any) bool {
	for k := range m {
		if k != "content" && k != "citations" && k != "metadata" && k != "format" {
			return false
		}
	}
	return true
}

func hasOpaqueBlocks(msgs []llmclient.Message) bool {
	for _, m := range msgs {
		for _, block := range m.Content {
			switch b := block.(type) {
			case llmclient.ThinkingBlock, llmclient.RedactedThinkingBlock, llmclient.ProviderToolBlock:
				return true
			case llmclient.TextBlock:
				if (b.Signature != nil && *b.Signature != "") || (b.Phase != nil && *b.Phase != "") {
					return true
				}
			case llmclient.ToolUseBlock:
				if (b.Signature != nil && *b.Signature != "") || (b.Namespace != nil && *b.Namespace != "") || (b.Toolset != nil && *b.Toolset != "") {
					return true
				}
			case llmclient.ToolResultBlock:
				if b.Data != nil {
					return true
				}
			}
		}
	}
	return false
}

func stripThinking(msgs []llmclient.Message) []llmclient.Message {
	out := make([]llmclient.Message, 0, len(msgs))
	for _, m := range msgs {
		var blocks []llmclient.ContentBlock
		for _, block := range m.Content {
			switch b := block.(type) {
			case llmclient.ThinkingBlock, llmclient.RedactedThinkingBlock, llmclient.ProviderToolBlock:
			case llmclient.TextBlock:
				b.Signature, b.Phase = nil, nil
				blocks = append(blocks, b)
			case llmclient.ToolUseBlock:
				b.Signature, b.Namespace, b.Toolset = nil, nil, nil
				blocks = append(blocks, b)
			case llmclient.ToolResultBlock:
				b.Data = nil
				blocks = append(blocks, b)
			default:
				blocks = append(blocks, block)
			}
		}
		if len(blocks) == 0 {
			continue
		}
		if m.Role == llmclient.RoleUser && len(out) > 0 && out[len(out)-1].Role == llmclient.RoleUser {
			out[len(out)-1].Content = append(out[len(out)-1].Content, blocks...)
			continue
		}
		out = append(out, llmclient.Message{Role: m.Role, Content: blocks})
	}
	return out
}

func mediaBlocksBytes(blocks []llmclient.MediaBlock) (int, bool) {
	total := 0
	for _, b := range blocks {
		_, n, ok := mediaSourceInfo(b)
		if !ok {
			return 0, false
		}
		total += n
	}
	return total, true
}

func enforceToolMedia(out *ToolOutput, tracker *BudgetTracker, turnBlocks *int) ([]llmclient.MediaBlock, map[string]any) {
	if len(out.Media) == 0 {
		return nil, nil
	}
	b := tracker.Budget()
	mb, ok := mediaBlocksBytes(out.Media)
	msg := ""
	switch {
	case out.IsError:
		return nil, map[string]any{"media_blocks": 0, "media_bytes": 0, "media_rejected": true, "attempted_media_bytes": mb}
	case !ok:
		msg = "tool media output contains unsupported media block"
	case *turnBlocks+len(out.Media) > b.EffectiveMaxMediaBlocksPerTurn():
		msg = "tool media output exceeded per-turn block limit"
	case mb > b.EffectiveMaxToolMediaBytes():
		msg = "tool media output exceeded byte limit"
	case !tracker.RecordMedia(mb):
		msg = "tool media output exceeded run byte limit"
	default:
		*turnBlocks += len(out.Media)
		return slices.Clone(out.Media), map[string]any{"media_blocks": len(out.Media), "media_bytes": mb}
	}
	out.IsError, out.Content, out.Data = true, msg, nil
	return nil, map[string]any{"media_blocks": 0, "media_bytes": 0, "media_rejected": true, "attempted_media_bytes": mb}
}

// truncateToolOutput keeps the head and the tail: the error of a long log is at its end.
// ToValidUTF8 removes a rune that is cut in half, and any other invalid bytes.
func truncateToolOutput(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	marker := fmt.Sprintf("\n...[truncated: %d bytes in total]...\n", len(s))
	if maxBytes <= len(marker) {
		return marker[:maxBytes]
	}
	keep := maxBytes - len(marker)
	return strings.ToValidUTF8(s[:keep/2], "") + marker + strings.ToValidUTF8(s[len(s)-(keep-keep/2):], "")
}

func checkPromptMedia(p Prompt, tracker *BudgetTracker) error {
	var all []llmclient.MediaBlock
	for _, u := range p.Context {
		all = append(all, u.Media...)
	}
	b := tracker.Budget()
	if len(all) > b.EffectiveMaxMediaBlocksPerTurn() {
		return fmt.Errorf("prompt media block count %d exceeds limit %d", len(all), b.EffectiveMaxMediaBlocksPerTurn())
	}
	mb, ok := mediaBlocksBytes(all)
	if !ok {
		return errors.New("prompt media contains unsupported or nil block")
	}
	if !tracker.RecordMedia(mb) {
		return fmt.Errorf("prompt media size %d exceeds run media byte limit %d", mb, b.EffectiveMaxTotalMediaBytes())
	}
	return nil
}

func providerToolsForTurn(pts []llmclient.ProviderTool, containerID, containerProfile string, kind llmclient.ProviderKind, profileID string) []llmclient.ProviderTool {
	out := slices.Clone(pts)
	if containerID == "" || profileID != containerProfile || (kind != llmclient.ProviderKindAnthropic && kind != llmclient.ProviderKindOpenAI) {
		return out
	}
	for i, pt := range out {
		if _, ok := pt.(llmclient.CodeExecutionTool); ok {
			cid := containerID
			out[i] = llmclient.CodeExecutionTool{Container: &cid}
		}
	}
	return out
}

func toolAccess(tools []Tool, providerTools []llmclient.ProviderTool) (u Access) {
	for _, pt := range providerTools {
		u |= ProviderToolAccess(pt)
	}
	for _, t := range tools {
		u |= t.Access()
	}
	return u
}

func checkUntrustedExec(tools []Tool, providerTools []llmclient.ProviderTool, accept bool) error {
	if slices.Contains(providerTools, nil) {
		return errors.New("provider tools must not contain nil entries")
	}
	u := toolAccess(tools, providerTools)
	if !accept && u&AccessUntrustedInput != 0 && u&(AccessWrite|AccessExec) != 0 && u&AccessEgress != 0 {
		return errors.New("combining untrusted input, write/exec, and egress tools requires AcceptUntrustedExec inside an isolated runtime boundary")
	}
	return nil
}

func emitTrace(ctx context.Context, sink TraceSink, runID, threadID string, ev TraceEvent) {
	if sink != nil {
		ev.RunID, ev.ThreadID, ev.Timestamp = runID, threadID, time.Now().UTC()
		_ = sink.Emit(ctx, ev)
	}
}

func checkRunLive(ctx context.Context, ks KillSwitch, sink TraceSink, runID, threadID string, turn int) (StopReason, error, bool) {
	st, halted := CheckKillSwitch(ctx, ks)
	if r, ok := StopReasonFromContext(ctx); ok { // before halted: a check on an ended context fails
		return r, context.Cause(ctx), true
	}
	if halted {
		emitTrace(ctx, sink, runID, threadID, TraceEvent{TurnIndex: turn, Kind: TraceKillSwitch, StopReason: StopKillSwitched, Message: st.Reason})
		return StopKillSwitched, fmt.Errorf("%w: %s", ErrKilled, st.Reason), true
	}
	return "", nil, false
}

func runSpanAttrs(loopName string, res RunResult) map[string]any {
	return map[string]any{"loop": loopName, "stop_reason": string(res.StopReason), "exit_code": res.StopReason.ExitCode(), "unverified": res.Unverified, "trace_dropped": res.TraceDropped, "turns": res.Usage.Turns, "tool_calls": res.Usage.ToolCalls, "revisions": res.Usage.Revisions}
}

func finishTraceRun(ctx, gctx context.Context, sink TraceSink, runID, threadID string, stopGuard func(), traceRequired bool, res *RunResult) {
	endCtx, endCancel := context.WithTimeout(context.WithoutCancel(gctx), 5*time.Second)
	u := res.Usage
	emitTrace(endCtx, sink, runID, threadID, TraceEvent{Kind: TraceRunEnd, StopReason: res.StopReason, Usage: &u})
	endCancel()
	stopGuard()
	if ferr := FlushTrace(ctx, sink); ferr != nil && traceRequired && (res.StopReason == StopCompleted || res.StopReason == StopNeedsApproval) {
		res.StopReason, res.Err = StopError, fmt.Errorf("flush trace: %w", ferr)
	}
}
