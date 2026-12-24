// Living figures of the landing page: server-rendered SVG moved by CSS alone (globals.css, "Figures").
// Each figure cycles through four stops (s0 to s3); under prefers-reduced-motion, s3 stays visible as one still frame.

/**
 * 1. Loop execution.
 * Prompt & Request -> RunLoop (Router via llm-client, Tool execution, Finalize & verify) -> RunResult.
 */
export function LoopFlowFigure(): React.ReactElement {
  const stages = [
    { y: 48, title: 'Router via llm-client', sub: 'resolves role and clamps max_tokens', at: [0, 1] },
    { y: 114, title: 'Tool execution', sub: 'access flags, timeout, output cap', at: [1, 2] },
    { y: 180, title: 'Finalize & verify', sub: 'JSON schema or verifier chain', at: [2, 3] },
  ]
  const caption = [
    '1. Trusted prompt and request enter RunLoop while guards start.',
    '2. Router dispatches a turn through llm-client within remaining budget.',
    '3. Tool calls run sequentially under timeouts and output size caps.',
    '4. Finalize turn returns a verified artifact and typed StopReason.',
  ]
  return (
    <svg className="fig fig-loop" viewBox="0 0 680 340" role="img" aria-labelledby="fig-loop-title fig-loop-desc">
      <title id="fig-loop-title">How a bounded loop runs in agent-loops</title>
      <desc id="fig-loop-desc">
        A RunRequest with Trusted instructions and Untrusted context enters RunLoop. Each turn resolves a role through
        Router and llm-client, executes any requested tools under timeouts and output caps, and ends with a finalize
        turn returning a typed StopReason, Artifact, and Usage while TraceSink records every event.
      </desc>

      {/* Left: Prompt & Request */}
      <rect className="fig-card" x={14} y={48} width={144} height={96} rx={8} />
      <rect className="fig-bar-on s0" x={14} y={48} width={144} height={96} rx={8} />
      <rect className="fig-bar-on s3" x={14} y={48} width={144} height={96} rx={8} />
      <text className="fig-title" x={26} y={74}>
        RunRequest
      </text>
      <text className="fig-small" x={26} y={96}>
        Trusted prompt
      </text>
      <text className="fig-small" x={26} y={114}>
        Task + Untrusted
      </text>
      <text className="fig-small" x={26} y={132}>
        RunID &amp; thread
      </text>

      {/* Arrow into RunLoop */}
      <path className="fig-edge" d="M158 76 H198" />
      <path className="fig-edge fig-flow-on s0" d="M158 76 H198" />
      <path className="fig-arrow" d="M192 71 l6 5 -6 5" />

      {/* Center: RunLoop frame */}
      <rect className="fig-frame-accent" x={184} y={14} width={316} height={272} rx={12} />
      <text className="fig-title" x={200} y={36}>
        RunLoop (append-only)
      </text>

      {stages.map((stage) => (
        <g key={stage.title}>
          <rect className="fig-bar" x={200} y={stage.y} width={264} height={50} rx={6} />
          {stage.at.map((stop) => (
            <rect
              key={stop}
              className={`fig-bar-on s${stop}`}
              x={200}
              y={stage.y}
              width={264}
              height={50}
              rx={6}
            />
          ))}
          <text className="fig-title" x={214} y={stage.y + 21}>
            {stage.title}
          </text>
          <text className="fig-small" x={214} y={stage.y + 39}>
            {stage.sub}
          </text>
        </g>
      ))}

      {/* Vertical connectors between stages */}
      <line className="fig-edge" x1={296} y1={98} x2={296} y2={114} />
      <line className="fig-edge fig-flow-on s1" x1={296} y1={98} x2={296} y2={114} />
      <line className="fig-edge" x1={296} y1={164} x2={296} y2={180} />
      <line className="fig-edge fig-flow-on s2" x1={296} y1={164} x2={296} y2={180} />

      {/* Tool-followup loop-back */}
      <path className="fig-link" d="M464 139 H484 V73 H464" />
      <path className="fig-arrow" d="M470 68 l-6 5 6 5" />

      {/* Bottom strip inside RunLoop */}
      <rect className="fig-embedded" x={200} y={246} width={284} height={26} rx={5} />
      <text className="fig-small" x={212} y={263}>
        TraceSink records turns, tools, and stop reason
      </text>

      {/* Arrow out to RunResult */}
      <path className="fig-edge" d="M464 205 H528" />
      <path className="fig-edge fig-flow-on s3" d="M464 205 H528" />
      <path className="fig-arrow" d="M522 200 l6 5 -6 5" />

      {/* Right: RunResult */}
      <rect className="fig-card" x={530} y={96} width={136} height={148} rx={8} />
      <rect className="fig-bar-on s3" x={530} y={96} width={136} height={148} rx={8} />
      <text className="fig-title" x={544} y={122}>
        RunResult
      </text>
      <text className="fig-answer" x={544} y={148}>
        completed
      </text>
      <text className="fig-small" x={544} y={172}>
        Artifact JSON/text
      </text>
      <text className="fig-small" x={544} y={192}>
        Tokens &amp; turns
      </text>
      <text className="fig-small" x={544} y={212}>
        ExitCode() == 0
      </text>
      <text className="fig-small" x={544} y={232}>
        Verdicts &amp; trace
      </text>

      {caption.map((line, i) => (
        <text key={line} className={`fig-told s${i}`} x={14} y={320}>
          {line}
        </text>
      ))}
    </svg>
  )
}

/**
 * 2. Verification.
 * Maker (Model A) -> Verifiers (FactVerifier + Checker on Model B) -> Revision loop or ApprovalCheckpoint.
 */
export function MakerCheckerFigure(): React.ReactElement {
  const caption = [
    '1. Maker drafts an artifact using its share of the shared budget.',
    '2. FactVerifier and read-only Checker on a distinct model report issues.',
    '3. A revision starts a new conversation with the issues as Untrusted data.',
    '4. All verifiers pass. The program can wait for approval at a checkpoint.',
  ]
  return (
    <svg className="fig fig-mc" viewBox="0 0 680 340" role="img" aria-labelledby="fig-mc-title fig-mc-desc">
      <title id="fig-mc-title">Maker-checker verification with revisions and approval checkpoint</title>
      <desc id="fig-mc-desc">
        Maker runs on Model A within its unreserved budget to draft an artifact. Zero-token FactVerifier and an
        independent read-only Checker on Model B inspect the draft. Failed verdicts trigger a fresh Maker revision
        with issues framed as Untrusted context. Passing verdicts pause at an approval checkpoint.
      </desc>

      {/* Maker box */}
      <rect className="fig-frame-accent" x={14} y={26} width={186} height={118} rx={10} />
      <rect className="fig-bar-on s0" x={14} y={26} width={186} height={118} rx={10} />
      <rect className="fig-bar-on s2" x={14} y={26} width={186} height={118} rx={10} />
      <text className="fig-title" x={28} y={52}>
        Maker (Model A)
      </text>
      <text className="fig-small" x={28} y={76}>
        drafts structured artifact
      </text>
      <text className="fig-small" x={28} y={96}>
        uses budget minus reserve
      </text>
      <text className="fig-small" x={28} y={116}>
        isolated per revision
      </text>

      {/* Maker -> Verifiers arrow */}
      <path className="fig-edge" d="M200 85 H232" />
      <path className="fig-edge fig-flow-on s0" d="M200 85 H232" />
      <path className="fig-edge fig-flow-on s2" d="M200 85 H232" />
      <path className="fig-arrow" d="M226 80 l6 5 -6 5" />

      {/* Verifiers box */}
      <rect className="fig-card" x={234} y={26} width={196} height={118} rx={10} />
      <rect className="fig-bar-warn s1" x={234} y={26} width={196} height={118} rx={10} />
      <rect className="fig-bar-on s3" x={234} y={26} width={196} height={118} rx={10} />
      <text className="fig-title" x={248} y={52}>
        Verifiers (Model B)
      </text>
      <text className="fig-small" x={248} y={76}>
        1. FactVerifier (0 tokens)
      </text>
      <text className="fig-small" x={248} y={96}>
        2. Checker (distinct model)
      </text>
      <text className="fig-small" x={248} y={116}>
        read-only tools enforced
      </text>

      {/* Verifiers -> Approval Checkpoint arrow */}
      <path className="fig-edge" d="M430 85 H464" />
      <path className="fig-edge fig-flow-on s3" d="M430 85 H464" />
      <path className="fig-arrow" d="M458 80 l6 5 -6 5" />
      <text className="fig-small" x={447} y={75} textAnchor="middle">
        pass
      </text>

      {/* Approval Checkpoint box */}
      <rect className="fig-card" x={466} y={26} width={200} height={118} rx={10} />
      <rect className="fig-bar-on s3" x={466} y={26} width={200} height={118} rx={10} />
      <text className="fig-title" x={480} y={52}>
        Approval checkpoint
      </text>
      <text className="fig-answer" x={480} y={78}>
        needs_approval
      </text>
      <text className="fig-small" x={480} y={100}>
        SHA-256 artifact hash
      </text>
      <text className="fig-small" x={480} y={118}>
        state version + expiry
      </text>

      {/* Verifiers -> Revision box (failed) */}
      <path className="fig-edge" d="M332 144 V196" />
      <path className="fig-edge fig-flow-on s1" d="M332 144 V196" />
      <text className="fig-small" x={342} y={175}>
        failed verdict
      </text>

      {/* Revision box */}
      <rect className="fig-bar" x={156} y={196} width={310} height={68} rx={8} />
      <rect className="fig-bar-warn s1" x={156} y={196} width={310} height={68} rx={8} />
      <rect className="fig-bar-on s2" x={156} y={196} width={310} height={68} rx={8} />
      <text className="fig-title" x={172} y={221}>
        Fresh revision (up to MaxRevisions)
      </text>
      <text className="fig-small" x={172} y={241}>
        clears prior history; wraps issues in &lt;untrusted&gt;
      </text>
      <text className="fig-small" x={172} y={256}>
        optional Revision TurnSelector
      </text>

      {/* Revision -> Maker return path */}
      <path className="fig-link" d="M156 230 H102 V146" />
      <path className="fig-arrow" d="M97 152 l5 -6 5 6" />
      <text className="fig-small" x={66} y={196}>
        rev + 1
      </text>

      {caption.map((line, i) => (
        <text key={line} className={`fig-told s${i}`} x={14} y={316}>
          {line}
        </text>
      ))}
    </svg>
  )
}

/**
 * 3. Budgets and kill switch.
 * Four host-owned mechanical checks gating every dispatch and tool call.
 */
export function GuardrailsFigure(): React.ReactElement {
  const checks = [
    { y: 48, title: 'Turn & tool caps', sub: 'MaxTurns, MaxToolCalls, and CheckerReserve', stop: 0, warn: false },
    { y: 102, title: 'Token budget clamp', sub: 'MaxTotalTokens & MaxOutputTokens clamp max_tokens', stop: 1, warn: false },
    { y: 156, title: 'Wall clock & kill switch', sub: 'MaxWallClock deadline + polled external KillSwitch', stop: 2, warn: true },
    { y: 210, title: 'Tool access check', sub: 'refuses untrusted + write/exec + egress at startup', stop: 3, warn: false },
  ]
  const caption = [
    '1. Turn and tool limits exclude the reserve of the checker.',
    '2. max_tokens of each request is limited to the remaining tokens.',
    '3. MaxWallClock or a halted kill switch cancels calls in progress.',
    '4. A run with untrusted input, write or exec, and egress is refused at startup.',
  ]
  return (
    <svg className="fig fig-guard" viewBox="0 0 680 340" role="img" aria-labelledby="fig-guard-title fig-guard-desc">
      <title id="fig-guard-title">Limits checked before every turn and tool call</title>
      <desc id="fig-guard-desc">
        The program sets the limits. They check turn and tool caps with checker reserve, clamp max_tokens against remaining token
        budget, enforce wall-clock deadlines and an external polled kill switch, and refuse unsafe tool combinations at
        startup. Passing checks allow dispatch; tripped limits stop the run fail-closed with a typed StopReason.
      </desc>

      {/* Left: Guardrails container */}
      <rect className="fig-frame-accent" x={14} y={14} width={422} height={272} rx={12} />
      <text className="fig-title" x={30} y={36}>
        Limits set by the program
      </text>

      {checks.map((c) => (
        <g key={c.title}>
          <rect className="fig-bar" x={30} y={c.y} width={390} height={44} rx={6} />
          <rect
            className={`${c.warn ? 'fig-bar-warn' : 'fig-bar-on'} s${c.stop}`}
            x={30}
            y={c.y}
            width={390}
            height={44}
            rx={6}
          />
          <text className="fig-title" x={44} y={c.y + 19}>
            {c.title}
          </text>
          <text className="fig-small" x={44} y={c.y + 35}>
            {c.sub}
          </text>
        </g>
      ))}

      <text className="fig-small" x={30} y={274}>
        All limits checked in Go before spending tokens or running tools
      </text>

      {/* Connectors to right outcome cards */}
      <path className="fig-edge" d="M436 96 H472" />
      <path className="fig-edge fig-flow-on s0" d="M436 96 H472" />
      <path className="fig-edge fig-flow-on s1" d="M436 96 H472" />
      <path className="fig-edge fig-flow-on s3" d="M436 96 H472" />
      <path className="fig-arrow" d="M466 91 l6 5 -6 5" />

      <path className="fig-edge" d="M436 206 H472" />
      <path className="fig-edge fig-flow-on s2" d="M436 206 H472" />
      <path className="fig-arrow" d="M466 201 l6 5 -6 5" />

      {/* Right top: Allowed turn */}
      <rect className="fig-card" x={474} y={48} width={192} height={96} rx={8} />
      <rect className="fig-bar-on s0" x={474} y={48} width={192} height={96} rx={8} />
      <rect className="fig-bar-on s1" x={474} y={48} width={192} height={96} rx={8} />
      <rect className="fig-bar-on s3" x={474} y={48} width={192} height={96} rx={8} />
      <text className="fig-title" x={488} y={74}>
        Turn proceeds
      </text>
      <text className="fig-small" x={488} y={96}>
        clamped dispatch via Router
      </text>
      <text className="fig-small" x={488} y={114}>
        per-tool deadline enforced
      </text>
      <text className="fig-small" x={488} y={132}>
        output capped (32 KiB)
      </text>

      {/* Right bottom: Fail-closed stop */}
      <rect className="fig-card" x={474} y={160} width={192} height={106} rx={8} />
      <rect className="fig-bar-warn s2" x={474} y={160} width={192} height={106} rx={8} />
      <text className="fig-title" x={488} y={186}>
        Fail-closed stop
      </text>
      <text className="fig-small" x={488} y={208}>
        max_turns / max_tokens (4)
      </text>
      <text className="fig-small" x={488} y={226}>
        timeout (4) · kill_switched (3)
      </text>
      <text className="fig-small" x={488} y={246}>
        TraceSink flushed on exit
      </text>

      {caption.map((line, i) => (
        <text key={line} className={`fig-told s${i}`} x={14} y={320}>
          {line}
        </text>
      ))}
    </svg>
  )
}

/**
 * 4. Modules.
 * descoped/llm-client -> agent-loops core -> stores, tools, plugins and cassettes.
 */
export function ModularityFigure(): React.ReactElement {
  const ports = [
    { y: 20, title: 'Stores', sub: 'memory, files, SQLite, S3, GCS', at: [2, 3] },
    { y: 84, title: 'Built-in tools', sub: 'workspace, git, HTTP', at: [2, 3] },
    { y: 148, title: 'Plugins', sub: 'stdio, MCP, WebAssembly', at: [2, 3] },
    { y: 212, title: 'Offline tests', sub: 'recorded responses, no API keys', at: [0, 3] },
  ]
  const caption = [
    '1. llm-client implements provider APIs, credentials and cassettes.',
    '2. The root module has one dependency and no cloud SDK.',
    '3. Stores, tools and plugins implement Go interfaces.',
    '4. The same loop runs locally, in tests and in the cloud.',
  ]
  return (
    <svg className="fig fig-mod" viewBox="0 0 680 340" role="img" aria-labelledby="fig-mod-title fig-mod-desc">
      <title id="fig-mod-title">Modules of agent-loops</title>
      <desc id="fig-mod-desc">
        The root agent-loops module depends only on llm-client and the Go standard library. Stores in memory, files,
        SQLite, S3 and Google Cloud Storage, tools for the workspace, git and HTTP, plugins over stdio, MCP and
        WebAssembly, and recorded responses for offline tests connect through Go interfaces.
      </desc>

      {/* Left: llm-client */}
      <rect className="fig-card" x={14} y={88} width={154} height={116} rx={8} />
      <rect className="fig-bar-on s0" x={14} y={88} width={154} height={116} rx={8} />
      <rect className="fig-bar-on s3" x={14} y={88} width={154} height={116} rx={8} />
      <text className="fig-title" x={26} y={114}>
        llm-client
      </text>
      <text className="fig-small" x={26} y={136}>
        provider APIs, SSE
      </text>
      <text className="fig-small" x={26} y={154}>
        credentials
      </text>
      <text className="fig-small" x={26} y={172}>
        timeouts, retries
      </text>
      <text className="fig-small" x={26} y={190}>
        replay cassettes
      </text>

      {/* Connector llm-client -> core */}
      <line className="fig-edge" x1={168} y1={146} x2={200} y2={146} />
      <line className="fig-edge fig-flow-on s0" x1={168} y1={146} x2={200} y2={146} />

      {/* Center: agent-loops core */}
      <rect className="fig-frame-accent" x={200} y={48} width={196} height={196} rx={12} />
      <rect className="fig-bar-on s1" x={200} y={48} width={196} height={196} rx={12} />
      <text className="fig-title" x={216} y={76}>
        agent-loops core
      </text>
      <text className="fig-answer" x={216} y={104}>
        one dependency
      </text>
      <text className="fig-small" x={216} y={132}>
        no cloud SDK
      </text>
      <line className="fig-edge fig-dash" x1={216} y1={158} x2={380} y2={158} />
      <text className="fig-small" x={216} y={178}>
        StateStore · FactStore
      </text>
      <text className="fig-small" x={216} y={198}>
        KillSwitch · TraceSink
      </text>
      <text className="fig-small" x={216} y={218}>
        Tool · Verifier
      </text>

      {/* Branch lines from core to 4 right cards */}
      <line className="fig-edge" x1={396} y1={146} x2={416} y2={146} />
      <line className="fig-edge" x1={416} y1={46} x2={416} y2={238} />

      {ports.map((p) => (
        <g key={p.title}>
          <line className="fig-edge" x1={416} y1={p.y + 26} x2={438} y2={p.y + 26} />
          <rect className="fig-card" x={438} y={p.y} width={228} height={52} rx={8} />
          {p.at.map((stop) => (
            <rect key={stop} className={`fig-bar-on s${stop}`} x={438} y={p.y} width={228} height={52} rx={8} />
          ))}
          <text className="fig-title" x={452} y={p.y + 22}>
            {p.title}
          </text>
          <text className="fig-small" x={452} y={p.y + 40}>
            {p.sub}
          </text>
        </g>
      ))}

      {caption.map((line, i) => (
        <text key={line} className={`fig-told s${i}`} x={14} y={316}>
          {line}
        </text>
      ))}
    </svg>
  )
}
