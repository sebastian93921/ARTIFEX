package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/sebastianmkk/artifex/intercept"
)

func wsRequest(t *testing.T, handler http.HandlerFunc, convID int64, query string, aid int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/conversations"+query, nil)
	req.SetPathValue("id", strconv.FormatInt(convID, 10))
	if aid > 0 {
		req.SetPathValue("aid", strconv.FormatInt(aid, 10))
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func publishTestArtifact(t *testing.T, s *Server, convID int64, rel, body, title string) (string, []byte) {
	t.Helper()
	root := s.conversationWorkspaceDir(convID)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := intercept.WithConvID(context.Background(), convID)
	ref, err := s.publishConversationArtifact(ctx, root, rel, title)
	if err != nil {
		t.Fatalf("publish %s: %v", rel, err)
	}
	if ref.ID <= 0 || ref.Name == "" {
		t.Fatalf("publish %s returned %+v", rel, ref)
	}
	return root, []byte(body)
}

// TestWorkspacePathConfinesConversationFiles covers traversal, absolute paths and
// symlink escapes before any HTTP layer is involved.
func TestWorkspacePathConfinesConversationFiles(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "ok.txt"))
	write(filepath.Join(root, "sub", "nested.txt"))
	secret := filepath.Join(outside, "secret.txt")
	write(secret)

	for _, rel := range []string{"ok.txt", "sub/nested.txt", "./ok.txt", "sub/../ok.txt"} {
		if _, err := workspacePath(root, rel); err != nil {
			t.Fatalf("%s rejected: %v", rel, err)
		}
	}
	for _, rel := range []string{"../secret.txt", "../../etc/passwd", "/etc/passwd", "/", `..\secret.txt`, "sub/../../secret.txt"} {
		if _, err := workspacePath(root, rel); err == nil {
			t.Fatalf("%q escaped the workspace", rel)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(secret, filepath.Join(root, "link.txt")); err == nil {
			if _, err := workspacePath(root, "link.txt"); err == nil {
				t.Fatal("file symlink escape accepted")
			}
		}
		if err := os.Symlink(outside, filepath.Join(root, "linkdir")); err == nil {
			if _, err := workspacePath(root, "linkdir/secret.txt"); err == nil {
				t.Fatal("directory symlink escape accepted")
			}
		}
		// A symlink that stays inside the root remains usable.
		if err := os.Symlink(filepath.Join(root, "ok.txt"), filepath.Join(root, "inside.txt")); err == nil {
			if _, err := workspacePath(root, "inside.txt"); err != nil {
				t.Fatalf("inside symlink rejected: %v", err)
			}
		}
	}
}

// TestPublishArtifactServesSandboxedPreview proves the end-to-end contract: an
// agent publishes report.html, the transcript gains an artifact card, preview is
// sandboxed and download is an opaque attachment.
func TestPublishArtifactServesSandboxedPreview(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	html := "<!doctype html><html><body><h1>Engagement report</h1><script>alert(1)</script></body></html>"
	publishTestArtifact(t, s, conv.ID, "report.html", html, "Report")

	// The transcript card carries the artifact metadata.
	rec := conversationRequest(s.pgConversationMessages, http.MethodGet, conv.ID, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("messages: %d %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Items []struct {
			Kind     string          `json:"kind"`
			Worker   string          `json:"worker"`
			Metadata json.RawMessage `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Artifact struct {
			ArtifactID int64  `json:"artifact_id"`
			Name       string `json:"name"`
			Mime       string `json:"mime"`
			Preview    string `json:"preview"`
		} `json:"artifact"`
	}
	if len(page.Items) != 1 || page.Items[0].Kind != "artifact" {
		t.Fatalf("artifact card missing: %+v", page.Items)
	}
	if err := json.Unmarshal(page.Items[0].Metadata, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Artifact.ArtifactID == 0 || meta.Artifact.Name != "report.html" || meta.Artifact.Mime != "text/html" || meta.Artifact.Preview != "html" {
		t.Fatalf("artifact metadata = %+v", meta)
	}

	rec = wsRequest(t, s.listConversationArtifacts, conv.ID, "?x=1", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Artifacts []conversationArtifactDTO `json:"artifacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Artifacts) != 1 || list.Artifacts[0].Preview != "html" || list.Artifacts[0].PreviewURL == "" {
		t.Fatalf("artifacts = %+v", list.Artifacts)
	}

	rec = wsRequest(t, s.previewConversationArtifact, conv.ID, "", meta.Artifact.ArtifactID)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("preview content type = %q", got)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"sandbox", "default-src 'none'", "frame-ancestors 'self'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("preview CSP %q misses %q", csp, want)
		}
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("preview missed nosniff: %v", rec.Header())
	}
	if strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatal("preview forced a download")
	}
	if !strings.Contains(rec.Body.String(), "Engagement report") {
		t.Fatal("preview body missing")
	}

	rec = wsRequest(t, s.downloadConversationArtifact, conv.ID, "", meta.Artifact.ArtifactID)
	if rec.Code != http.StatusOK {
		t.Fatalf("download: %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("download content type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, "report.html") {
		t.Fatalf("download disposition = %q", cd)
	}
	if rec.Body.String() != html {
		t.Fatal("download body differs")
	}

	// Re-publishing the same path refreshes the same card instead of duplicating it.
	publishTestArtifact(t, s, conv.ID, "report.html", html+"<!-- v2 -->", "Report v2")
	if n, err := pg.CountConversationArtifacts(conv.ID); err != nil || n != 1 {
		t.Fatalf("artifact count after republish = %d (%v)", n, err)
	}
}

// TestArtifactPreviewModes covers text and download-only files.
func TestArtifactPreviewModes(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	publishTestArtifact(t, s, conv.ID, "notes.md", "# Notes\n", "")
	publishTestArtifact(t, s, conv.ID, "payload.bin", "binary-ish", "")

	arts, err := pg.ListConversationArtifacts(conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]conversationArtifactDTO{}
	for _, a := range arts {
		byName[a.Name] = artifactDTO(a)
	}
	if byName["notes.md"].Preview != "text" || byName["payload.bin"].Preview != "download" {
		t.Fatalf("preview kinds = %+v", byName)
	}
	rec := wsRequest(t, s.previewConversationArtifact, conv.ID, "", byName["notes.md"].ID)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("text preview: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = wsRequest(t, s.previewConversationArtifact, conv.ID, "", byName["payload.bin"].ID)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("download-only preview = %d", rec.Code)
	}
	rec = wsRequest(t, s.downloadConversationArtifact, conv.ID, "", byName["payload.bin"].ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("download-only download = %d", rec.Code)
	}
}

// TestArtifactAccessIsConversationScoped rejects another thread's artifact and
// workspace path escapes at the HTTP boundary.
func TestArtifactAccessIsConversationScoped(t *testing.T) {
	s, pg := conversationTestServer(t)
	owner := createTestConversation(t, pg)
	other := createTestConversation(t, pg)
	root, _ := publishTestArtifact(t, s, owner.ID, "report.html", "<h1>x</h1>", "")
	arts, _ := pg.ListConversationArtifacts(owner.ID)
	if len(arts) != 1 {
		t.Fatal("artifact not registered")
	}
	aid := arts[0].ID

	for _, h := range []http.HandlerFunc{s.downloadConversationArtifact, s.previewConversationArtifact} {
		if rec := wsRequest(t, h, other.ID, "", aid); rec.Code != http.StatusNotFound {
			t.Fatalf("cross-conversation artifact served: %d %s", rec.Code, rec.Body.String())
		}
		if rec := wsRequest(t, h, owner.ID, "", aid); rec.Code != http.StatusOK {
			t.Fatalf("owner artifact failed: %d", rec.Code)
		}
	}

	if err := os.WriteFile(filepath.Join(filepath.Dir(root), "sibling-secret.txt"), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"?path=../sibling-secret.txt",
		"?path=/etc/passwd",
		"?path=..%2F..%2Fetc%2Fpasswd",
	} {
		if rec := wsRequest(t, s.downloadConversationWorkspaceFile, owner.ID, q, 0); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d (%s)", q, rec.Code, rec.Body.String())
		}
	}
	if rec := wsRequest(t, s.listConversationWorkspace, owner.ID, "?path=..", 0); rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal listing = %d", rec.Code)
	}
}

// TestWorkspaceListingAndStats returns the tree the sidebar renders.
func TestWorkspaceListingAndStats(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	publishTestArtifact(t, s, conv.ID, "reports/report.html", "<h1>r</h1>", "")
	publishTestArtifact(t, s, conv.ID, "notes.txt", "hello", "")
	root := s.conversationWorkspaceDir(conv.ID)
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Symlink("/etc/passwd", filepath.Join(root, "escape.txt"))
	}

	rec := wsRequest(t, s.listConversationWorkspace, conv.ID, "", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Path    string           `json:"path"`
		Entries []workspaceEntry `json:"entries"`
		Stats   workspaceStats   `json:"stats"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range body.Entries {
		names = append(names, e.Name)
		if e.Name == "escape.txt" {
			t.Fatal("symlink listed in the tree")
		}
	}
	if strings.Join(names, ",") != "empty,reports,notes.txt" {
		t.Fatalf("entries = %v", names)
	}
	if body.Stats.Files != 2 || body.Stats.Dirs < 1 || body.Stats.Artifacts != 2 || body.Stats.Bytes == 0 {
		t.Fatalf("stats = %+v", body.Stats)
	}

	rec = wsRequest(t, s.listConversationWorkspace, conv.ID, "?path=reports", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("subdir: %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Path != "reports" || len(body.Entries) != 1 || body.Entries[0].Preview != "html" {
		t.Fatalf("subdir body = %+v", body)
	}
}

// TestArtifactLimits enforces the documented size and count caps.
func TestArtifactLimits(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	root := s.conversationWorkspaceDir(conv.ID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(root, "big.bin")
	if err := os.WriteFile(big, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(big, maxArtifactBytes+1); err != nil {
		t.Fatal(err)
	}
	ctx := intercept.WithConvID(context.Background(), conv.ID)
	if _, err := s.publishConversationArtifact(ctx, root, "big.bin", ""); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversize publish = %v", err)
	}

	for i := 0; i < maxArtifactFiles; i++ {
		if _, err := pg.UpsertConversationArtifact(conv.ID, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("f%d.txt", i), 1, "text/plain", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "last.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.publishConversationArtifact(ctx, root, "last.txt", ""); err == nil || !strings.Contains(err.Error(), "artifact limit") {
		t.Fatalf("count-limited publish = %v", err)
	}
}

// TestCleanWorkspaceKeepsRootAndSyncsArtifacts covers the Trash action: full
// cleanup, root reuse, artifact-list synchronization and an audit activity.
func TestCleanWorkspaceKeepsRootAndSyncsArtifacts(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	root, _ := publishTestArtifact(t, s, conv.ID, "report.html", "<h1>x</h1>", "")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "data.bin"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}

	// An in-flight turn blocks cleanup.
	s.chatMu.Lock()
	s.chatBusy[s.convBusyKey(conv.ID)] = true
	s.chatMu.Unlock()
	rec := conversationRequest(s.cleanConversationWorkspace, http.MethodPost, conv.ID, "/workspace/clean", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("clean while running = %d %s", rec.Code, rec.Body.String())
	}
	if !workspaceFileExists(root, "report.html") {
		t.Fatal("busy rejection still deleted files")
	}
	s.chatMu.Lock()
	delete(s.chatBusy, s.convBusyKey(conv.ID))
	s.chatMu.Unlock()

	// A queued/running retest for this thread also blocks cleanup.
	fid, err := pg.AddFinding(0, 0, "artifacts", "workspace test", "low", "s", "e", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.DeleteFinding(fid) })
	if _, err := pg.Exec(`INSERT INTO conversation_retest_queue(parent_conversation_id, finding_id, position) VALUES ($1,$2,1)`, conv.ID, fid); err != nil {
		t.Fatal(err)
	}
	rec = conversationRequest(s.cleanConversationWorkspace, http.MethodPost, conv.ID, "/workspace/clean", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("clean with active retest = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := pg.Exec(`UPDATE conversation_retest_queue SET status='stopped' WHERE parent_conversation_id=$1`, conv.ID); err != nil {
		t.Fatal(err)
	}

	rec = conversationRequest(s.cleanConversationWorkspace, http.MethodPost, conv.ID, "/workspace/clean", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("clean: %d %s", rec.Code, rec.Body.String())
	}
	var cleaned struct {
		RemovedFiles int      `json:"removed_files"`
		RemovedDirs  int      `json:"removed_dirs"`
		RemovedBytes int64    `json:"removed_bytes"`
		Errors       []string `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cleaned); err != nil {
		t.Fatal(err)
	}
	if cleaned.RemovedFiles != 2 || cleaned.RemovedDirs < 1 || cleaned.RemovedBytes == 0 || len(cleaned.Errors) != 0 {
		t.Fatalf("clean result = %+v", cleaned)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		t.Fatalf("workspace root removed: %v", err)
	}
	ents, _ := os.ReadDir(root)
	if len(ents) != 0 {
		t.Fatalf("workspace not empty: %v", ents)
	}
	if arts, _ := pg.ListConversationArtifacts(conv.ID); len(arts) != 0 {
		t.Fatalf("artifacts not cleared: %+v", arts)
	}
	rec = conversationRequest(s.pgConversationMessages, http.MethodGet, conv.ID, "", "")
	if !strings.Contains(rec.Body.String(), `"kind":"workspace"`) {
		t.Fatalf("cleanup activity missing: %s", rec.Body.String())
	}

	// The root is reusable: a later agent write publishes normally.
	publishTestArtifact(t, s, conv.ID, "report.html", "<h1>again</h1>", "")
	rec = conversationRequest(s.cleanConversationWorkspace, http.MethodPost, conv.ID, "/workspace/clean", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("second clean: %d", rec.Code)
	}
}
