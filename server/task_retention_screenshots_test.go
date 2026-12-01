package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTaskLifecycleCoversBrowserScreenshots proves the retention archive and the
// delete path carry the per-call browser screenshots: both move the whole task
// workspace, so tasks/<id>/i<n>/browser-*.png follows the task out of data/.
func TestTaskLifecycleCoversBrowserScreenshots(t *testing.T) {
	dataDir := t.TempDir()
	taskID := "42"
	shot := filepath.Join(dataDir, "tasks", taskID, "i7", "browser-1.png")
	if err := os.MkdirAll(filepath.Dir(shot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shot, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}

	stage, err := stageTaskArchiveFiles(dataDir, 9, taskID, 12)
	if err != nil {
		t.Fatalf("archive staging failed: %v", err)
	}
	archived := filepath.Join(stage.payload, "files", "tasks", taskID, "i7", "browser-1.png")
	if _, err := os.Stat(shot); !os.IsNotExist(err) {
		t.Fatalf("archive left the screenshot in the task workspace: %v", err)
	}
	if _, err := os.Stat(archived); err != nil {
		t.Fatalf("archive payload is missing the screenshot: %v", err)
	}
	if err := stage.rollback(); err != nil {
		t.Fatalf("archive rollback failed: %v", err)
	}
	if _, err := os.Stat(shot); err != nil {
		t.Fatalf("rollback did not restore the screenshot: %v", err)
	}

	del, err := stageTaskFiles(dataDir, taskID, 12)
	if err != nil {
		t.Fatalf("delete staging failed: %v", err)
	}
	if !del.deleted {
		t.Fatal("delete staging reported nothing removed")
	}
	if err := del.commit(); err != nil {
		t.Fatalf("delete commit failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "tasks", taskID)); !os.IsNotExist(err) {
		t.Fatalf("deleted task workspace still holds screenshots: %v", err)
	}
}

// TestWorkspaceDownloadServesShotInline keeps the console thumbnail loadable: the
// screenshot request must not be forced into a download disposition.
func TestWorkspaceDownloadServesShotInline(t *testing.T) {
	dataDir := t.TempDir()
	shot := filepath.Join(dataDir, "tasks", "42", "i7", "browser-1.png")
	if err := os.MkdirAll(filepath.Dir(shot), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shot, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{m: &Manager{dir: dataDir}}
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"?path=tasks/42/i7/browser-1.png", "attachment"},
		{"?inline=1&path=tasks/42/i7/browser-1.png", ""},
	} {
		rec := httptest.NewRecorder()
		s.wsDownload(rec, httptest.NewRequest(http.MethodGet, "/api/workspace/download"+tc.query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", tc.query, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Disposition"); !strings.Contains(got, tc.want) {
			t.Fatalf("%s: Content-Disposition %q, want %q", tc.query, got, tc.want)
		}
	}
}
