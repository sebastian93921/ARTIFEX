package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sebastianmkk/artifex/db"
)

// previewTicketServer builds a full server behind the real HTTP mux so route
// registration, requireAuth and the preview handlers are all exercised.
func previewTicketServer(t *testing.T) (*Server, http.Handler, *db.DB) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	s := New(context.Background(), m, t.TempDir(), t.TempDir(), t.TempDir())
	t.Cleanup(func() {
		s.Close()
		_ = m.Close()
	})
	return s, s.Handler(), m.pg
}

// previewHTTP issues a request against the real handler. An empty token means the
// request carries no session credential at all — the sandboxed-frame situation.
func previewHTTP(h http.Handler, method, target, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func mintPreviewTicket(t *testing.T, h http.Handler, token, target string) string {
	t.Helper()
	rec := previewHTTP(h, http.MethodPost, target, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("mint %s: %d %s", target, rec.Code, rec.Body.String())
	}
	var out struct {
		PreviewURL string `json:"preview_url"`
		ExpiresIn  int    `json:"expires_in"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("mint %s: bad json: %v", target, err)
	}
	if out.PreviewURL == "" {
		t.Fatalf("mint %s returned no preview_url", target)
	}
	if out.ExpiresIn <= 0 {
		t.Fatalf("mint %s expires_in = %d", target, out.ExpiresIn)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("mint %s cache-control = %q", target, rec.Header().Get("Cache-Control"))
	}
	return out.PreviewURL
}

func artifactIDFor(t *testing.T, pg *db.DB, convID int64, name string) int64 {
	t.Helper()
	arts, err := pg.ListConversationArtifacts(convID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range arts {
		if a.Name == name {
			return a.ID
		}
	}
	t.Fatalf("artifact %q not registered", name)
	return 0
}

func previewTicketFromURL(t *testing.T, previewURL string) string {
	t.Helper()
	const marker = "preview_ticket="
	at := strings.Index(previewURL, marker)
	if at < 0 {
		t.Fatalf("preview_url %q has no ticket", previewURL)
	}
	return previewURL[at+len(marker):]
}

func convPath(id int64, rest string) string {
	return "/api/conversations/" + strconv.FormatInt(id, 10) + rest
}

// TestPreviewTicketServesSandboxedFrames is the P1 regression: a frame request
// with no cookie and no Authorization header must render the preview after the
// authorised page exchanges its session for a scoped ticket.
func TestPreviewTicketServesSandboxedFrames(t *testing.T) {
	s, h, pg := previewTicketServer(t)
	conv := createTestConversation(t, pg)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	publishTestArtifact(t, s, conv.ID, "report.html", "<!doctype html><html><body><h1>Ticket preview</h1></body></html>", "Report")
	aid := artifactIDFor(t, pg, conv.ID, "report.html")

	artifactPath := convPath(conv.ID, "/artifacts/"+strconv.FormatInt(aid, 10)+"/preview")
	previewURL := mintPreviewTicket(t, h, tok, artifactPath+"-ticket")
	if !strings.HasPrefix(previewURL, artifactPath+"?") {
		t.Fatalf("preview_url = %q, want relative %q with a ticket", previewURL, artifactPath)
	}
	if strings.Contains(previewURL, tok) {
		t.Fatal("preview_url leaked the session JWT")
	}

	rec := previewHTTP(h, http.MethodGet, previewURL, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sandboxed artifact preview: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Ticket preview") {
		t.Fatal("preview body missing")
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("preview CSP weakened: %q", rec.Header().Get("Content-Security-Policy"))
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("preview cache-control = %q", rec.Header().Get("Cache-Control"))
	}

	// Raw workspace files use the same mechanism.
	if err := os.WriteFile(filepath.Join(s.conversationWorkspaceDir(conv.ID), "page.html"), []byte("<h1>WS ticket</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	wsURL := mintPreviewTicket(t, h, tok, convPath(conv.ID, "/workspace/preview-ticket?path=page.html"))
	rec = previewHTTP(h, http.MethodGet, wsURL, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "WS ticket") {
		t.Fatalf("sandboxed workspace preview: %d %s", rec.Code, rec.Body.String())
	}

	// Nested names and spaces must survive the ticket round trip.
	if err := os.MkdirAll(filepath.Join(s.conversationWorkspaceDir(conv.ID), "reports"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.conversationWorkspaceDir(conv.ID), "reports", "inner report.html"), []byte("<h1>Nested ticket</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	nestedURL := mintPreviewTicket(t, h, tok,
		convPath(conv.ID, "/workspace/preview-ticket?path="+url.QueryEscape("reports/inner report.html")))
	rec = previewHTTP(h, http.MethodGet, nestedURL, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Nested ticket") {
		t.Fatalf("nested workspace preview: %d %s", rec.Code, rec.Body.String())
	}

	// The pre-existing Authorization-header flow is unchanged.
	rec = previewHTTP(h, http.MethodGet, artifactPath, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("bearer preview: %d %s", rec.Code, rec.Body.String())
	}
}

// TestPreviewTicketIsScopedToRouteAndResource proves a ticket cannot reach the
// mint endpoint, downloads, another artifact, another conversation, another
// method, or a different workspace path.
func TestPreviewTicketIsScopedToRouteAndResource(t *testing.T) {
	s, h, pg := previewTicketServer(t)
	owner := createTestConversation(t, pg)
	other := createTestConversation(t, pg)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	publishTestArtifact(t, s, owner.ID, "report.html", "<h1>owner</h1>", "")
	publishTestArtifact(t, s, owner.ID, "notes.html", "<h1>notes</h1>", "")
	publishTestArtifact(t, s, other.ID, "other.html", "<h1>other</h1>", "")
	ownerAid := artifactIDFor(t, pg, owner.ID, "report.html")
	notesAid := artifactIDFor(t, pg, owner.ID, "notes.html")
	otherAid := artifactIDFor(t, pg, other.ID, "other.html")
	for _, name := range []string{"page.html", "secret.html"} {
		if err := os.WriteFile(filepath.Join(s.conversationWorkspaceDir(owner.ID), name), []byte("<h1>"+name+"</h1>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	artifactURL := mintPreviewTicket(t, h, tok,
		convPath(owner.ID, "/artifacts/"+strconv.FormatInt(ownerAid, 10)+"/preview-ticket"))
	workspaceURL := mintPreviewTicket(t, h, tok, convPath(owner.ID, "/workspace/preview-ticket?path=page.html"))
	artTicket := previewTicketFromURL(t, artifactURL)
	wsTicket := previewTicketFromURL(t, workspaceURL)

	cases := []struct {
		name   string
		method string
		target string
	}{
		{"other artifact same conversation", http.MethodGet,
			convPath(owner.ID, "/artifacts/"+strconv.FormatInt(notesAid, 10)+"/preview") + "?preview_ticket=" + artTicket},
		{"same artifact other conversation", http.MethodGet,
			convPath(other.ID, "/artifacts/"+strconv.FormatInt(otherAid, 10)+"/preview") + "?preview_ticket=" + artTicket},
		{"download route", http.MethodGet,
			convPath(owner.ID, "/artifacts/"+strconv.FormatInt(ownerAid, 10)+"/download") + "?preview_ticket=" + artTicket},
		{"artifact ticket on workspace route", http.MethodGet,
			convPath(owner.ID, "/workspace/preview") + "?path=page.html&preview_ticket=" + artTicket},
		{"workspace ticket on artifact route", http.MethodGet,
			convPath(owner.ID, "/artifacts/"+strconv.FormatInt(ownerAid, 10)+"/preview") + "?preview_ticket=" + wsTicket},
		{"workspace ticket other path", http.MethodGet,
			convPath(owner.ID, "/workspace/preview") + "?path=secret.html&preview_ticket=" + wsTicket},
		{"wrong method", http.MethodPost,
			convPath(owner.ID, "/artifacts/"+strconv.FormatInt(ownerAid, 10)+"/preview") + "?preview_ticket=" + artTicket},
		{"ticket on mint endpoint", http.MethodPost,
			convPath(owner.ID, "/artifacts/"+strconv.FormatInt(ownerAid, 10)+"/preview-ticket") + "?preview_ticket=" + artTicket},
		{"ticket on list route", http.MethodGet,
			convPath(owner.ID, "/artifacts") + "?preview_ticket=" + artTicket},
		{"empty ticket", http.MethodGet,
			convPath(owner.ID, "/artifacts/"+strconv.FormatInt(ownerAid, 10)+"/preview") + "?preview_ticket="},
		{"tampered ticket", http.MethodGet,
			convPath(owner.ID, "/artifacts/"+strconv.FormatInt(ownerAid, 10)+"/preview") + "?preview_ticket=" + tamperTicket(artTicket)},
		{"session jwt as ticket", http.MethodGet,
			convPath(owner.ID, "/artifacts/"+strconv.FormatInt(ownerAid, 10)+"/preview") + "?preview_ticket=" + tok},
		{"garbage ticket", http.MethodGet,
			convPath(owner.ID, "/artifacts/"+strconv.FormatInt(ownerAid, 10)+"/preview") + "?preview_ticket=not-a-ticket"},
	}
	for _, tc := range cases {
		rec := previewHTTP(h, tc.method, tc.target, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401 (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Positive controls: each ticket still serves exactly what it was minted for.
	if rec := previewHTTP(h, http.MethodGet, artifactURL, ""); rec.Code != http.StatusOK {
		t.Fatalf("owner artifact with ticket: %d", rec.Code)
	}
	if rec := previewHTTP(h, http.MethodGet, workspaceURL, ""); rec.Code != http.StatusOK {
		t.Fatalf("owner workspace with ticket: %d", rec.Code)
	}
	// A ticket is not a session: presenting it as a bearer token must not work.
	if rec := previewHTTP(h, http.MethodGet, convPath(owner.ID, "/artifacts"), artTicket); rec.Code != http.StatusUnauthorized {
		t.Fatalf("ticket as bearer token: %d", rec.Code)
	}
}

// TestPreviewTicketMintRequiresSessionAndRealResource keeps minting behind normal
// authentication and refuses paths the preview endpoint could not serve anyway.
func TestPreviewTicketMintRequiresSessionAndRealResource(t *testing.T) {
	s, h, pg := previewTicketServer(t)
	conv := createTestConversation(t, pg)
	other := createTestConversation(t, pg)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	publishTestArtifact(t, s, conv.ID, "report.html", "<h1>r</h1>", "")
	publishTestArtifact(t, s, other.ID, "other.html", "<h1>o</h1>", "")
	publishTestArtifact(t, s, conv.ID, "payload.bin", "binary", "")
	aid := artifactIDFor(t, pg, conv.ID, "report.html")
	otherAid := artifactIDFor(t, pg, other.ID, "other.html")

	if rec := previewHTTP(h, http.MethodPost, convPath(conv.ID, "/artifacts/"+strconv.FormatInt(aid, 10)+"/preview-ticket"), ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated mint: %d", rec.Code)
	}
	if rec := previewHTTP(h, http.MethodPost, convPath(conv.ID, "/artifacts/"+strconv.FormatInt(otherAid, 10)+"/preview-ticket"), tok); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-conversation mint: %d", rec.Code)
	}
	if rec := previewHTTP(h, http.MethodPost, convPath(conv.ID, "/workspace/preview-ticket?path=missing.html"), tok); rec.Code != http.StatusNotFound {
		t.Fatalf("missing file mint: %d", rec.Code)
	}
	if rec := previewHTTP(h, http.MethodPost, convPath(conv.ID, "/workspace/preview-ticket?path=..%2Fsecret.html"), tok); rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal mint: %d", rec.Code)
	}
	if rec := previewHTTP(h, http.MethodPost, convPath(conv.ID, "/workspace/preview-ticket?path=payload.bin"), tok); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("download-only mint: %d", rec.Code)
	}
	if rec := previewHTTP(h, http.MethodPost, convPath(conv.ID, "/artifacts/"+strconv.FormatInt(artifactIDFor(t, pg, conv.ID, "payload.bin"), 10)+"/preview-ticket"), tok); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("download-only artifact mint: %d", rec.Code)
	}
}

// TestPreviewTicketRejectsExpiredAndForeignSignature covers the remaining
// fail-closed cases: expiry, a key mismatch and malformed payloads.
func TestPreviewTicketRejectsExpiredAndForeignSignature(t *testing.T) {
	s, h, pg := previewTicketServer(t)
	conv := createTestConversation(t, pg)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	publishTestArtifact(t, s, conv.ID, "report.html", "<h1>r</h1>", "")
	aid := artifactIDFor(t, pg, conv.ID, "report.html")
	path := convPath(conv.ID, "/artifacts/"+strconv.FormatInt(aid, 10)+"/preview")
	resource := artifactPreviewResource(aid)

	expired, err := s.signPreviewTicket(http.MethodGet, path, resource, time.Now().Add(-3*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if rec := previewHTTP(h, http.MethodGet, path+"?preview_ticket="+expired, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired ticket: %d", rec.Code)
	}

	origKey := s.jwtKey
	s.jwtKey = []byte("a-different-signing-key-32-bytes!!")
	foreign, err := s.signPreviewTicket(http.MethodGet, path, resource, time.Now(), time.Minute)
	s.jwtKey = origKey
	if err != nil {
		t.Fatal(err)
	}
	if rec := previewHTTP(h, http.MethodGet, path+"?preview_ticket="+foreign, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("foreign-key ticket: %d", rec.Code)
	}

	for _, bad := range []string{"a.b", "....", "eyJ2IjoxfQ", "eyJ2IjoxfQ."} {
		if rec := previewHTTP(h, http.MethodGet, path+"?preview_ticket="+bad, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("malformed ticket %q: %d", bad, rec.Code)
		}
	}

	// A fresh ticket minted through the public endpoint still works.
	fresh := mintPreviewTicket(t, h, tok, convPath(conv.ID, "/artifacts/"+strconv.FormatInt(aid, 10)+"/preview-ticket"))
	if rec := previewHTTP(h, http.MethodGet, fresh, ""); rec.Code != http.StatusOK {
		t.Fatalf("fresh ticket: %d", rec.Code)
	}
}

func tamperTicket(ticket string) string {
	b := []byte(ticket)
	last := len(b) - 1
	if b[last] == 'A' {
		b[last] = 'B'
	} else {
		b[last] = 'A'
	}
	return string(b)
}

// TestPreviewTicketMintFollowsWorkspaceSymlinks is the M4 regression: minting
// resolves through the pinned workspace root exactly like the serving path, so a
// symlinked conversation root is a 400 and a link to a download-only target is a
// 415 instead of a ticket.
func TestPreviewTicketMintFollowsWorkspaceSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges")
	}
	s, h, pg := previewTicketServer(t)
	conv := createTestConversation(t, pg)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	root := s.conversationWorkspaceDir(conv.ID)
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "payload.bin"), []byte{0x00, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../payload.bin", filepath.Join(root, "sub", "fake.html")); err != nil {
		t.Fatal(err)
	}
	if rec := previewHTTP(h, http.MethodPost, convPath(conv.ID, "/workspace/preview-ticket?path=sub/fake.html"), tok); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("symlinked download-only mint = %d %s", rec.Code, rec.Body.String())
	}

	linked := createTestConversation(t, pg)
	linkedRoot := s.conversationWorkspaceDir(linked.ID)
	realRoot := linkedRoot + "-real"
	if err := os.MkdirAll(filepath.Dir(linkedRoot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(realRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "report.html"), []byte("<h1>r</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, linkedRoot); err != nil {
		t.Fatal(err)
	}
	if rec := previewHTTP(h, http.MethodPost, convPath(linked.ID, "/workspace/preview-ticket?path=report.html"), tok); rec.Code != http.StatusBadRequest {
		t.Fatalf("symlinked workspace root mint = %d %s", rec.Code, rec.Body.String())
	}
}
