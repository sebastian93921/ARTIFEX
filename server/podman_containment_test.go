package server

import (
	"errors"
	"reflect"
	"testing"

	"github.com/sebastian93921/artifex/sandbox"
)

func TestContainmentOverrideFromSetting(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		present bool
		err     error
		enabled bool
		ok      bool
	}{
		// Only an explicitly saved boolean overrides the environment.
		{name: "saved true", raw: "true", present: true, enabled: true, ok: true},
		{name: "saved false", raw: "false", present: true, enabled: false, ok: true},
		{name: "saved true with spaces", raw: " TRUE ", present: true, enabled: true, ok: true},
		{name: "saved one", raw: "1", present: true, enabled: true, ok: true},
		{name: "absent", raw: "", present: false, enabled: false, ok: false},
		{name: "absent with stale value", raw: "true", present: false, enabled: false, ok: false},
		{name: "malformed", raw: "maybe", present: true, enabled: false, ok: false},
		{name: "lookup error", raw: "", present: false, err: errors.New("db closed"), enabled: false, ok: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			enabled, ok := containmentOverride(c.raw, c.present, c.err)
			if ok != c.ok || enabled != c.enabled {
				t.Fatalf("containmentOverride(%q, %v, %v) = (%v, %v), want (%v, %v)", c.raw, c.present, c.err, enabled, ok, c.enabled, c.ok)
			}
		})
	}
}

func TestManagerPodmanContainmentFallsThroughWithoutSetting(t *testing.T) {
	m := &Manager{} // no database: no saved setting
	restore := sandbox.SetEnabledOverride(m.podmanContainmentOverride)
	defer restore()

	t.Setenv("ARTIFEX_SANDBOX_EXEC", "docker")
	if !m.PodmanContainment() {
		t.Fatal("PodmanContainment() = false with ARTIFEX_SANDBOX_EXEC=docker and no saved setting")
	}
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	if m.PodmanContainment() {
		t.Fatal("PodmanContainment() = true with ARTIFEX_SANDBOX_EXEC=host and no saved setting")
	}
}

// The browser MCP launch args and the watcher both read sandbox.Enabled(), so a
// runtime toggle must be visible there without restarting the process.
func TestBrowserMCPLaunchArgsFollowContainmentOverride(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	base := []string{"@playwright/mcp", "--headless"}
	proxy := "http://127.0.0.1:8788"

	restore := sandbox.SetEnabledOverride(func() (bool, bool) { return true, true })
	got := browserMCPLaunchArgs(base, browserEngineChromium, proxy)
	want := []string{"@playwright/mcp", "--headless", "--cdp-endpoint", browserCDPEndpoint, "--ignore-https-errors"}
	if !reflect.DeepEqual(got, want) {
		restore()
		t.Fatalf("containment on = %v, want %v", got, want)
	}
	restore()

	got = browserMCPLaunchArgs(base, browserEngineChromium, proxy)
	want = []string{"@playwright/mcp", "--headless", "--proxy-server", proxy}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("containment off = %v, want %v", got, want)
	}
}
