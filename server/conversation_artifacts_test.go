package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/sebastianmkk/artifex/agent"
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

// TestWorkspaceRootConfinesConversationFiles covers traversal, absolute paths and
// symlink escapes through the descriptor-rooted workspace handle.
func TestWorkspaceRootConfinesConversationFiles(t *testing.T) {
	s := &Server{m: &Manager{dir: t.TempDir()}}
	const convID int64 = 7
	rootPath := s.conversationWorkspaceDir(convID)
	if err := os.MkdirAll(filepath.Join(rootPath, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	write := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(rootPath, "ok.txt"))
	write(filepath.Join(rootPath, "sub", "nested.txt"))
	secret := filepath.Join(outside, "secret.txt")
	write(secret)

	root, err := s.openConversationWorkspace(convID, false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	for _, rel := range []string{"ok.txt", "sub/nested.txt", "./ok.txt", "sub/../ok.txt"} {
		f, err := openWorkspaceFile(root, rel)
		if err != nil {
			t.Fatalf("%s rejected: %v", rel, err)
		}
		f.Close()
	}
	for _, rel := range []string{"../secret.txt", "../../etc/passwd", "/etc/passwd", "/", `..\secret.txt`, "sub/../../secret.txt"} {
		if _, err := openWorkspaceFile(root, rel); err == nil || !errors.Is(err, errWorkspaceEscape) {
			t.Fatalf("%q escaped the workspace: %v", rel, err)
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(secret, filepath.Join(rootPath, "link.txt")); err == nil {
			if _, err := openWorkspaceFile(root, "link.txt"); err == nil || !errors.Is(err, errWorkspaceEscape) {
				t.Fatalf("file symlink escape accepted: %v", err)
			}
		}
		if err := os.Symlink(outside, filepath.Join(rootPath, "linkdir")); err == nil {
			if _, err := openWorkspaceFile(root, "linkdir/secret.txt"); err == nil || !errors.Is(err, errWorkspaceEscape) {
				t.Fatalf("directory symlink escape accepted: %v", err)
			}
		}
		// A symlink that stays inside the root remains usable, whether its target
		// is written relative or absolute.
		if err := os.Symlink("ok.txt", filepath.Join(rootPath, "inside-rel.txt")); err == nil {
			if f, err := openWorkspaceFile(root, "inside-rel.txt"); err != nil {
				t.Fatalf("relative inside symlink rejected: %v", err)
			} else {
				f.Close()
			}
		}
		if err := os.Symlink(filepath.Join(rootPath, "ok.txt"), filepath.Join(rootPath, "inside.txt")); err == nil {
			if f, err := openWorkspaceFile(root, "inside.txt"); err != nil {
				t.Fatalf("absolute inside symlink rejected: %v", err)
			} else {
				f.Close()
			}
		}
	}
}

// TestConversationWorkspaceAllowsSymlinkedDataDir keeps deployments whose data
// directory is a symlink working: only the conversation root itself must be real.
func TestConversationWorkspaceAllowsSymlinkedDataDir(t *testing.T) {
	realData := t.TempDir()
	linkParent := t.TempDir()
	dataLink := filepath.Join(linkParent, "data")
	if err := os.Symlink(realData, dataLink); err != nil {
		t.Fatal(err)
	}
	s := &Server{m: &Manager{dir: dataLink}}
	const convID int64 = 11
	root, err := s.openConversationWorkspace(convID, true)
	if err != nil {
		t.Fatalf("symlinked data dir rejected: %v", err)
	}
	defer root.Close()
	if err := root.WriteFile("inside.txt", []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := openWorkspaceFile(root, "inside.txt")
	if err != nil {
		t.Fatalf("file under symlinked data dir: %v", err)
	}
	f.Close()
	if info, err := os.Stat(filepath.Join(realData, "sessions", s.convBusyKey(convID))); err != nil || !info.IsDir() {
		t.Fatalf("workspace not created under the real data dir: %v", err)
	}
}

// TestConversationWorkspaceRejectsSymlinkedRoot is the H1 regression: a
// conversation root replaced by a symlink must not serve or delete outside files.
func TestConversationWorkspaceRejectsSymlinkedRoot(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	rootPath := s.conversationWorkspaceDir(conv.ID)
	if err := os.RemoveAll(rootPath); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("OUTSIDE-VICTIM"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(rootPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, rootPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(rootPath) })

	rec := wsRequest(t, s.listConversationWorkspace, conv.ID, "", 0)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("listing through a symlinked root = %d %s", rec.Code, rec.Body.String())
	}
	rec = wsRequest(t, s.downloadConversationWorkspaceFile, conv.ID, "?path=victim.txt", 0)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "OUTSIDE-VICTIM") {
		t.Fatalf("download through a symlinked root = %d %q", rec.Code, rec.Body.String())
	}
	ctx := intercept.WithConvID(context.Background(), conv.ID)
	if _, err := s.publishConversationArtifact(ctx, rootPath, "victim.txt", ""); err == nil {
		t.Fatal("publish through a symlinked root succeeded")
	}
	if _, err := workspacePath(rootPath, "victim.txt"); err == nil {
		t.Fatal("workspacePath accepted a symlinked root")
	}
	rec = conversationRequest(s.cleanConversationWorkspace, http.MethodPost, conv.ID, "/workspace/clean", "")
	if rec.Code == http.StatusOK {
		t.Fatalf("cleanup through a symlinked root succeeded: %s", rec.Body.String())
	}
	if data, err := os.ReadFile(victim); err != nil || string(data) != "OUTSIDE-VICTIM" {
		t.Fatalf("cleanup deleted an outside victim: %q %v", data, err)
	}

	// A run must not redirect the agent's workspace through the symlinked root
	// either: it reports the workspace failure instead of writing outside.
	s.chatAgent = agent.NewChatAgent(retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return textReply("should not run")
	}}, "test", s.m.dir, nil, 10000)
	s.chatAgent.SetNonStreaming(func() bool { return true })
	runCtx, cancel := context.WithCancelCause(intercept.WithConvID(context.Background(), conv.ID))
	s.runConversationTurn(runCtx, cancel, conv, "go", s.convBusyKey(conv.ID))
	items, _, err := pg.ConvActivityList(conv.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range items {
		if it.IsError && strings.Contains(it.Summary, "workspace is unavailable") {
			found = true
		}
	}
	if !found {
		t.Fatalf("run through a symlinked root left no workspace error: %+v", items)
	}
}

// TestWorkspaceFileOpenResistsSymlinkSwap is the H2 regression: the file served
// must never be an outside target swapped in after a path check. The final open
// happens through the held root, so a raced swap returns the inside file or an
// escape error — never outside bytes.
func TestWorkspaceFileOpenResistsSymlinkSwap(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	rootPath := s.conversationWorkspaceDir(conv.ID)
	if err := os.MkdirAll(rootPath, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("OUTSIDE-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(rootPath, "race.txt")
	if err := os.WriteFile(target, []byte("inside-safe"), 0o644); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		link := filepath.Join(rootPath, ".race-link")
		file := filepath.Join(rootPath, ".race-file")
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				_ = os.Remove(link)
				_ = os.Symlink(secret, link)
				_ = os.Rename(link, target)
				continue
			}
			_ = os.Remove(file)
			_ = os.WriteFile(file, []byte("inside-safe"), 0o644)
			_ = os.Rename(file, target)
		}
	}()
	leaked := false
	for i := 0; i < 2000; i++ {
		rec := wsRequest(t, s.downloadConversationWorkspaceFile, conv.ID, "?path=race.txt", 0)
		if strings.Contains(rec.Body.String(), "OUTSIDE-SECRET") {
			leaked = true
			break
		}
	}
	close(stop)
	wg.Wait()
	if leaked {
		t.Fatal("workspace download served an outside file swapped in after the check")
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

// TestWorkspaceSymlinkPreviewUsesTargetName preserves the historical preview
// classification for a valid inside symlink: the target's extension decides how
// the bytes are served, not the link's name.
func TestWorkspaceSymlinkPreviewUsesTargetName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges")
	}
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	root := s.conversationWorkspaceDir(conv.ID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("# notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("notes.txt", filepath.Join(root, "alias.html")); err != nil {
		t.Fatal(err)
	}
	rec := wsRequest(t, s.previewConversationWorkspaceFile, conv.ID, "?path=alias.html", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("symlink preview = %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("symlink preview content type = %q, want the target's text/plain", ct)
	}
}

// TestArtifactCapAllowsSamePathRefresh is the L4 regression: at the cap, a
// re-publish of an existing path refreshes its card, while a genuinely new path
// is still rejected with the artifact-limit error.
func TestArtifactCapAllowsSamePathRefresh(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	root := s.conversationWorkspaceDir(conv.ID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxArtifactFiles-1; i++ {
		if _, err := pg.UpsertConversationArtifact(conv.ID, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("f%d.txt", i), 1, "text/plain", ""); err != nil {
			t.Fatalf("prefill %d: %v", i, err)
		}
	}
	publishTestArtifact(t, s, conv.ID, "refresh.txt", "v1", "one")
	if n, err := pg.CountConversationArtifacts(conv.ID); err != nil || n != maxArtifactFiles {
		t.Fatalf("count at cap = %d (%v)", n, err)
	}
	publishTestArtifact(t, s, conv.ID, "refresh.txt", "version two", "two")
	if n, err := pg.CountConversationArtifacts(conv.ID); err != nil || n != maxArtifactFiles {
		t.Fatalf("count after refresh = %d (%v)", n, err)
	}
	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := intercept.WithConvID(context.Background(), conv.ID)
	if _, err := s.publishConversationArtifact(ctx, root, "new.txt", ""); err == nil || !strings.Contains(err.Error(), "artifact limit") {
		t.Fatalf("new path at cap = %v", err)
	}
}

// TestArtifactCapConcurrentPublishers proves the count/new-path/upsert check is
// atomic: concurrent publishers may only consume the free slots.
func TestArtifactCapConcurrentPublishers(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	root := s.conversationWorkspaceDir(conv.ID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	const free = 5
	for i := 0; i < maxArtifactFiles-free; i++ {
		if _, err := pg.UpsertConversationArtifact(conv.ID, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("f%d.txt", i), 1, "text/plain", ""); err != nil {
			t.Fatalf("prefill %d: %v", i, err)
		}
	}
	const publishers = 10
	ctx := intercept.WithConvID(context.Background(), conv.ID)
	var wg sync.WaitGroup
	var accepted, limited atomic.Int32
	failures := make([]error, publishers)
	for i := 0; i < publishers; i++ {
		rel := fmt.Sprintf("new-%d.txt", i)
		if err := os.WriteFile(filepath.Join(root, rel), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(i int, rel string) {
			defer wg.Done()
			if _, err := s.publishConversationArtifact(ctx, root, rel, ""); err != nil {
				if strings.Contains(err.Error(), "artifact limit") {
					limited.Add(1)
				} else {
					failures[i] = err
				}
				return
			}
			accepted.Add(1)
		}(i, rel)
	}
	wg.Wait()
	for i, err := range failures {
		if err != nil {
			t.Fatalf("publisher %d: %v", i, err)
		}
	}
	if got := accepted.Load(); got != free {
		t.Fatalf("accepted = %d, want %d", got, free)
	}
	if got := limited.Load(); got != publishers-free {
		t.Fatalf("limited = %d, want %d", got, publishers-free)
	}
	if n, err := pg.CountConversationArtifacts(conv.ID); err != nil || n != maxArtifactFiles {
		t.Fatalf("count = %d (%v), want %d", n, err, maxArtifactFiles)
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
	if rootHandle, err := s.openConversationWorkspace(conv.ID, false); err != nil || !workspaceFileExists(rootHandle, "report.html") {
		t.Fatal("busy rejection still deleted files")
	} else {
		rootHandle.Close()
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

// TestWorkspaceSubdirectorySymlinksResolveAgainstTheRoot is the H3 regression: a
// relative ../ link keeps its target's classification (so an .html link to a .bin
// payload cannot be served as HTML), and an absolute link that points elsewhere in
// the workspace resolves from the workspace root, not the link's own directory.
func TestWorkspaceSubdirectorySymlinksResolveAgainstTheRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges")
	}
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	root := s.conversationWorkspaceDir(conv.ID)
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "payload.bin"), []byte{0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "report.html"), []byte("<h1>report</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../payload.bin", filepath.Join(root, "sub", "alias.html")); err != nil {
		t.Fatal(err)
	}
	absolute := filepath.Join(root, "report.html")
	if real, err := filepath.EvalSymlinks(root); err == nil {
		absolute = filepath.Join(real, "report.html")
	}
	if err := os.Symlink(absolute, filepath.Join(root, "sub", "link")); err != nil {
		t.Fatal(err)
	}

	rec := wsRequest(t, s.previewConversationWorkspaceFile, conv.ID, "?path=sub/alias.html", 0)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("relative ../ link preview = %d %s, want 415 for its download-only target", rec.Code, rec.Body.String())
	}
	rec = wsRequest(t, s.downloadConversationWorkspaceFile, conv.ID, "?path=sub/alias.html", 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("relative ../ link download = %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("relative ../ link download content type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "payload.bin") {
		t.Fatalf("download disposition = %q, want the resolved target name", cd)
	}
	rec = wsRequest(t, s.previewConversationWorkspaceFile, conv.ID, "?path=sub/link", 0)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("absolute subdirectory link preview = %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "report") {
		t.Fatalf("absolute subdirectory link served the wrong file: %q", body)
	}
}
