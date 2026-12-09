package agent

import (
	"context"
	"strings"

	actool "github.com/Autumn-27/norma/tool"
)

// analysisOnlyKey marks a run that must not touch the target: chain analysis is
// documented as read/analysis-only, so its conversations get no shell, no file
// writes, no WebFetch and no MCP tools regardless of what the bound agents could
// otherwise use.
type analysisOnlyKey struct{}

// WithAnalysisOnly restricts every agent run under ctx to read/analysis tools.
func WithAnalysisOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, analysisOnlyKey{}, true)
}

// AnalysisOnlyFrom reports whether ctx carries the analysis-only restriction.
func AnalysisOnlyFrom(ctx context.Context) bool {
	on, _ := ctx.Value(analysisOnlyKey{}).(bool)
	return on
}

// analysisOnlyTool keeps read-only inspection tools and drops execution, writes,
// network fetch and MCP surfaces. Everything else (host tools, domain reads) is
// still gated by the per-agent tools-table binding.
func analysisOnlyTool(t actool.CoreTool) bool {
	name := t.Name()
	switch name {
	case "Bash", "Write", "Edit", "MultiEdit", "Skill", "WebFetch":
		return false
	}
	return !strings.HasPrefix(name, "shell_") && !strings.HasPrefix(name, "mcp__")
}

// analysisOnlyTools filters a tool list and strips MCP wiring from def.
func analysisOnlyTools(tools []actool.CoreTool, def DeferredInfo) ([]actool.CoreTool, DeferredInfo) {
	out := make([]actool.CoreTool, 0, len(tools))
	for _, t := range tools {
		if analysisOnlyTool(t) {
			out = append(out, t)
		}
	}
	def.Deferred = nil
	def.GlobalNames = nil
	def.Unlock = nil
	def.UnlockSkill = nil
	return out, def
}
