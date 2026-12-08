package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sebastianmkk/artifex/db"
)

// conversationTestServer is a minimal chat server over the configured test
// database, skipping when no database is available.
func conversationTestServer(t *testing.T) (*Server, *db.DB) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	return &Server{
		ctx:        context.Background(),
		m:          &Manager{pg: pg, dir: t.TempDir()},
		chatBusy:   map[string]bool{},
		chatCancel: map[string]context.CancelCauseFunc{},
	}, pg
}

func createTestConversation(t *testing.T, pg *db.DB) *db.Conversation {
	t.Helper()
	conv, err := pg.CreateConversation("mainagent", fmt.Sprintf("shot-%d", time.Now().UnixNano()), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteConversation(conv.ID) })
	return conv
}

func conversationRequest(handler http.HandlerFunc, method string, id int64, query, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/conversations"+query, strings.NewReader(body))
	if id > 0 {
		req.SetPathValue("id", strconv.FormatInt(id, 10))
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func writeSessionFile(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestConversationMessagesCarryBrowserShotMetadata proves the ChatAgent capture
// hook reaches the shared transcript payload: both the history page and the
// incremental tail return Activity.metadata.browser_shot.
func TestConversationMessagesCarryBrowserShotMetadata(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	sessionDir := filepath.Join(s.m.dir, "sessions", s.convBusyKey(conv.ID))
	shotPath := filepath.ToSlash(filepath.Join("sessions", s.convBusyKey(conv.ID), "browser-shots", "browser-1.png"))
	meta, err := json.Marshal(map[string]any{"browser_shot": map[string]any{
		"path": shotPath,
		"url":  "https://example.test/",
		"tool": "mcp__browser__browser_navigate",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.AppendConvActivity(conv.ID, db.Activity{
		Kind: "tool_result", Tool: "mcp__browser__browser_navigate", ToolUseID: "call-1", Metadata: meta,
	}); err != nil {
		t.Fatal(err)
	}
	shotFile := writeSessionFile(t, filepath.Join(sessionDir, "browser-shots"), "browser-1.png")

	// The transcript's BrowserShot thumbnail loads exactly this relative path.
	rec := httptest.NewRecorder()
	s.wsDownload(rec, httptest.NewRequest(http.MethodGet, "/api/workspace/download?inline=1&path="+shotPath, nil))
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("inline shot download: status %d, %d bytes (%v)", rec.Code, rec.Body.Len(), shotFile)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "" {
		t.Fatalf("inline shot download forced a disposition: %q", got)
	}

	for _, query := range []string{"", "?since=0"} {
		rec := conversationRequest(s.pgConversationMessages, http.MethodGet, conv.ID, query, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%q: status %d: %s", query, rec.Code, rec.Body.String())
		}
		var body struct {
			Items []struct {
				Metadata struct {
					BrowserShot struct {
						Path string `json:"path"`
						URL  string `json:"url"`
						Tool string `json:"tool"`
					} `json:"browser_shot"`
				} `json:"metadata"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		if len(body.Items) != 1 {
			t.Fatalf("%q: got %d items, want 1", query, len(body.Items))
		}
		shot := body.Items[0].Metadata.BrowserShot
		if shot.Path != shotPath || shot.URL != "https://example.test/" || shot.Tool != "mcp__browser__browser_navigate" {
			t.Fatalf("%q: browser_shot not returned: %+v", query, shot)
		}
	}
}

// TestConversationDeleteRemovesWorkspace keeps deleted threads from leaving any
// workspace files (screenshots, artifacts, uploads) behind, on single and batch
// deletion, without touching other conversations.
func TestConversationDeleteRemovesWorkspace(t *testing.T) {
	s, pg := conversationTestServer(t)
	single := createTestConversation(t, pg)
	batched := createTestConversation(t, pg)
	kept := createTestConversation(t, pg)

	singleDir := filepath.Join(s.m.dir, "sessions", s.convBusyKey(single.ID))
	singleShot := writeSessionFile(t, filepath.Join(singleDir, "browser-shots"), "browser-1.png")
	legacyShot := writeSessionFile(t, singleDir, "browser-2.png")
	artifactFile := writeSessionFile(t, filepath.Join(singleDir, "reports"), "report.html")
	batchedShot := writeSessionFile(t, filepath.Join(s.m.dir, "sessions", s.convBusyKey(batched.ID), "browser-shots"), "browser-3.png")
	keptShot := writeSessionFile(t, filepath.Join(s.m.dir, "sessions", s.convBusyKey(kept.ID), "browser-shots"), "browser-4.png")
	if _, err := pg.UpsertConversationArtifact(single.ID, "reports/report.html", "report.html", 4, "text/html", ""); err != nil {
		t.Fatal(err)
	}

	rec := conversationRequest(s.pgDeleteConversation, http.MethodDelete, single.ID, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("single delete: status %d: %s", rec.Code, rec.Body.String())
	}
	for _, gone := range []string{singleShot, legacyShot, artifactFile, singleDir} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("single delete left %s behind: %v", gone, err)
		}
	}
	for _, alive := range []string{batchedShot, keptShot} {
		if _, err := os.Stat(alive); err != nil {
			t.Fatalf("single delete touched another session: %v", err)
		}
	}

	body, err := json.Marshal(map[string]any{"ids": []int64{batched.ID}})
	if err != nil {
		t.Fatal(err)
	}
	rec = conversationRequest(s.pgDeleteConversationsBatch, http.MethodPost, 0, "/delete/batch", string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("batch delete: status %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Dir(batchedShot)); !os.IsNotExist(err) {
		t.Fatalf("batch delete left the workspace dir behind: %v", err)
	}
	if _, err := os.Stat(keptShot); err != nil {
		t.Fatalf("batch delete touched an unselected session: %v", err)
	}
}
