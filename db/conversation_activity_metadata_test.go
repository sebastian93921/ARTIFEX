package db

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// TestConversationActivityMetadataRoundTrip keeps the browser_shot attachment
// visible to the chat API: metadata must survive insert and both read paths.
func TestConversationActivityMetadataRoundTrip(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	conv, err := d.CreateConversation("mainagent", fmt.Sprintf("shot-metadata-%d", time.Now().UnixNano()), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteConversation(conv.ID) })

	raw := json.RawMessage(`{"browser_shot":{"path":"sessions/conv-1/browser-shots/browser-1.png","url":"https://example.test/","tool":"mcp__browser__browser_navigate"}}`)
	shotID, err := d.AppendConvActivity(conv.ID, Activity{Kind: "tool_result", Tool: "mcp__browser__browser_navigate", ToolUseID: "call-1", Metadata: raw})
	if err != nil {
		t.Fatal(err)
	}
	plainID, err := d.AppendConvActivity(conv.ID, Activity{Kind: "text", Summary: "done"})
	if err != nil {
		t.Fatal(err)
	}

	check := func(label string, items []Activity) {
		t.Helper()
		if len(items) != 2 {
			t.Fatalf("%s: got %d activities, want 2", label, len(items))
		}
		var meta struct {
			BrowserShot struct {
				Path string `json:"path"`
				URL  string `json:"url"`
				Tool string `json:"tool"`
			} `json:"browser_shot"`
		}
		if err := json.Unmarshal(items[0].Metadata, &meta); err != nil {
			t.Fatalf("%s: metadata %s is not JSON: %v", label, items[0].Metadata, err)
		}
		if meta.BrowserShot.Path != "sessions/conv-1/browser-shots/browser-1.png" ||
			meta.BrowserShot.URL != "https://example.test/" ||
			meta.BrowserShot.Tool != "mcp__browser__browser_navigate" {
			t.Fatalf("%s: browser_shot did not round-trip: %+v", label, meta.BrowserShot)
		}
		var empty map[string]any
		if err := json.Unmarshal(items[1].Metadata, &empty); err != nil {
			t.Fatalf("%s: empty metadata %s is not a JSON object: %v", label, items[1].Metadata, err)
		}
	}

	items, cursor, err := d.ConvActivityList(conv.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	check("list", items)
	if cursor != plainID || items[0].ID != shotID {
		t.Fatalf("list cursor=%d first=%d, want cursor=%d first=%d", cursor, items[0].ID, plainID, shotID)
	}

	page, hasMore, err := d.ConvActivityPage(conv.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if hasMore {
		t.Fatal("page reported older history it does not have")
	}
	check("page", page)
}
