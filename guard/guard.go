// Package guard implements the safety boundary layer (docs §11): an audit log,
// user-configured intercept-rule evaluation, and Observer/G5 failure attribution.
// Every tool call passes through the PreToolUse hook before executing.
// (The RoE authorization-scope mechanism was removed; a replacement may be added
// later.) Destructive/exfil gating is no longer hard-coded here — it lives in the
// DB intercept rules (seeded as ordinary [Built-in] rules, so users can disable or
// delete them), evaluated via applyIntercept.
package guard

import (
	"context"
	"encoding/json"
	"github.com/sebastian93921/artifex/locale"
	"regexp"
	"sync"
	"time"

	"github.com/Autumn-27/norma/hook"
	"github.com/sebastian93921/artifex/intercept"
)

// AuditEntry records one gated tool call.
type AuditEntry struct {
	TS      int64  `json:"ts"`
	Tool    string `json:"tool"`
	Action  string `json:"action"` // allow|block
	Reason  string `json:"reason,omitempty"`
	Command string `json:"command,omitempty"`
}

var (
	autoMu            sync.RWMutex
	autoApproveGlobal AutoApproveFunc
)

// SetAutoApprove installs the process-wide automated approval decision. It is
// consulted for ask decisions only and is read on every call so turning the
// feature off takes effect immediately for running agents. Nil restores
// human-in-the-loop behaviour.
func SetAutoApprove(fn AutoApproveFunc) {
	autoMu.Lock()
	autoApproveGlobal = fn
	autoMu.Unlock()
}

// AutoApproveFunc decides whether an "ask" decision may proceed without a human.
// It is consulted ONLY for ask (never for deny), so an operator switch can
// automate approvals without weakening the hard boundaries. The returned reason
// is written to the audit log.
type AutoApproveFunc func(ctx context.Context, tool string, input json.RawMessage) (allow bool, reason string)

// Guard enforces the side-effect policy via agent-core hooks.
type Guard struct {
	mu          sync.Mutex
	audit       []AuditEntry
	attrib      map[string]int // failure attribution counts (Observer / G5)
	reg         *hook.Registry
	interceptor *intercept.Interceptor // optional; nil disables user-configured rules

	autoMu      sync.RWMutex
	autoApprove AutoApproveFunc // optional; nil = every ask waits for a human
}

// New creates a Guard without user-configured intercept rules (used for pentest
// tasks where the Interceptor is not yet available).
func New() *Guard { return newGuard(nil) }

// NewWithInterceptor creates a Guard with user-configured intercept rules.
func NewWithInterceptor(ic *intercept.Interceptor) *Guard { return newGuard(ic) }

func newGuard(ic *intercept.Interceptor) *Guard {
	g := &Guard{attrib: map[string]int{}, interceptor: ic}
	g.reg = hook.NewRegistry().
		On(hook.PreToolUse, g.preToolUse).
		On(hook.PostToolUse, g.postToolUse)
	return g
}

// Hooks returns the hook registry to attach to an agent session.
func (g *Guard) Hooks() *hook.Registry { return g.reg }

// SetAutoApprove installs (or clears) the automated approval decision. It is
// read on every ask, so turning full-auto-red-team off takes effect immediately
// for running agents. Passing nil restores the human-in-the-loop default.
func (g *Guard) SetAutoApprove(fn AutoApproveFunc) {
	g.autoMu.Lock()
	g.autoApprove = fn
	g.autoMu.Unlock()
}

func (g *Guard) autoApproveDecision(ctx context.Context, tool string, input json.RawMessage) (bool, string) {
	g.autoMu.RLock()
	fn := g.autoApprove
	g.autoMu.RUnlock()
	if fn == nil {
		autoMu.RLock()
		fn = autoApproveGlobal
		autoMu.RUnlock()
	}
	if fn == nil {
		return false, ""
	}
	return fn(ctx, tool, input)
}

func (g *Guard) preToolUse(ctx context.Context, ev hook.Event) hook.Result {
	// Extract the shell-command surface for the audit log: Bash + the interactive-shell
	// tools (shell_open's command, shell_send's text). Destructive/exfil gating is no
	// longer hard-coded here — it now lives in the DB intercept rules, evaluated by
	// applyIntercept below. Other tools record an empty command.
	var cmd string
	switch ev.ToolName {
	case "Bash", "shell_open":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Command
	case "shell_send":
		var in struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Text
	}
	g.record(ev.ToolName, "allow", "", cmd)
	return g.applyIntercept(ctx, ev)
}

// applyIntercept evaluates user-configured intercept rules against the tool call.
// Both rules and the fallback judge receive the complete tool input.
func (g *Guard) applyIntercept(ctx context.Context, ev hook.Event) hook.Result {
	if g.interceptor == nil {
		return hook.Result{}
	}
	if !g.interceptor.IsToolEnabled(ev.ToolName) {
		return hook.Result{}
	}
	ctx = intercept.WithCall(ctx, ev.ToolName, ev.Input)
	dec, matched := g.interceptor.Match(ev.ToolName, ev.Input, locale.FromContext(ctx))
	if !matched {
		// No rule matched. Ask the LLM fallback judge (if enabled); when it is off
		// or unwired, keep current behavior and allow.
		d, judged := g.interceptor.Judge(ctx, ev.ToolName, ev.Input)
		if !judged {
			return hook.Result{}
		}
		dec = d
	}
	switch dec.Action {
	case "deny":
		// A deny match records a denied observation without waiting for approval.
		// It remains visible in history and the task interception view.
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "denied")
		return g.block(ev.ToolName, systemBlockMessage(dec.Message), "")
	case "allow":
		// Record explicit rule and model approvals so review details remain auditable.
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "allowed")
		return hook.Result{}
	case "ask":
		// If the worker context is already cancelled (task stopped / killed), block
		// immediately without creating a pending record — avoids orphaned DB entries
		// and makes execOne complete fast, reducing the race against drainSynthetic.
		if ctx.Err() != nil {
			return g.block(ev.ToolName, systemBlockMessage(locale.Text(locale.FromContext(ctx), "Work was cancelled; platform security controls blocked execution")), "")
		}
		// Full-auto-red-team (opt-in, default off): an ask may be auto-approved
		// WITHOUT a human, but only after the invariant hook and a deny match have
		// had their say above. The decision function owns the whitelist.
		if allow, reason := g.autoApproveDecision(ctx, ev.ToolName, ev.Input); allow {
			convID := intercept.ConvIDFromContext(ctx)
			g.interceptor.Log(ctx, convID, dec, ev.ToolName, ev.Input, "allowed(auto_redteam)")
			g.record(ev.ToolName, "allow", "auto_redteam: "+reason, "")
			return hook.Result{}
		}
		convID := intercept.ConvIDFromContext(ctx)
		if !g.interceptor.HandleAsk(ctx, convID, dec, ev.ToolName, ev.Input) {
			return g.block(ev.ToolName, systemBlockMessage(locale.Text(locale.FromContext(ctx), "Human approval was not granted (denied or timed out)")), "")
		}
		return hook.Result{}
	}
	return hook.Result{}
}

// systemBlockMessage frames an intercept block as an ARTIFEX platform-governance
// decision so the agent does not mistake it for a target-side defense.
//
// The bare reasons ("tool execution prohibited" / "user denied") read exactly like a WAF/403 on
// the target, so a pentest agent's instinct is to bypass them — rewrite the
// command, swap the payload, re-encode, retry. That is both futile (the platform
// blocks the class of action, not one string) and wrong (it's a policy decision,
// not an obstacle to defeat). This prefix states plainly that the block comes
// from the platform, is not the target's protection, and that the operation is
// forbidden — so the agent pivots to another approach instead of evading it.
// Audit/history rows keep the raw reason (see Interceptor.Log); only the
// model-facing tool_result carries this framing.
func systemBlockMessage(reason string) string {
	return locale.Text(locale.ServerDefault(), "[ARTIFEX platform control, not target defense] This call was blocked by the platform. ") +
		locale.Text(locale.ServerDefault(), "Reason: ") + reason + locale.Text(locale.ServerDefault(), ". This operation is prohibited.")
}

var reBlocked = regexp.MustCompile(`(?i)\b(403|forbidden|waf|blocked|rate.?limit|429|captcha|denied)\b`)

// postToolUse is the Observer failure-attribution hook (G5): it classifies tool
// results into blocked / error / ok so the planner can change strategy instead
// of giving up at a WAF.
func (g *Guard) postToolUse(_ context.Context, ev hook.Event) hook.Result {
	if ev.ToolName != "Bash" {
		return hook.Result{}
	}
	class := "ok"
	switch {
	case reBlocked.Match(ev.Result):
		class = "blocked"
	case ev.IsError:
		class = "error"
	}
	g.mu.Lock()
	g.attrib[class]++
	g.mu.Unlock()
	return hook.Result{}
}

// Attributions returns failure-attribution counts (Observer / G5).
func (g *Guard) Attributions() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int, len(g.attrib))
	for k, v := range g.attrib {
		out[k] = v
	}
	return out
}

func (g *Guard) block(tool, reason, cmd string) hook.Result {
	g.record(tool, "block", reason, cmd)
	return hook.Result{Decision: "block", Message: reason}
}

func (g *Guard) record(tool, action, reason, cmd string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.audit = append(g.audit, AuditEntry{TS: time.Now().Unix(), Tool: tool, Action: action, Reason: reason, Command: cmd})
	if len(g.audit) > 2000 {
		g.audit = g.audit[len(g.audit)-2000:]
	}
}

// Audit returns a snapshot of recent gated calls (most recent last).
func (g *Guard) Audit() []AuditEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]AuditEntry, len(g.audit))
	copy(out, g.audit)
	return out
}
