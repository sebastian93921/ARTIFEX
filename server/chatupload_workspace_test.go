package server

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

// postSessionUpload sends one multipart file to the chat upload handler and
// returns the recorder. scope is explicit so the same helper covers task and
// staging lanes in future assertions.
func postSessionUpload(t *testing.T, s *Server, scope, id, filename, body string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost,
		"/api/chat/upload?scope="+url.QueryEscape(scope)+"&id="+url.QueryEscape(id), &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	s.chatUpload(rec, req)
	return rec
}

func decodeChatAttachments(t *testing.T, rec *httptest.ResponseRecorder) []chatAttachment {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("upload = %d %s; want 200", rec.Code, rec.Body.String())
	}
	var out struct {
		Attachments []chatAttachment `json:"attachments"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Attachments
}

func mustReadFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(data) != want {
		t.Fatalf("%s = %q; want %q", path, data, want)
	}
}

// TestChatUploadSessionRejectsSymlinkedWorkspace is the H1/H2 regression for
// scope=session uploads: neither a symlinked uploads directory nor a symlinked
// conversation root may redirect the write outside the workspace, and a
// pre-existing outside file must never be truncated.
func TestChatUploadSessionRejectsSymlinkedWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on windows")
	}
	s, pg := conversationTestServer(t)

	t.Run("symlinked uploads directory", func(t *testing.T) {
		conv := createTestConversation(t, pg)
		workspace := s.conversationWorkspaceDir(conv.ID)
		if err := os.MkdirAll(workspace, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		victim := filepath.Join(outside, "victim.txt")
		if err := os.WriteFile(victim, []byte("OUTSIDE-VICTIM"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(workspace, "uploads")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(filepath.Join(workspace, "uploads")) })

		rec := postSessionUpload(t, s, "session", s.convBusyKey(conv.ID), "victim.txt", "OVERWRITE")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("upload through a symlinked uploads dir = %d %s; want 400", rec.Code, rec.Body.String())
		}
		mustReadFile(t, victim, "OUTSIDE-VICTIM")
		if ents, err := os.ReadDir(outside); err != nil {
			t.Fatal(err)
		} else if len(ents) != 1 || ents[0].Name() != "victim.txt" {
			t.Fatalf("upload wrote outside the workspace: %v", ents)
		}
	})

	t.Run("symlinked conversation root", func(t *testing.T) {
		conv := createTestConversation(t, pg)
		workspace := s.conversationWorkspaceDir(conv.ID)
		if err := os.RemoveAll(workspace); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(workspace), 0o755); err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		if err := os.Symlink(outside, workspace); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(workspace) })

		rec := postSessionUpload(t, s, "session", s.convBusyKey(conv.ID), "escaped.txt", "ESCAPED")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("upload through a symlinked root = %d %s; want 400", rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(filepath.Join(outside, "uploads", "escaped.txt")); !os.IsNotExist(err) {
			t.Fatalf("upload wrote through a symlinked root: %v", err)
		}
	})
}

// TestChatUploadSessionConflictsWithActiveAdmission proves an upload holds the
// same per-conversation admission as runs and cleanup: while either is active
// it must return 409 and leave every existing workspace file byte-identical.
func TestChatUploadSessionConflictsWithActiveAdmission(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	busyKey := s.convBusyKey(conv.ID)
	uploads := filepath.Join(s.conversationWorkspaceDir(conv.ID), "uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(uploads, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("SENTINEL"), 0o644); err != nil {
		t.Fatal(err)
	}
	late := filepath.Join(uploads, "late.txt")

	if !s.beginConversationCleaning(busyKey) {
		t.Fatal("cleanup admission failed on an idle conversation")
	}
	rec := postSessionUpload(t, s, "session", busyKey, "late.txt", "LATE")
	if rec.Code != http.StatusConflict {
		t.Fatalf("upload during cleanup = %d %s; want 409", rec.Code, rec.Body.String())
	}
	mustReadFile(t, sentinel, "SENTINEL")
	if _, err := os.Stat(late); !os.IsNotExist(err) {
		t.Fatalf("upload during cleanup created %s: %v", late, err)
	}
	s.endConversationCleaning(busyKey)

	// A run holds the same key, so an upload must also stay out of its way.
	s.chatMu.Lock()
	s.chatBusy[busyKey] = true
	s.chatMu.Unlock()
	rec = postSessionUpload(t, s, "session", busyKey, "late.txt", "LATE")
	if rec.Code != http.StatusConflict {
		t.Fatalf("upload during a run = %d %s; want 409", rec.Code, rec.Body.String())
	}
	mustReadFile(t, sentinel, "SENTINEL")
	if _, err := os.Stat(late); !os.IsNotExist(err) {
		t.Fatalf("upload during a run created %s: %v", late, err)
	}
	s.chatMu.Lock()
	delete(s.chatBusy, busyKey)
	s.chatMu.Unlock()

	atts := decodeChatAttachments(t, postSessionUpload(t, s, "session", busyKey, "late.txt", "AFTER"))
	if len(atts) != 1 {
		t.Fatalf("attachments = %+v; want one", atts)
	}
	if want := filepath.Join(uploads, "late.txt"); atts[0].Abs != want {
		t.Fatalf("abs = %q; want %q", atts[0].Abs, want)
	}
	if atts[0].Path != "uploads/late.txt" || atts[0].Name != "late.txt" || atts[0].Size != int64(len("AFTER")) {
		t.Fatalf("attachment = %+v", atts[0])
	}
	mustReadFile(t, late, "AFTER")
	mustReadFile(t, sentinel, "SENTINEL")
}

// TestChatUploadSessionMapsParticipantToOwnerWorkspace covers the M2 mapping for
// uploads: a participant session (conv-<id>-p-<agent>) lands in the owning
// conversation's shared workspace, and malformed ids are rejected without
// creating any directory.
func TestChatUploadSessionMapsParticipantToOwnerWorkspace(t *testing.T) {
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	owner := strconv.FormatInt(conv.ID, 10)
	participant := s.convBusyKey(conv.ID) + "-p-retester"

	atts := decodeChatAttachments(t, postSessionUpload(t, s, "session", participant, "shared.txt", "SHARED"))
	if len(atts) != 1 {
		t.Fatalf("attachments = %+v; want one", atts)
	}
	want := filepath.Join(s.conversationWorkspaceDir(conv.ID), "uploads", "shared.txt")
	if atts[0].Abs != want {
		t.Fatalf("abs = %q; want owning workspace path %q", atts[0].Abs, want)
	}
	mustReadFile(t, want, "SHARED")
	if _, err := os.Stat(filepath.Join(s.m.dir, "sessions", participant)); !os.IsNotExist(err) {
		t.Fatalf("participant upload created a per-participant directory: %v", err)
	}

	for _, bad := range []string{
		"conv-abc",
		"conv-0",
		"conv-" + owner + "-p-Bad",
		"conv-" + owner + "-p-",
		"conv-" + owner + "-p-retester-extra",
		"session-" + owner,
		"../" + owner,
	} {
		rec := postSessionUpload(t, s, "session", bad, "bad.txt", "BAD")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("upload id %q = %d %s; want 400", bad, rec.Code, rec.Body.String())
		}
	}
	if _, err := os.Stat(filepath.Join(s.m.dir, "sessions", "conv-12345-p-Bad")); !os.IsNotExist(err) {
		t.Fatalf("invalid id created a directory: %v", err)
	}
}

// TestChatUploadSessionNeverClobbersExistingNames keeps the duplicate-name
// contract while creating through the pinned root: a repeated upload gets a
// numbered name, and a symlink planted under the next candidate name is never
// followed or overwritten.
func TestChatUploadSessionNeverClobbersExistingNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on windows")
	}
	s, pg := conversationTestServer(t)
	conv := createTestConversation(t, pg)
	busyKey := s.convBusyKey(conv.ID)
	uploads := filepath.Join(s.conversationWorkspaceDir(conv.ID), "uploads")

	first := decodeChatAttachments(t, postSessionUpload(t, s, "session", busyKey, "report.txt", "FIRST"))
	if len(first) != 1 || first[0].Name != "report.txt" {
		t.Fatalf("first upload = %+v", first)
	}
	second := decodeChatAttachments(t, postSessionUpload(t, s, "session", busyKey, "report.txt", "SECOND"))
	if len(second) != 1 || second[0].Name != "report-1.txt" {
		t.Fatalf("duplicate upload = %+v; want report-1.txt", second)
	}
	mustReadFile(t, filepath.Join(uploads, "report.txt"), "FIRST")
	mustReadFile(t, filepath.Join(uploads, "report-1.txt"), "SECOND")

	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("OUTSIDE-VICTIM"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(uploads, "planted.txt")); err != nil {
		t.Fatal(err)
	}
	atts := decodeChatAttachments(t, postSessionUpload(t, s, "session", busyKey, "planted.txt", "PLANTED"))
	if len(atts) != 1 || atts[0].Name != "planted-1.txt" {
		t.Fatalf("upload over a planted symlink = %+v; want planted-1.txt", atts)
	}
	mustReadFile(t, victim, "OUTSIDE-VICTIM")
	mustReadFile(t, filepath.Join(uploads, "planted-1.txt"), "PLANTED")
}
