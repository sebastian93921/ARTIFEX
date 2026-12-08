package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestPublishArtifactToolRequiresConversationContext covers the tool contract:
// relative paths only, a publisher is required, and the registered artifact is
// reported back to the model.
func TestPublishArtifactToolRequiresConversationContext(t *testing.T) {
	tool := artifactTool()
	call := func(ctx context.Context, body string) string {
		t.Helper()
		res, err := tool.Call(ctx, json.RawMessage(body), nil)
		if err != nil {
			t.Fatalf("call: %v", err)
		}
		return toolResultText(t, res)
	}

	plain := context.Background()
	if got := call(plain, `{"path":"report.html"}`); !strings.Contains(got, "only available in a chat conversation") {
		t.Fatalf("missing conversation context: %q", got)
	}

	var gotRoot, gotRel, gotTitle string
	ctx := WithWorkspaceRoot(plain, "/tmp/workspace")
	ctx = WithArtifactPublisher(ctx, func(_ context.Context, root, rel, title string) (ArtifactRef, error) {
		gotRoot, gotRel, gotTitle = root, rel, title
		return ArtifactRef{ID: 7, Name: "report.html", Path: rel, Size: 42, Mime: "text/html"}, nil
	})
	out := call(ctx, `{"path":"report.html","title":"Engagement report"}`)
	if gotRoot != "/tmp/workspace" || gotRel != "report.html" || gotTitle != "Engagement report" {
		t.Fatalf("publisher args: root=%q rel=%q title=%q", gotRoot, gotRel, gotTitle)
	}
	if !strings.Contains(out, `"id":7`) || !strings.Contains(out, "Published") {
		t.Fatalf("result: %q", out)
	}

	if got := call(ctx, `{"path":"/etc/passwd"}`); !strings.Contains(got, "relative to the working directory") {
		t.Fatalf("absolute path accepted: %q", got)
	}
	if got := call(ctx, `{"path":"  "}`); !strings.Contains(got, "path is required") {
		t.Fatalf("empty path accepted: %q", got)
	}

	failing := WithWorkspaceRoot(plain, "/tmp/workspace")
	failing = WithArtifactPublisher(failing, func(context.Context, string, string, string) (ArtifactRef, error) {
		return ArtifactRef{}, fmt.Errorf("The path is outside the conversation workspace")
	})
	if got := call(failing, `{"path":"../secret.txt"}`); !strings.Contains(got, "outside the conversation workspace") {
		t.Fatalf("publisher error swallowed: %q", got)
	}
}

// TestChatWorkspaceRootOverride proves a conversation turn's shared workspace
// replaces the per-session default.
func TestChatWorkspaceRootOverride(t *testing.T) {
	ctx := WithWorkspaceRoot(context.Background(), "/data/sessions/conv-3")
	if got := WorkspaceRootFrom(ctx); got != "/data/sessions/conv-3" {
		t.Fatalf("root = %q", got)
	}
	if got := WorkspaceRootFrom(context.Background()); got != "" {
		t.Fatalf("unexpected default root %q", got)
	}
}
