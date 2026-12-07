package sandbox

import (
	"strings"
	"testing"
)

func TestHostToolsetArgsReadOnlyAndNoSecrets(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_HOST_TOOLSET", "1")
	args := hostToolsetArgs()
	joined := strings.Join(args, " ")
	for _, forbidden := range []string{"/app/data", "/app/keys", "/run/secrets", "/opt/artifex-pilot/secrets"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("toolset mounts include secret path %q: %s", forbidden, joined)
		}
	}
	if !strings.Contains(joined, "/usr:/usr:ro") {
		t.Fatalf("missing read-only /usr toolset mount: %s", joined)
	}
	if !strings.Contains(joined, "/opt:/opt:ro") {
		t.Fatalf("missing read-only /opt toolset mount: %s", joined)
	}
}

func TestHostToolsetArgsOptOut(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_HOST_TOOLSET", "0")
	if got := hostToolsetArgs(); len(got) != 0 {
		t.Fatalf("hostToolsetArgs with opt-out = %v, want none", got)
	}
}

func TestResourceArgsZeroMeansUnlimited(t *testing.T) {
	args := resourceArgs(Config{Pids: "0", Memory: "0", CPUs: "0"}, "256", "2g", "1")
	joined := strings.Join(args, " ")
	if joined != "--pids-limit -1" {
		t.Fatalf("zero resource args = %q, want unlimited pids and no memory/cpu limits", joined)
	}
	args = resourceArgs(Config{Pids: "512", Memory: "4g", CPUs: "2"}, "256", "2g", "1")
	joined = strings.Join(args, " ")
	for _, want := range []string{"--pids-limit 512", "--memory 4g", "--cpus 2"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("resource args missing %q: %s", want, joined)
		}
	}
}

func TestCapAddArgs(t *testing.T) {
	cfg := Config{CapAdd: splitCSV("NET_RAW,NET_BIND_SERVICE")}
	args := capAddArgs(cfg)
	joined := strings.Join(args, " ")
	for _, want := range []string{"--cap-add NET_RAW", "--cap-add NET_BIND_SERVICE"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("capAddArgs missing %q: %s", want, joined)
		}
	}
}

func TestBrowserImageDefaultsToToolImage(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_BROWSER_IMAGE", "")
	t.Setenv("ARTIFEX_SANDBOX_IMAGE", "")
	if got := ConfigFromEnv().BrowserImage; got != "python:3.12-slim-bookworm" {
		t.Fatalf("default BrowserImage = %q, want python:3.12-slim-bookworm", got)
	}
	t.Setenv("ARTIFEX_SANDBOX_IMAGE", "example/custom:1")
	if got := ConfigFromEnv().BrowserImage; got != "example/custom:1" {
		t.Fatalf("BrowserImage with custom tool image = %q, want example/custom:1", got)
	}
	t.Setenv("ARTIFEX_SANDBOX_BROWSER_IMAGE", "example/browser:1")
	if got := ConfigFromEnv().BrowserImage; got != "example/browser:1" {
		t.Fatalf("explicit BrowserImage = %q, want example/browser:1", got)
	}
}
