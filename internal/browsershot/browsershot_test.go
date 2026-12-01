package browsershot

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// pngBytes is a 1x1 transparent PNG used as the fake page capture.
var pngBytes = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89, 0x00, 0x00, 0x00,
	0x0a, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49,
	0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
}

// pageSocket answers one Page.captureScreenshot request with pngBytes.
func pageSocket(upgrader websocket.Upgrader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var req struct {
			ID int `json:"id"`
		}
		if err := conn.ReadJSON(&req); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"id":     req.ID,
			"result": map[string]any{"data": base64.StdEncoding.EncodeToString(pngBytes)},
		})
	}
}

// fakeCDP serves /json/list plus one page debugger socket that answers
// Page.captureScreenshot with pngBytes.
func fakeCDP(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/7"
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "7", "type": "page", "url": "https://example.test/login", "webSocketDebuggerUrl": wsURL},
			{"id": "8", "type": "service_worker", "url": "", "webSocketDebuggerUrl": wsURL + "-worker"},
			{"id": "0", "type": "page", "url": "about:blank", "webSocketDebuggerUrl": wsURL + "-blank"},
		})
	})
	mux.HandleFunc("/devtools/page/7", pageSocket(upgrader))
	t.Cleanup(srv.Close)
	return srv
}

func TestCaptureWritesShotUnderRunDir(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "tasks", "9", "i4")
	srv := fakeCDP(t)

	shot, ok := Capture(Config{Base: base, Dir: dir, Endpoint: srv.URL}, "mcp__browser__browser_navigate")
	if !ok {
		t.Fatal("capture reported failure against a healthy fake CDP endpoint")
	}
	if !strings.HasPrefix(shot.Path, "tasks/9/i4/browser-") || !strings.HasSuffix(shot.Path, ".png") {
		t.Fatalf("unexpected shot path %q", shot.Path)
	}
	if shot.URL != "https://example.test/login" {
		t.Fatalf("captured page URL %q, want the real page target", shot.URL)
	}
	if shot.Tool != "mcp__browser__browser_navigate" {
		t.Fatalf("tool %q not carried on the shot", shot.Tool)
	}
	raw, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(shot.Path)))
	if err != nil {
		t.Fatalf("shot file missing: %v", err)
	}
	if string(raw) != string(pngBytes) {
		t.Fatalf("shot bytes %d do not match the captured page", len(raw))
	}
}

func TestCaptureSkipsWhenCDPUnreachable(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "tasks", "9", "i4")

	if _, ok := Capture(Config{Base: base, Dir: dir, Endpoint: "http://127.0.0.1:1"}, "mcp__browser__browser_click"); ok {
		t.Fatal("capture claimed success against a closed endpoint")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("unreachable capture left a run dir behind: %v", err)
	}
}

func TestCaptureSkipsWhenCDPClosesSocket(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "tasks", "9", "i4")
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/page"
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "7", "type": "page", "url": "https://example.test/", "webSocketDebuggerUrl": wsURL},
		})
	})
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close() // close before answering the capture request
	})

	if _, ok := Capture(Config{Base: base, Dir: dir, Endpoint: srv.URL}, "mcp__browser__browser_navigate"); ok {
		t.Fatal("capture claimed success after the page socket closed")
	}
}

// TestCaptureUsesNewestPageWhenBlank covers a browser that just opened a blank
// tab: the newest target wins even though an older page has a real URL.
func TestCaptureUsesNewestPageWhenBlank(t *testing.T) {
	base := t.TempDir()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "9", "type": "page", "url": "about:blank", "webSocketDebuggerUrl": wsBase + "/devtools/page/9"},
			{"id": "7", "type": "page", "url": "https://example.test/older", "webSocketDebuggerUrl": wsBase + "/devtools/page/7"},
		})
	})
	mux.HandleFunc("/devtools/page/9", pageSocket(upgrader))

	shot, ok := Capture(Config{Base: base, Dir: filepath.Join(base, "sessions", "conv-1"), Endpoint: srv.URL}, "mcp__browser__browser_navigate")
	if !ok {
		t.Fatal("capture failed on the newest blank page")
	}
	if shot.URL != "about:blank" {
		t.Fatalf("captured %q instead of the most recently active page %q", shot.URL, "about:blank")
	}
	if _, err := os.Stat(filepath.Join(base, filepath.FromSlash(shot.Path))); err != nil {
		t.Fatalf("blank page shot missing: %v", err)
	}
}
