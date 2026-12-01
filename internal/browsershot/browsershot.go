// Package browsershot captures a screenshot of the active page from a Chromium
// DevTools endpoint. Capture is best-effort: an unreachable endpoint or a failed
// capture reports false instead of an error so it can never fail an agent run.
package browsershot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// DefaultEndpoint is the stealth sidecar's loopback CDP address.
const DefaultEndpoint = "http://127.0.0.1:9222"

const (
	listTimeout    = 1500 * time.Millisecond
	captureTimeout = 3 * time.Second
)

// Shot describes one captured page image stored under a run directory.
type Shot struct {
	Path string `json:"path"`           // data-dir-relative, slash-separated
	URL  string `json:"url,omitempty"`  // page URL at capture time
	Tool string `json:"tool,omitempty"` // browser tool that triggered the capture
	At   int64  `json:"at,omitempty"`   // unix milliseconds
}

// Config selects where the PNG lands and which CDP endpoint to use.
type Config struct {
	Base     string // data dir the returned Path stays relative to
	Dir      string // run dir receiving the PNG
	Endpoint string // empty uses DefaultEndpoint
}

type target struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// Capture screenshots the most recently active page and writes it under cfg.Dir.
// It returns false when CDP is unreachable or the page cannot be captured.
func Capture(cfg Config, tool string) (Shot, bool) {
	if cfg.Dir == "" {
		return Shot{}, false
	}
	endpoint := strings.TrimRight(cfg.Endpoint, "/")
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	ctx, cancel := context.WithTimeout(context.Background(), captureTimeout)
	defer cancel()
	wsURL, pageURL, ok := activePage(ctx, endpoint)
	if !ok {
		return Shot{}, false
	}
	data, ok := screenshot(ctx, wsURL)
	if !ok {
		return Shot{}, false
	}
	path, ok := write(cfg, data)
	if !ok {
		return Shot{}, false
	}
	return Shot{Path: path, URL: pageURL, Tool: tool, At: time.Now().UnixMilli()}, true
}

// activePage lists the endpoint's page targets and returns the first real page's
// debugger socket; about:blank tabs are skipped because they trail the browser
// driver's own startup page.
func activePage(ctx context.Context, endpoint string) (wsURL, pageURL string, ok bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/json/list", nil)
	if err != nil {
		return "", "", false
	}
	resp, err := (&http.Client{Timeout: listTimeout}).Do(req)
	if err != nil {
		return "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", false
	}
	var targets []target
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		return "", "", false
	}
	for _, tgt := range targets {
		if tgt.Type != "page" || tgt.WebSocketDebuggerURL == "" {
			continue
		}
		if tgt.URL == "" || tgt.URL == "about:blank" {
			continue
		}
		return tgt.WebSocketDebuggerURL, tgt.URL, true
	}
	for _, tgt := range targets {
		if tgt.Type == "page" && tgt.WebSocketDebuggerURL != "" {
			return tgt.WebSocketDebuggerURL, tgt.URL, true
		}
	}
	return "", "", false
}

// screenshot asks one page for a PNG over CDP, ignoring unrelated protocol events.
func screenshot(ctx context.Context, wsURL string) ([]byte, bool) {
	dialer := websocket.Dialer{HandshakeTimeout: listTimeout}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
	}
	req := map[string]any{"id": 1, "method": "Page.captureScreenshot", "params": map[string]any{"format": "png"}}
	if err := conn.WriteJSON(req); err != nil {
		return nil, false
	}
	for {
		var msg struct {
			ID     int `json:"id"`
			Result struct {
				Data string `json:"data"`
			} `json:"result"`
		}
		if err := conn.ReadJSON(&msg); err != nil {
			return nil, false
		}
		if msg.ID != 1 {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(msg.Result.Data)
		if err != nil || len(data) == 0 {
			return nil, false
		}
		return data, true
	}
}

// write stores data as browser-<unix-ms>.png under cfg.Dir and returns its path
// relative to cfg.Base.
func write(cfg Config, data []byte) (string, bool) {
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return "", false
	}
	abs := filepath.Join(cfg.Dir, fmt.Sprintf("browser-%d.png", time.Now().UnixMilli()))
	if _, err := os.Stat(abs); err == nil {
		abs = filepath.Join(cfg.Dir, fmt.Sprintf("browser-%d-%d.png", time.Now().UnixMilli(), os.Getpid()))
	}
	if err := os.WriteFile(abs, data, 0o644); err != nil {
		return "", false
	}
	if cfg.Base == "" {
		return filepath.ToSlash(abs), true
	}
	rel, err := filepath.Rel(cfg.Base, abs)
	if err != nil || rel == "" || strings.HasPrefix(rel, "..") {
		return "", false
	}
	return filepath.ToSlash(rel), true
}
