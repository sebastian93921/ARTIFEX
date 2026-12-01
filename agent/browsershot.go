package agent

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Autumn-27/norma/tool"
	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/internal/browsershot"
)

// browserMCPToolPrefix marks the browser MCP tools whose results get a page shot.
const browserMCPToolPrefix = "mcp__browser__"

// browserShotConfig is one run's shot target: base is the data dir the activity's
// workspace-relative path resolves against, dir is the run dir receiving the PNG.
type browserShotConfig struct {
	base string
	dir  string
}

type browserShotKey struct{}

// WithBrowserShots enables page screenshots for browser MCP tool results in this
// run. Runs without a working directory (or outside a task) simply skip them.
func WithBrowserShots(ctx context.Context, base, dir string) context.Context {
	if base == "" || dir == "" {
		return ctx
	}
	return context.WithValue(ctx, browserShotKey{}, browserShotConfig{base: base, dir: dir})
}

func browserShotsFrom(ctx context.Context) (browserShotConfig, bool) {
	cfg, ok := ctx.Value(browserShotKey{}).(browserShotConfig)
	return cfg, ok
}

// captureBrowserShot is the capture seam tests replace.
var captureBrowserShot = browsershot.Capture

// browserShotResult reports whether a tool result should carry a page screenshot.
// tool is the effective tool name: deferred calls arrive wrapped in ExecuteExtraTool,
// so their real name comes from the wrapper input.
func browserShotResult(r db.Activity, tool string) bool {
	return r.Kind == "tool_result" && strings.HasPrefix(tool, browserMCPToolPrefix)
}

// deferredBrowserTool resolves the real tool behind an ExecuteExtraTool call. Empty
// means the call is not a deferred browser MCP tool.
func deferredBrowserTool(name string, input []byte) string {
	if name != tool.ExecuteExtraToolName {
		return ""
	}
	var req struct {
		ToolName string `json:"tool_name"`
	}
	if json.Unmarshal(input, &req) != nil || !strings.HasPrefix(req.ToolName, browserMCPToolPrefix) {
		return ""
	}
	return req.ToolName
}

// attachBrowserShot records the page screenshot on a browser tool result so the
// console renders it beside the call. A capture failure leaves the row untouched.
func attachBrowserShot(cfg browserShotConfig, r db.Activity, tool string) (out db.Activity) {
	out = r
	defer func() { _ = recover() }() // a screenshot must never fail the run
	shot, ok := captureBrowserShot(browsershot.Config{Base: cfg.base, Dir: cfg.dir}, tool)
	if !ok {
		return out
	}
	meta := map[string]any{}
	if len(r.Metadata) > 0 {
		if err := json.Unmarshal(r.Metadata, &meta); err != nil {
			return out // never clobber metadata this code cannot parse
		}
	}
	meta["browser_shot"] = shot
	raw, err := json.Marshal(meta)
	if err != nil {
		return out
	}
	out.Metadata = raw
	return out
}
