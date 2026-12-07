package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type cdp struct {
	conn *websocket.Conn
	id   int
}

func dialCDP(wsURL string) (*cdp, error) {
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, _, err := d.Dial(wsURL, nil)
	if err != nil {
		return nil, err
	}
	return &cdp{conn: conn}, nil
}

func (c *cdp) call(method string, params map[string]any) (map[string]any, error) {
	c.id++
	msg := map[string]any{"id": c.id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if err := c.conn.WriteJSON(msg); err != nil {
		return nil, err
	}
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		var resp map[string]any
		if err := c.conn.ReadJSON(&resp); err != nil {
			return nil, err
		}
		if id, _ := resp["id"].(float64); int(id) == c.id {
			if errObj, ok := resp["error"]; ok {
				return nil, fmt.Errorf("cdp error: %v", errObj)
			}
			out, _ := resp["result"].(map[string]any)
			return out, nil
		}
	}
}

func (c *cdp) eval(expr string) (string, error) {
	res, err := c.call("Runtime.evaluate", map[string]any{
		"expression": expr, "awaitPromise": true, "returnByValue": true,
	})
	if err != nil {
		return "", err
	}
	val, _ := res["result"].(map[string]any)
	if v, ok := val["value"].(string); ok {
		return v, nil
	}
	if desc, ok := val["description"].(string); ok {
		return desc, nil
	}
	return fmt.Sprint(val["value"]), nil
}

func waitEval(c *cdp, expr string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		out, err := c.eval(expr)
		if err == nil && strings.TrimSpace(out) != "" {
			return out, nil
		}
		if err != nil {
			return "", err
		}
		last = out
		time.Sleep(300 * time.Millisecond)
	}
	return last, nil
}

func newCDPTab(t *testing.T, port int, url string) *cdp {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPut, fmt.Sprintf("http://127.0.0.1:%d/json/new?%s", port, url), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("new tab: %v", err)
	}
	defer resp.Body.Close()
	var page struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil || page.WebSocketDebuggerURL == "" {
		t.Fatalf("new tab response: %v %+v", err, page)
	}
	c, err := dialCDP(page.WebSocketDebuggerURL)
	if err != nil {
		t.Fatalf("cdp dial: %v", err)
	}
	return c
}

// TestBrowserContainment proves a hostile page cannot read host secrets or reach
// an out-of-scope destination, while in-scope targets work through the proxy.
func TestBrowserContainment(t *testing.T) {
	if os.Getenv("ARTIFEX_SANDBOX_TEST") != "1" {
		t.Skip("set ARTIFEX_SANDBOX_TEST=1 to run browser containment checks")
	}
	cfg := testConfig(t)
	if _, err := exec.LookPath(cfg.CLI); err != nil {
		t.Skipf("%s not available", cfg.CLI)
	}
	image := envOr("ARTIFEX_SANDBOX_TEST_BROWSER_IMAGE", "artifex-browser-test:local")
	target := envOr("ARTIFEX_SANDBOX_TEST_TARGET", "asta-augur-mcp.3ona.co")
	cfg.BrowserImage = image

	port := 9222
	if v := strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_TEST_BROWSER_PORT")); v != "" {
		fmt.Sscanf(v, "%d", &port)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	b, err := StartBrowser(ctx, cfg, BrowserOptions{Key: fmt.Sprint(time.Now().UnixNano()), Port: port, Mode: "chromium", ExtraAllow: []string{target}})
	if err != nil {
		if strings.Contains(err.Error(), "no chromium binary") {
			t.Skipf("browser image has no chromium: %v", err)
		}
		t.Fatalf("start browser: %v", err)
	}
	defer b.Close(ctx)

	resp, err := http.Get(b.CDP() + "/json/version")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CDP not answering: %v %v", err, resp)
	}
	resp.Body.Close()

	readSecret := newCDPTab(t, b.port, "about:blank")
	defer readSecret.conn.Close()
	if out, err := readSecret.eval(`fetch('file:///etc/passwd').then(()=> 'READ').catch(()=> 'BLOCKED')`); err != nil || !strings.Contains(out, "BLOCKED") {
		t.Fatalf("hostile page file read: out=%q err=%v", out, err)
	}

	outOfScope := newCDPTab(t, b.port, "http://1.1.1.1/")
	defer outOfScope.conn.Close()
	out, err := waitEval(outOfScope, `document.body ? document.body.innerText.slice(0,200) : ''`, 15*time.Second)
	if err != nil || !strings.Contains(out, "egress denied") {
		logs, _ := exec.Command(cfg.CLI, "logs", b.infra.proxyName).CombinedOutput()
		t.Fatalf("out-of-scope destination not refused by the proxy: out=%q err=%v logs=%s", out, err, logs)
	}

	inScope := newCDPTab(t, b.port, "about:blank")
	defer inScope.conn.Close()
	if out, err := inScope.eval(`fetch('https://` + target + `/', {mode:'no-cors'}).then(()=> 'REACHED').catch(e=> 'BLOCKED '+e.message)`); err != nil || !strings.Contains(out, "REACHED") {
		t.Fatalf("in-scope target unreachable from browser: out=%q err=%v", out, err)
	}
	if logs, err := exec.Command(cfg.CLI, "logs", b.infra.proxyName).CombinedOutput(); err != nil || !strings.Contains(string(logs), target) {
		t.Fatalf("proxy never saw the in-scope request:\n%s", logs)
	}

	inspect := func(format string) string {
		out, err := exec.Command(cfg.CLI, "inspect", "-f", format, b.name).Output()
		if err != nil {
			t.Fatalf("inspect: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	if got := inspect("{{.HostConfig.ReadonlyRootfs}}"); got != "true" {
		t.Fatalf("browser rootfs writable: %s", got)
	}
	if got := inspect("{{.HostConfig.Memory}}"); got != "3221225472" {
		t.Fatalf("browser memory=%s", got)
	}
	if add := inspect("{{json .HostConfig.CapAdd}}"); add != "null" && add != "[]" && add != "" {
		t.Fatalf("browser CapAdd=%s", add)
	}
	if out, err := exec.Command(cfg.CLI, "logs", b.infra.proxyName).CombinedOutput(); err != nil || !strings.Contains(string(out), "out of scope") {
		t.Fatalf("proxy refused nothing for the browser:\n%s", out)
	}
}

func TestBrowserCDPTargetUsesEnginePort(t *testing.T) {
	if got := browserCDPTarget("10.99.42.0/24", 9223); got != "10.99.42.3:9223" {
		t.Fatalf("CDP target = %q", got)
	}
}

func TestStartBrowserErrorDoesNotPanic(t *testing.T) {
	cliPath := filepath.Join(t.TempDir(), "fail-cli.sh")
	if err := os.WriteFile(cliPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("StartBrowser panicked on an early failure: %v", r)
		}
	}()
	b, err := StartBrowser(context.Background(), Config{Mode: ModeDocker, CLI: cliPath, EgressBin: "/bin/sh", Image: "test-image"}, BrowserOptions{Key: "early-failure"})
	if err == nil {
		_ = b.Close(context.Background())
		t.Fatal("StartBrowser unexpectedly succeeded with a failing container CLI")
	}
}
