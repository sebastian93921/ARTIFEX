package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/internal/browsershot"
)

type chatShotProvider struct {
	tool string
	call int
}

func (p *chatShotProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.call++
	if p.call == 1 {
		input, _ := json.Marshal(map[string]string{"url": "https://example.test/"})
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "call-shot", Name: p.tool, Input: input},
		}}, "tool_use", llm.Usage{}, nil
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("done")}}, "end_turn", llm.Usage{}, nil
}

func (p *chatShotProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("test expects non-streaming"))
	}
}

// TestChatCapturesBrowserShotIntoSessionDir runs the real ChatAgent turn: a
// browser MCP result must capture into ChatShotDir and carry the shot metadata on
// the emitted activity, exactly what conversation persistence stores.
func TestChatCapturesBrowserShotIntoSessionDir(t *testing.T) {
	const sessionID = "conv-42"
	dir := t.TempDir()
	const toolName = "mcp__browser__browser_navigate"

	oldAugment := ToolAugment
	ToolAugment = func(context.Context, string) ([]actool.CoreTool, DeferredInfo, func()) {
		return []actool.CoreTool{actool.Build(actool.Spec{
			Name:   toolName,
			Schema: map[string]any{"type": "object"},
			Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
				return actool.Text("page opened"), nil
			},
		})}, DeferredInfo{}, func() {}
	}
	t.Cleanup(func() { ToolAugment = oldAugment })

	oldCapture := captureBrowserShot
	captureBrowserShot = func(cfg browsershot.Config, tool string) (browsershot.Shot, bool) {
		if cfg.Base != dir || cfg.Dir != ChatShotDir(dir, sessionID) {
			t.Errorf("capture target base=%q dir=%q, want base=%q dir=%q", cfg.Base, cfg.Dir, dir, ChatShotDir(dir, sessionID))
		}
		return browsershot.Shot{Path: "sessions/conv-42/browser-shots/browser-1.png", URL: "https://example.test/", Tool: tool}, true
	}
	t.Cleanup(func() { captureBrowserShot = oldCapture })

	chat := NewChatAgent(&chatShotProvider{tool: toolName}, "fixture", dir, nil, 100000)
	chat.SetNonStreaming(func() bool { return true })
	var activities []db.Activity
	if _, err := chat.Chat(t.Context(), "mainagent", sessionID, "open the page", 4, time.Minute, false, func(a db.Activity) {
		activities = append(activities, a)
	}); err != nil {
		t.Fatal(err)
	}

	for _, a := range activities {
		if a.Kind != "tool_result" || a.Tool != toolName {
			continue
		}
		var meta struct {
			BrowserShot browsershot.Shot `json:"browser_shot"`
		}
		if err := json.Unmarshal(a.Metadata, &meta); err != nil {
			t.Fatalf("tool result metadata %s is not JSON: %v", a.Metadata, err)
		}
		if meta.BrowserShot.Path != "sessions/conv-42/browser-shots/browser-1.png" || meta.BrowserShot.URL != "https://example.test/" {
			t.Fatalf("browser_shot not attached to the chat tool result: %+v", meta.BrowserShot)
		}
		return
	}
	t.Fatal("chat turn emitted no browser tool result")
}
