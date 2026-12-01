package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/internal/browsershot"
)

func withFakeCapture(t *testing.T, fn func(browsershot.Config, string) (browsershot.Shot, bool)) {
	t.Helper()
	orig := captureBrowserShot
	captureBrowserShot = fn
	t.Cleanup(func() { captureBrowserShot = orig })
}

func TestBrowserShotResult(t *testing.T) {
	if !browserShotResult(db.Activity{Kind: "tool_result"}, "mcp__browser__browser_navigate") {
		t.Fatal("browser MCP result not selected for a screenshot")
	}
	for _, r := range []db.Activity{
		{Kind: "tool_use", Tool: "mcp__browser__browser_navigate"},
		{Kind: "tool_result", Tool: "Bash"},
		{Kind: "text", Tool: "mcp__browser__browser_navigate"},
	} {
		if browserShotResult(r, r.Tool) {
			t.Fatalf("%s/%s wrongly selected for a screenshot", r.Kind, r.Tool)
		}
	}
	// Deferred calls keep their real name through the wrapper.
	if !browserShotResult(db.Activity{Kind: "tool_result", Tool: "ExecuteExtraTool"}, "mcp__browser__browser_click") {
		t.Fatal("deferred browser call not selected for a screenshot")
	}
}

func TestDeferredBrowserTool(t *testing.T) {
	got := deferredBrowserTool("ExecuteExtraTool", []byte(`{"tool_name":"mcp__browser__browser_navigate","params":{"url":"https://example.test/"}}`))
	if got != "mcp__browser__browser_navigate" {
		t.Fatalf("deferred browser tool resolved to %q", got)
	}
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"ExecuteExtraTool", `{"tool_name":"Bash","params":{}}`},
		{"ExecuteExtraTool", `not json`},
		{"Bash", `{"tool_name":"mcp__browser__browser_navigate"}`},
	} {
		if got := deferredBrowserTool(tc.name, []byte(tc.input)); got != "" {
			t.Fatalf("%s/%s wrongly resolved to %q", tc.name, tc.input, got)
		}
	}
}

func TestAttachBrowserShotRecordsActivityImage(t *testing.T) {
	base := t.TempDir()
	withFakeCapture(t, func(cfg browsershot.Config, tool string) (browsershot.Shot, bool) {
		if cfg.Base != base || cfg.Dir != base+"/tasks/3/i7" {
			t.Fatalf("capture got base=%q dir=%q", cfg.Base, cfg.Dir)
		}
		return browsershot.Shot{Path: "tasks/3/i7/browser-1.png", URL: "https://example.test/", Tool: tool}, true
	})
	cfg, ok := browserShotsFrom(WithBrowserShots(context.Background(), base, base+"/tasks/3/i7"))
	if !ok {
		t.Fatal("run context lost its browser shot target")
	}
	out := attachBrowserShot(cfg, db.Activity{
		Kind: "tool_result", Tool: "mcp__browser__browser_navigate",
		Metadata: json.RawMessage(`{"llm_transition":{"mode":"manual"}}`),
	}, "mcp__browser__browser_navigate")
	var meta struct {
		Transition map[string]any   `json:"llm_transition"`
		Shot       browsershot.Shot `json:"browser_shot"`
	}
	if err := json.Unmarshal(out.Metadata, &meta); err != nil {
		t.Fatalf("activity metadata is not JSON: %v", err)
	}
	if meta.Shot.Path != "tasks/3/i7/browser-1.png" || meta.Shot.URL != "https://example.test/" {
		t.Fatalf("browser_shot not recorded: %+v", meta.Shot)
	}
	if meta.Transition == nil {
		t.Fatal("attachBrowserShot dropped existing activity metadata")
	}
}

func TestAttachBrowserShotKeepsUnparseableMetadata(t *testing.T) {
	withFakeCapture(t, func(browsershot.Config, string) (browsershot.Shot, bool) {
		return browsershot.Shot{Path: "tasks/3/i7/browser-1.png"}, true
	})
	out := attachBrowserShot(browserShotConfig{base: t.TempDir(), dir: t.TempDir()},
		db.Activity{Kind: "tool_result", Tool: "mcp__browser__browser_click", Metadata: json.RawMessage(`[1,2]`)},
		"mcp__browser__browser_click")
	if string(out.Metadata) != `[1,2]` {
		t.Fatalf("metadata rewritten to %s", out.Metadata)
	}
}

func TestAttachBrowserShotSkipsWithoutCapture(t *testing.T) {
	withFakeCapture(t, func(browsershot.Config, string) (browsershot.Shot, bool) {
		return browsershot.Shot{}, false // CDP unreachable
	})
	out := attachBrowserShot(browserShotConfig{base: t.TempDir(), dir: t.TempDir()}, db.Activity{Kind: "tool_result", Tool: "mcp__browser__browser_click"}, "mcp__browser__browser_click")
	if len(out.Metadata) != 0 {
		t.Fatalf("unreachable capture changed the activity: %s", out.Metadata)
	}
}

func TestAttachBrowserShotSurvivesPanic(t *testing.T) {
	withFakeCapture(t, func(browsershot.Config, string) (browsershot.Shot, bool) {
		panic("capture exploded")
	})
	out := attachBrowserShot(browserShotConfig{base: t.TempDir(), dir: t.TempDir()}, db.Activity{Kind: "tool_result", Tool: "mcp__browser__browser_click", Summary: "ok"}, "mcp__browser__browser_click")
	if out.Summary != "ok" || len(out.Metadata) != 0 {
		t.Fatalf("panicking capture damaged the activity: %+v", out)
	}
}

func TestWithBrowserShotsRequiresDirs(t *testing.T) {
	if _, ok := browserShotsFrom(WithBrowserShots(context.Background(), "", "")); ok {
		t.Fatal("empty dirs still enabled browser shots")
	}
}

func TestBrowserShotToolPrefix(t *testing.T) {
	if !strings.HasPrefix(browserMCPToolPrefix, "mcp__browser__") {
		t.Fatalf("unexpected browser tool prefix %q", browserMCPToolPrefix)
	}
}
