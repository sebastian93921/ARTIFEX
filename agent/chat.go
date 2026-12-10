package agent

import (
	"context"
	"github.com/sebastianmkk/artifex/locale"
	"os"
	"path/filepath"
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
type chatSteeringDrainKey struct{}

func WithChatSteeringDrain(ctx context.Context, drain func() (string, bool)) context.Context {
	return context.WithValue(ctx, chatSteeringDrainKey{}, drain)
}

func chatSteeringDrainFrom(ctx context.Context) func() (string, bool) {
	drain, _ := ctx.Value(chatSteeringDrainKey{}).(func() (string, bool))
	return drain
}

type chatSteeringHooks struct {
	inner harness.HookRunner
	drain func() (string, bool)
}

func chatSteeringText(msg string) string {
	return "[Live user steering]\n" + msg + "\nAdjust your next action using this new guidance. Do not restart or repeat completed work."
}

func (h chatSteeringHooks) PreToolUse(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	if msg, ok := h.drain(); ok {
		return true, chatSteeringText(msg) + "\nThe interrupted tool call was not executed.", nil
	}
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
	if msg, ok := h.drain(); ok {
		return false, []string{chatSteeringText(msg)}, ""
	}
	if h.inner != nil {
		return h.inner.Stop(ctx, messages)
	}
	return false, nil, ""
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
	if c.guard != nil {
		opts.Hooks = c.guard.Hooks()
	}
	if drain := chatSteeringDrainFrom(ctx); drain != nil {
		opts.Hooks = chatSteeringHooks{inner: opts.Hooks, drain: drain}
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
	text, _, err := captureRunSession(ctx, s, message, func(r db.Activity) {
		if emit != nil {
			r.Worker = agentKey
			emit(r)
		}
	})
	return text, err
}
