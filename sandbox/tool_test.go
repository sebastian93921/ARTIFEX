package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFilterProxyEnvDropsHostCA(t *testing.T) {
	got := filterProxyEnv([]string{
		"PATH=/usr/bin",
		"HTTP_PROXY=http://host:8080",
		"GIT_SSL_CAINFO=/host/ca.pem",
		"SSL_CERT_FILE=/host/cert.pem",
		"FOO=bar",
	})
	want := []string{"PATH=/usr/bin", "FOO=bar"}
	if len(got) != len(want) {
		t.Fatalf("filterProxyEnv=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("filterProxyEnv[%d]=%q want %q", i, got[i], want[i])
		}
	}
}

func TestCAEnvArgsPointGitAtSandboxBundle(t *testing.T) {
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, []byte("-----BEGIN CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args, err := caEnvArgs(Config{CACert: ca}, dir)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"SSL_CERT_FILE=/etc/artifex/ca-bundle.pem",
		"GIT_SSL_CAINFO=/etc/artifex/ca-bundle.pem",
		":/etc/artifex/ca-bundle.pem:ro",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("caEnvArgs missing %q: %v", want, args)
		}
	}
}
