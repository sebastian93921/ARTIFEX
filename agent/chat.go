package agent

import (
	"context"
	"github.com/sebastianmkk/artifex/locale"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/guard"
	"github.com/sebastianmkk/artifex/intercept"
)

// ChatAgent is the generic, task-independent conversational runner behind the chat
// page. It generalizes MainAgent.Chat: any agent (built-in OR a custom one, by
// key) can be chatted with, multi-turn history resumed from the transcript. It is
// a PURE ASSISTANT — base tools are the SDK DefaultTools (Bash/Read/Write/Edit/
// LS/Glob/Grep) plus whatever skills/MCP the key is made visible; NO pentest
// graph/task context is injected (that stays exclusive to MainAgent).
// maxSteeringContinuations bounds the same-session follow-up turns used to
// deliver steering that arrived after the harness stopped firing Stop hooks.
const maxSteeringContinuations = 2

type chatSteeringDrainsKey struct{}

// WithChatSteeringDrains attaches the batch steering drains for one turn. The
// factory receives the agent key driving the call, so a joint turn keeps one
// live cursor per participant: a participant reads only guidance it has not
// received yet, and later participants still see guidance an earlier one used.
//
// Each drain returns every message currently pending for that participant as one
// batch, or nil when there is none.
func WithChatSteeringDrains(ctx context.Context, drains func(participant string) func() []string) context.Context {
	return context.WithValue(ctx, chatSteeringDrainsKey{}, drains)
}

func chatSteeringDrainsFrom(ctx context.Context) func(string) func() []string {
	drains, _ := ctx.Value(chatSteeringDrainsKey{}).(func(string) func() []string)
	return drains
}

type chatSteeringSealKey struct{}

// WithChatSteeringSeal attaches the turn's final drain. The factory is called once
// a participant has finished its work and asks for the guidance that participant
// never received; it runs INSIDE Chat under the same continuation budget and only
// after a clean terminal reason, so a finalization step can never bypass
// MaxTurns/MaxDuration, settlement or an inner Stop veto.
func WithChatSteeringSeal(ctx context.Context, seal func(participant string) []string) context.Context {
	return context.WithValue(ctx, chatSteeringSealKey{}, seal)
}

func chatSteeringSealFrom(ctx context.Context) func(string) []string {
	seal, _ := ctx.Value(chatSteeringSealKey{}).(func(string) []string)
	return seal
}

type chatSteeringTurnHooksKey struct{}

// chatSteeringTurnHooks are the model-call boundaries a host uses to account for
// guidance: begin when a main-loop model call starts, commit when it completes
// cleanly (no yielded error, no early consumer stop, live context), end after the
// run returns. Any may be nil.
type chatSteeringTurnHooks struct {
	begin  func()
	commit func()
	end    func()
}

func (h chatSteeringTurnHooks) wired() bool { return h.begin != nil && h.commit != nil && h.end != nil }

// WithChatSteeringTurnHooks attaches the model-call boundary callbacks.
func WithChatSteeringTurnHooks(ctx context.Context, begin, commit, end func()) context.Context {
	return context.WithValue(ctx, chatSteeringTurnHooksKey{}, chatSteeringTurnHooks{begin: begin, commit: commit, end: end})
}

func chatSteeringTurnHooksFrom(ctx context.Context) chatSteeringTurnHooks {
	hooks, _ := ctx.Value(chatSteeringTurnHooksKey{}).(chatSteeringTurnHooks)
	return hooks
}

// endChatSteeringTurn closes the turn bookkeeping for hosts that supplied hooks.
func endChatSteeringTurn(ctx context.Context) {
	if hooks := chatSteeringTurnHooksFrom(ctx); hooks.end != nil {
		hooks.end()
	}
}

// wrapSteeringModelCalls wraps ONLY the harness's main-loop model calls, leaving
// opts.Provider untouched so compaction's summarizer and every other auxiliary
// completion can never fire the steering turn hooks.
func wrapSteeringModelCalls(prov llm.Provider, stream func(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error], complete func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error), hooks chatSteeringTurnHooks) (func(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error], func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error)) {
	if stream == nil {
		stream = prov.Stream
	}
	if complete == nil {
		complete = prov.Complete
	}
	wrappedStream := func(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		hooks.begin()
		return func(yield func(llm.StreamEvent, error) bool) {
			for ev, err := range stream(ctx, req) {
				if err != nil {
					// A yielded error is not a clean completion: keep the ids active.
					yield(ev, err)
					return
				}
				if !yield(ev, nil) {
					return // the consumer stopped early: not a clean completion either
				}
			}
			if ctx.Err() == nil {
				hooks.commit()
			}
		}
	}
	wrappedComplete := func(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		hooks.begin()
		msg, stop, usage, err := complete(ctx, req)
		if err == nil && ctx.Err() == nil {
			hooks.commit()
		}
		return msg, stop, usage, err
	}
	return wrappedStream, wrappedComplete
}

// chatSteeringState is the per-run tool-turn state. Once steering is delivered
// inside a model turn, the remaining tool calls of that SAME turn are skipped so
// the model acts on the guidance before touching anything else; the flag clears
// when the next model call starts (see chatSteeringProvider).
type chatSteeringState struct {
	mu      sync.Mutex
	blocked bool
	stopped bool
}

func (st *chatSteeringState) reset() {
	st.mu.Lock()
	st.blocked = false
	st.mu.Unlock()
}

// markStopped records that a Stop-hook delivery started a new model turn, so the
// recorder can separate the pre-steering answer from the continuation answer.
func (st *chatSteeringState) markStopped() {
	st.mu.Lock()
	st.stopped = true
	st.mu.Unlock()
}

func (st *chatSteeringState) takeStopped() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	stopped := st.stopped
	st.stopped = false
	return stopped
}

type chatSteeringStateKey struct{}

func withChatSteeringState(ctx context.Context, st *chatSteeringState) context.Context {
	return context.WithValue(ctx, chatSteeringStateKey{}, st)
}

func chatSteeringStateFrom(ctx context.Context) *chatSteeringState {
	st, _ := ctx.Value(chatSteeringStateKey{}).(*chatSteeringState)
	return st
}

// take atomically decides what a tool call in the current model turn may do:
// skip because a sibling already consumed the steering, deliver a fresh batch,
// or run normally. Holding the state lock across the drain is what makes the
// decision race-free when the harness runs sibling tools concurrently.
func (st *chatSteeringState) take(drain func() []string) (skip bool, batch []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.blocked {
		return true, nil
	}
	batch = drain()
	if len(batch) > 0 {
		st.blocked = true
	}
	return false, batch
}



type chatSteeringHooks struct {
	inner harness.HookRunner
	drain func() []string
	state *chatSteeringState
}

// SteeringContinuationText renders accepted steering as the input of a bounded
// same-session continuation turn.
func SteeringContinuationText(msgs []string) string {
	return chatSteeringText(msgs)
}

func chatSteeringText(msgs []string) string {
	var b strings.Builder
	b.WriteString("[Live user steering]\n")
	for i, msg := range msgs {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(msg)
	}
	b.WriteString("\nAdjust your next action using this new guidance. Do not restart or repeat completed work.")
	return b.String()
}

// chatSteeringSkipText replaces a sibling tool call's result once guidance was
// already delivered in this model turn.
const chatSteeringSkipText = "Skipped: live user steering was already delivered in this turn. Act on that guidance before calling more tools."

func (h chatSteeringHooks) PreToolUse(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	// A cancelled run must not consume guidance it can no longer act on.
	if ctx.Err() != nil || h.drain == nil || h.state == nil {
		return h.delegate(ctx, name, input)
	}
	skip, batch := h.state.take(h.drain)
	if skip {
		return true, chatSteeringSkipText, nil
	}
	if len(batch) > 0 {
		return true, chatSteeringText(batch) + "\nThe interrupted tool call was not executed.", nil
	}
	return h.delegate(ctx, name, input)
}

func (h chatSteeringHooks) delegate(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	if h.inner != nil {
		return h.inner.PreToolUse(ctx, name, input)
	}
	return false, "", nil
}

func (h chatSteeringHooks) PostToolUse(ctx context.Context, name string, input, result []byte, isErr bool) {
	if h.inner != nil {
		h.inner.PostToolUse(ctx, name, input, result, isErr)
	}
}

func (h chatSteeringHooks) Stop(ctx context.Context, messages []llm.Message) (bool, []string, string) {
	// The inner hook runs first and keeps its veto: a prevented continuation must
	// not be overridden by delivering steering.
	var prevent bool
	var blocking []string
	var message string
	if h.inner != nil {
		prevent, blocking, message = h.inner.Stop(ctx, messages)
	}
	if prevent || ctx.Err() != nil || h.drain == nil {
		return prevent, blocking, message
	}
	if batch := h.drain(); len(batch) > 0 {
		if h.state != nil {
			h.state.markStopped()
		}
		blocking = append(blocking, chatSteeringText(batch))
	}
	return false, blocking, message
}

type ChatAgent struct {
	prov           llm.Provider
	model          string
	workDir        string
	tx             *transcript.Store
	window         int
	proxyAddr      string
	proxyCACert    string
	webSearch      WebSearchOpts
	guard          *guard.Guard // optional; nil disables intercept hooks for chat
	nonStreamingFn func() bool  // resolver: use non-streaming (Complete) path? (nil = streaming)
	noaEnabledFn   func() bool  // resolver: use experimental noa compaction? (nil = off)
	maxTokensFn    func() int   // resolver: per-reply output cap (nil/0 = send no cap)

	// artifactPublisher persists files published with publish_artifact; nil = the
	// tool is not offered (task agents have no conversation transcript).
	artifactPublisher ArtifactPublisher

	// extraHooks, when set, replaces the guard as the inner hook runner. Tests use
	// it to install a real Stop veto; production leaves it nil.
	extraHooks harness.HookRunner
}

func NewChatAgent(prov llm.Provider, model, workDir string, tx *transcript.Store, window int) *ChatAgent {
	return &ChatAgent{prov: prov, model: model, workDir: workDir, tx: tx, window: window}
}

// ChatShotDir is the directory receiving one chat session's browser screenshots.
// Conversation deletion removes exactly this directory.
func ChatShotDir(workDir, sessionID string) string {
	return BrowserShotDir(filepath.Join(workDir, "sessions", sessionID))
}

// BrowserShotDir places a run's browser screenshots inside its own working
// directory, so a joint thread's participants capture into the shared conversation
// workspace the UI browses instead of a per-participant directory.
func BrowserShotDir(workDir string) string {
	return filepath.Join(workDir, "browser-shots")
}

// SetNonStreaming wires a resolver deciding whether chat runs use the
// non-streaming model path (true = non-streaming). nil/unset = streaming.
func (c *ChatAgent) SetNonStreaming(fn func() bool) { c.nonStreamingFn = fn }

func (c *ChatAgent) nonStreaming() bool { return c.nonStreamingFn != nil && c.nonStreamingFn() }

// SetNoaEnabled wires a resolver deciding whether chat runs use the experimental
// noa context-compression mechanism. nil/unset = off (built-in compaction). Read
// per run so the settings toggle takes effect without rebuilding the agent.
func (c *ChatAgent) SetNoaEnabled(fn func() bool) { c.noaEnabledFn = fn }

// SetMaxTokens wires a resolver for the per-reply output cap. nil/unset or 0 =
// send no cap and let the endpoint decide. Read per run, like nonStreaming.
func (c *ChatAgent) SetMaxTokens(fn func() int) { c.maxTokensFn = fn }

func (c *ChatAgent) maxTokens() int {
	if c.maxTokensFn == nil {
		return 0
	}
	return c.maxTokensFn()
}

// SetProxy points the chat agent's WebFetch/Bash at the recording proxy plus the
// CA cert it trusts (empty addr = direct). Kept for parity with the other agents.
func (c *ChatAgent) SetProxy(addr, caCert string) { c.proxyAddr, c.proxyCACert = addr, caCert }

// SetWebSearch selects the web_search backend for the chat agent (off by default).
func (c *ChatAgent) SetWebSearch(o WebSearchOpts) { c.webSearch = o }

// SetGuard attaches a guard (with user-configured intercept rules) to this chat
// agent. Must be called before Chat; safe to call multiple times.
func (c *ChatAgent) SetGuard(g *guard.Guard) { c.guard = g }

// SetArtifactPublisher wires the conversation artifact registry used by the
// publish_artifact tool. Nil keeps the tool out of the run.
func (c *ChatAgent) SetArtifactPublisher(fn ArtifactPublisher) { c.artifactPublisher = fn }

// chatWorkDirSpec returns a working-directory notice appended to every chat
// agent's system prompt. Mirrors artifactSpec but without pentest-specific
// wording such as payload or captured response bodies would be odd in a general assistant.
func chatWorkDirSpec(workDir string, langs ...locale.Lang) string {
	lang := locale.First(langs)
	return locale.Text(lang, "\n\n**File output rules**: Write all files to the working directory ") + workDir + locale.Text(lang, " (the default CWD; use relative paths or this absolute path). Do not write to /tmp or other absolute paths.") +
		locale.Text(lang, "\n\n**Deliverables**: after writing a file the user should receive (an HTML report, image, CSV, PDF), call publish_artifact with its relative path so the chat shows a download card; HTML reports also get an inline sandboxed preview. Write HTML as one self-contained document with inline CSS/SVG and no scripts or external resources, since the preview blocks them.")
}

// chatSystem renders the DB-managed prompt body for agentKey. Custom agents have
// no per-key in-code default, so DefaultAssistantPrompt is the render fallback.
func chatSystem(agentKey, dataDir, workDir string, langs ...locale.Lang) string {
	return renderSystem(agentKey, DefaultAssistantPrompt, chatVars{DataDir: dataDir, Now: nowStr()}, langs...) + chatWorkDirSpec(workDir, langs...)
}

// chatVars carries the runtime variables a custom agent's prompt may reference.
// DataDir (server data root) + Now (server wall-clock, refreshed each turn) are the
// universal ones; any other {{.X}} fails to render and falls back to
// DefaultAssistantPrompt.
type chatVars struct{ DataDir, Now string }

// Chat runs ONE turn of a conversation with the agent identified by agentKey,
// resuming prior history keyed by sessionID. maxTurns is the per-turn agent step
// budget (0 = unlimited). maxDuration is the wall-clock run budget per turn
// (0 = unlimited); the timer resets each time Chat is called, so a new user
// message always starts a fresh countdown. webSearch gates network search for
// THIS agent (the global backend/key still come from the chat agent's config,
// but each agent decides on/off). emit receives each execution step (thinking /
// tool_use / tool_result / text / result), tagged with the agent key as the
// worker lane.
func (c *ChatAgent) Chat(ctx context.Context, agentKey, sessionID, message string, maxTurns int, maxDuration time.Duration, webSearch bool, emit func(db.Activity)) (string, error) {
	// gate the global web-search opts by this agent's own flag.
	ws := c.webSearch
	if !webSearch {
		ws.Enabled = false
	}

	// Per-session working directory: <workDir>/sessions/<sessionID>/
	// Isolates file writes across conversations, mirroring how workers use i<intentID>/.
	// A conversation turn overrides it with that conversation's shared workspace so
	// every participant of a joint thread writes into the same directory.
	sessionWorkDir := filepath.Join(c.workDir, "sessions", sessionID)
	if root := WorkspaceRootFrom(ctx); root != "" {
		sessionWorkDir = root
	}
	_ = os.MkdirAll(sessionWorkDir, 0o755)
	ctx = WithWorkspaceRoot(ctx, sessionWorkDir)
	if c.artifactPublisher != nil && intercept.ConvIDFromContext(ctx) > 0 {
		publish := c.artifactPublisher
		ctx = WithArtifactPublisher(ctx, func(ctx context.Context, root, rel, title string) (ArtifactRef, error) {
			return publish(ctx, root, rel, title)
		})
	}
	ctx = WithBrowserShots(ctx, c.workDir, BrowserShotDir(sessionWorkDir))
	ctx = intercept.WithReviewWorkingDirectory(ctx, sessionWorkDir)

	// Pure assistant: DefaultTools as the base; AugmentTools layers in the key's
	// visible skills/MCP and lets the DB tools table filter/override. DefaultTools
	// have no tools-table rows, so they always pass through.
	base := actool.DefaultTools()
	analysisOnly := AnalysisOnlyFrom(ctx)
	if analysisOnly {
		base, _ = analysisOnlyTools(base, DeferredInfo{})
	} else if artifactPublisherFrom(ctx) != nil {
		base = append(base, artifactTool())
	}
	ctx = WithRunInfo(ctx, RunInfo{SessionID: sessionID})
	tools, def, cleanup := AugmentTools(ctx, agentKey, base)
	defer cleanup()
	if analysisOnly {
		tools, def = analysisOnlyTools(tools, def)
	}

	system, boundary := deferredSystem(chatSystem(agentKey, c.workDir, sessionWorkDir, locale.FromContext(ctx)), def)
	opts := agentcore.Options{
		Provider:        c.prov,
		SystemPrompt:    append(system, outputLanguageInstruction(locale.FromContext(ctx))),
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.Deferred,
		UnlockSet:       def.Unlock,
		PermissionMode:  permission.ModeBypass,
		EnableWebFetch:  !analysisOnly, // Route through capture proxy and trust its CA for re-signed HTTPS certificates.
		WebFetchProxy:   c.proxyAddr,
		WebFetchCACert:  c.proxyCACert,
		// Optional web search: ddgs needs no key, brave-free needs BraveKey, tavily needs TavilyKey.
		// WebSearchProxy is an independent egress proxy, unrelated to capture MITM; empty means direct.
		EnableWebSearch:       ws.Enabled,
		WebSearchBackend:      ws.Backend,
		BraveSearchAPIKey:     ws.BraveKey,
		TavilySearchAPIKey:    ws.TavilyKey,
		DeepSeekSearchBaseURL: ws.DeepSeekBaseURL,
		DeepSeekSearchAPIKey:  ws.DeepSeekAPIKey,
		DeepSeekSearchModel:   ws.DeepSeekModel,
		WebSearchProxy:        ws.Proxy,
		BashEnv:               proxyEnv(c.proxyAddr, c.proxyCACert), // Bash subprocesses inherit the proxy and trusted CA.
		WorkingDir:            sessionWorkDir,
		MaxTurns:              maxTurns,
		MaxDuration:           maxDuration,
		Compaction:            compactionConfig(c.window),
		Todos:                 actool.NewTodoStore(),
		// large tool output spills to cmd-output/ under the session dir.
		// Use the SDK's default 30000-character tool.Capture limit.
		ToolOutputDir: filepath.Join(sessionWorkDir, "cmd-output"),
		// At the step budget, SDK settlement produces a summary. Prompt and turn budget
		// are editable per agent; empty/0 uses the generic ten-turn default.
		Settlement:   wrapupSettlement(agentKey, nil, locale.FromContext(ctx)),
		NonStreaming: c.nonStreaming(), // Non-streaming profiles use Provider.Complete.
		MaxTokens:    c.maxTokens(),    // 0 omits the limit and uses the server default.
	}
	steeringState := &chatSteeringState{}
	drains := chatSteeringDrainsFrom(ctx)
	seals := chatSteeringSealFrom(ctx)
	drain := func() []string { return nil }
	seal := func() []string { return nil }
	if drains != nil {
		if d := drains(agentKey); d != nil {
			drain = d
		}
	}
	if seals != nil {
		seal = func() []string { return seals(agentKey) }
	}
	steeringWired := drains != nil || seals != nil
	if c.guard != nil {
		opts.Hooks = c.guard.Hooks()
	}
	if c.extraHooks != nil {
		opts.Hooks = c.extraHooks
	}
	if steeringWired {
		opts.Hooks = chatSteeringHooks{inner: opts.Hooks, drain: drain, state: steeringState}
		// Wrap only the harness's main-loop model calls: opts.Provider stays raw so
		// compaction's summarizer and any other auxiliary completion cannot fire the
		// steering turn hooks. The tool-turn suppression still resets per model call.
		turnHooks := chatSteeringTurnHooksFrom(ctx)
		if !turnHooks.wired() {
			turnHooks = chatSteeringTurnHooks{begin: func() {}, commit: func() {}, end: func() {}}
		}
		begin := turnHooks.begin
		turnHooks.begin = func() {
			steeringState.reset()
			begin()
		}
		opts.Deps.CallModel, opts.Deps.CallModelSync = wrapSteeringModelCalls(c.prov, opts.Deps.CallModel, opts.Deps.CallModelSync, turnHooks)
		ctx = withChatSteeringState(ctx, steeringState)
	}
	if c.tx != nil { // persist raw human↔AI conversation; one accumulating file per thread
		opts.Transcript = c.tx
		opts.SessionID = sessionID
	}
	// Experimental noa compaction stores persistent archives under <workDir>/noa/<SessionID>.
	enableNoa(&opts, c.noaEnabledFn, c.workDir, "chat-"+sessionID, noaWarn("chat-"+sessionID))
	ctx = attachSideCapture(ctx, &opts)
	s := agentcore.NewSession(opts)
	defer s.Close()
	// reload prior conversation so the agent has context across turns (each Chat is
	// a fresh session). First turn: no file yet → Resume loads nothing and proceeds.
	if c.tx != nil {
		_ = s.Resume(sessionID)
	}
	// re-unlock skill-gated MCPs from prior Skill() calls in the reloaded history so
	// revealed tools stay callable across the fresh session.
	seedUnlockFromHistory(s.Messages(), def.UnlockSkill)
	started := time.Now()
	emitStep := func(r db.Activity) {
		if emit != nil {
			r.Worker = agentKey
			emit(r)
		}
	}
	text, reason, turns, err := captureRunSessionTurns(ctx, s, message, emitStep)
	turnsUsed := turns
	if steeringWired {
		endChatSteeringTurn(ctx)
	}
	// Guidance accepted after a Stop-triggered continuation is invisible to the
	// harness (it suppresses further Stop hooks until a tool turn), so it is
	// delivered here in bounded same-session continuations instead of being
	// dropped. The same budget covers the turn's final drain (seal), so delivering
	// late guidance can never extend past MaxTurns/MaxDuration or undo a veto.
	//
	// Budget accounting: turns accumulate across continuations (each Prompt starts
	// the SDK turn counter at 1) and the loop stops STARTING a continuation once the
	// turn's maxTurns is spent or its wall clock is gone. Note the SDK limitation:
	// agentcore passes immutable MaxTurns/MaxDuration into every Prompt, so a
	// continuation that does start still receives a fresh full step/time window
	// (until norma supports per-Prompt budget overrides). This gate bounds the
	// number and start time of continuations; it does not shrink their window.
	sealed := false
	for i := 0; i < maxSteeringContinuations && steeringWired && err == nil && ctx.Err() == nil && reason == harness.ReasonCompleted; i++ {
		if maxDuration > 0 && time.Since(started) >= maxDuration {
			break
		}
		if maxTurns > 0 && turnsUsed >= maxTurns {
			break
		}
		batch := drain()
		if len(batch) == 0 {
			if sealed { // the final drain runs once, under the same cap
				break
			}
			sealed = true
			batch = seal()
		}
		if len(batch) == 0 {
			break
		}
		text, reason, turns, err = captureRunSessionTurns(ctx, s, SteeringContinuationText(batch), emitStep)
		turnsUsed += turns
		if steeringWired {
			endChatSteeringTurn(ctx)
		}
	}
	return text, err
}
