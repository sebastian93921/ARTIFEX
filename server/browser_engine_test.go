package server

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sebastian93921/artifex/db"
)

func TestBrowserEngineNormalize(t *testing.T) {
	cases := []struct {
		in    string
		want  string
		fails bool
	}{
		{in: "", want: browserEnginePatchright},
		{in: "chromium", want: browserEngineChromium},
		{in: " CHROMIUM ", want: browserEngineChromium},
		{in: "patchright", want: browserEnginePatchright},
		{in: "Patchright", want: browserEnginePatchright},
		{in: "firefox", fails: true},
		{in: "cloak", fails: true},
	}
	for _, c := range cases {
		got, err := normalizeBrowserEngine(c.in)
		if c.fails {
			if err == nil {
				t.Fatalf("normalizeBrowserEngine(%q) = %q, want error", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("normalizeBrowserEngine(%q) error: %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("normalizeBrowserEngine(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestBrowserMCPLaunchArgsChromium(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	base := []string{"@playwright/mcp", "--headless"}
	got := browserMCPLaunchArgs(base, browserEngineChromium, "")
	if !reflect.DeepEqual(got, base) {
		t.Fatalf("chromium without proxy = %v, want %v", got, base)
	}
	got = browserMCPLaunchArgs(base, browserEngineChromium, "http://127.0.0.1:8788")
	want := []string{"@playwright/mcp", "--headless", "--proxy-server", "http://127.0.0.1:8788"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("chromium with proxy = %v, want %v", got, want)
	}
	// Switching back from patchright strips its flags and keeps user args.
	stale := []string{"@playwright/mcp", "--headless", "--cdp-endpoint=http://127.0.0.1:9222", "--ignore-https-errors", "--viewport-size", "1280x720"}
	got = browserMCPLaunchArgs(stale, browserEngineChromium, "")
	want = []string{"@playwright/mcp", "--headless", "--viewport-size", "1280x720"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("chromium after patchright = %v, want %v", got, want)
	}
}

func TestBrowserMCPLaunchArgsStealth(t *testing.T) {
	base := []string{"@playwright/mcp", "--headless"}
	want := []string{"@playwright/mcp", "--headless", "--cdp-endpoint", browserCDPEndpoint, "--ignore-https-errors"}
	got := browserMCPLaunchArgs(base, browserEnginePatchright, "")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("patchright args = %v, want %v", got, want)
	}
	// A stale chromium proxy flag is dropped: the sidecar owns egress.
	got = browserMCPLaunchArgs([]string{"@playwright/mcp", "--headless", "--proxy-server", "http://127.0.0.1:8788"}, browserEnginePatchright, "http://127.0.0.1:8788")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("patchright after chromium = %v, want %v", got, want)
	}
	// Re-applying the derived args is idempotent.
	if again := browserMCPLaunchArgs(got, browserEnginePatchright, ""); !reflect.DeepEqual(again, want) {
		t.Fatalf("patchright reapply = %v, want %v", again, want)
	}
	for _, a := range got {
		if strings.HasPrefix(a, "--proxy-server") {
			t.Fatalf("patchright args still carry a proxy flag: %v", got)
		}
	}
}

func TestBrowserEngineDaemonArgs(t *testing.T) {
	got := browserEngineDaemonArgs(9222, "")
	want := []string{"--port", "9222", "--no-proxy"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("daemon args without proxy = %v, want %v", got, want)
	}
	got = browserEngineDaemonArgs(9222, "http://127.0.0.1:8788")
	want = []string{"--port", "9222", "--proxy", "http://127.0.0.1:8788"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("daemon args with proxy = %v, want %v", got, want)
	}
}

func TestBrowserEngineFailureCooldown(t *testing.T) {
	m := &Manager{engine: newBrowserEngine()}
	if err := m.browserEngineCooldown(); err != nil {
		t.Fatalf("fresh engine should have no cooldown: %v", err)
	}
	boom := errors.New("boom")
	m.noteBrowserEngineFailure(boom)
	if err := m.browserEngineCooldown(); err != boom {
		t.Fatalf("cooldown = %v, want %v", err, boom)
	}
	m.clearBrowserEngineFailure()
	if err := m.browserEngineCooldown(); err != nil {
		t.Fatalf("cleared engine should have no cooldown: %v", err)
	}
}

func TestConnectMCPBrowserEngineError(t *testing.T) {
	prev := browserEngineEnsure
	boom := errors.New("browser engine sidecar is not ready")
	browserEngineEnsure = func() error { return boom }
	defer func() { browserEngineEnsure = prev }()

	srv := &db.MCPServer{Name: browserMCPName, Transport: "stdio", Command: "true"}
	if _, err := connectMCP(context.Background(), srv); !errors.Is(err, boom) {
		t.Fatalf("connectMCP error = %v, want %v", err, boom)
	}
}
