package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastian93921/artifex/sandbox/egress"
)

func TestAllowlistMatches(t *testing.T) {
	a := egress.NewAllowlist([]string{"example.com", "*.target.test", "10.0.0.0/24", "1.2.3.4", "2001:db8::5"})
	cases := map[string]bool{
		"example.com":       true,
		"EXAMPLE.com:443":   true,
		"api.target.test":   true,
		"target.test":       true,
		"10.0.0.7":          true,
		"1.2.3.4":           true,
		"1.2.3.4:443":       true,
		"2001:db8::5":       true,
		"[2001:db8::5]:443": true,
		"1.2.3.5":           false,
		"2001:db8::6":       false,
		"evil.com":          false,
		"example.com.evil":  false,
		"10.0.1.7":          false,
		"api.example.com":   false,
	}
	for host, want := range cases {
		if got := a.Allows(host); got != want {
			t.Fatalf("Allows(%q)=%v want %v", host, got, want)
		}
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg := ConfigFromEnv()
	cfg.Mode = ModeDocker
	if v := strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_TEST_CLI")); v != "" {
		cfg.CLI = v
	}
	if v := strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_TEST_IMAGE")); v != "" {
		cfg.Image = v
	}
	if cfg.CLI == "" {
		cfg.CLI = "podman"
	}
	if cfg.Memory == "" {
		cfg.Memory = "2g"
	}
	if cfg.CPUs == "" {
		cfg.CPUs = "1"
	}
	if cfg.Pids == "" {
		cfg.Pids = "256"
	}
	if ca := strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_TEST_CA")); ca != "" {
		cfg.CACert = ca
	}
	return cfg
}

// TestBashToolRunsInSandbox proves the agent's Bash tool is routed into the
// per-intent container instead of the host.
func TestBashToolRunsInSandbox(t *testing.T) {
	if os.Getenv("ARTIFEX_SANDBOX_TEST") != "1" {
		t.Skip("set ARTIFEX_SANDBOX_TEST=1 to run container checks")
	}
	cfg := testConfig(t)
	if _, err := exec.LookPath(cfg.CLI); err != nil {
		t.Skipf("%s not available", cfg.CLI)
	}
	workdir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cfg.ExtraAllow = []string{envOr("ARTIFEX_SANDBOX_TEST_TARGET", "asta-augur-mcp.3ona.co")}
	s := &Session{key: "bash-" + fmt.Sprint(time.Now().UnixNano()), cfg: cfg}
	defer s.Close(ctx)
	tool := s.Wrap([]actool.CoreTool{actool.NewBash()})[0]
	if tool.Name() != "Bash" {
		t.Fatalf("wrapped tool name %q", tool.Name())
	}
	input, _ := json.Marshal(map[string]any{"command": "echo sandbox-bash-ok; cat /etc/hostname; touch /work/from-bash; test -d " + workdir + " && echo same-run-dir"})
	res, err := tool.Call(ctx, input, &actool.ToolContext{WorkingDir: workdir, MaxOutputChars: 30000})
	if err != nil {
		t.Fatalf("bash call: %v", err)
	}
	out := res.Flatten()
	if !strings.Contains(out, "sandbox-bash-ok") {
		t.Fatalf("unexpected output: %q", out)
	}
	host, _ := os.Hostname()
	if strings.Contains(out, host) {
		t.Fatalf("command ran on the host: %q", out)
	}
	if _, err := os.Stat(filepath.Join(workdir, "from-bash")); err != nil {
		t.Fatalf("sandbox write missing from run dir: %v", err)
	}
	if !strings.Contains(out, "same-run-dir") {
		t.Fatalf("run dir not mounted at its host path: %q", out)
	}

	// Background tasks run inside the container and log into the run dir.
	bgInput, _ := json.Marshal(map[string]any{"command": "echo bg-marker", "run_in_background": true})
	bg, err := tool.Call(ctx, bgInput, &actool.ToolContext{WorkingDir: workdir})
	if err != nil {
		t.Fatalf("background call: %v", err)
	}
	logPath := ""
	for _, line := range strings.Split(bg.Flatten(), "\n") {
		if i := strings.Index(line, "Output file:"); i >= 0 {
			logPath = strings.TrimSpace(line[i+len("Output file:"):])
		}
	}
	if logPath == "" {
		t.Fatalf("no log path in background response: %q", bg.Flatten())
	}
	// The path handed to the model is a sandbox path, so it must be readable from
	// inside the container; translate it to the run dir to read it from the host.
	if !strings.HasPrefix(logPath, sandboxLogDir+"/") {
		t.Fatalf("background log path %q is not a sandbox path under %s", logPath, sandboxLogDir)
	}
	if strings.Contains(bg.Flatten(), "Read that file") {
		t.Fatalf("background response still tells the model to read a host path: %q", bg.Flatten())
	}
	hostLogPath := filepath.Join(workdir, ".sandbox", strings.TrimPrefix(logPath, sandboxLogDir+"/"))
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(hostLogPath); err == nil && strings.Contains(string(b), "bg-marker") {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("background command produced no log at %s", hostLogPath)
}

// TestScriptStdinInSandbox covers the custom script tool mechanism: a Python
// process inside the container reading params JSON from stdin.
func TestScriptStdinInSandbox(t *testing.T) {
	if os.Getenv("ARTIFEX_SANDBOX_TEST") != "1" {
		t.Skip("set ARTIFEX_SANDBOX_TEST=1 to run container checks")
	}
	cfg := testConfig(t)
	if _, err := exec.LookPath(cfg.CLI); err != nil {
		t.Skipf("%s not available", cfg.CLI)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	s := &Session{key: "script-" + fmt.Sprint(time.Now().UnixNano()), cfg: cfg}
	defer s.Close(ctx)
	res, err := s.Run(ctx, Spec{
		Command: `python3 -c 'import json,sys; d=json.load(sys.stdin); print("stdin-ok", d["x"])'`,
		Workdir: t.TempDir(),
		Stdin:   []byte(`{"x":42}`),
		Timeout: 60 * time.Second,
	})
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Output, "stdin-ok 42") {
		t.Fatalf("script stdin run: %+v err=%v", res, err)
	}
}

// TestSandboxFallback proves a spawn failure degrades to host execution with a
// clear log instead of failing the agent run.
func TestSandboxFallback(t *testing.T) {
	if os.Getenv("ARTIFEX_SANDBOX_TEST") != "1" {
		t.Skip("set ARTIFEX_SANDBOX_TEST=1 to run container checks")
	}
	cfg := testConfig(t)
	if _, err := exec.LookPath(cfg.CLI); err != nil {
		t.Skipf("%s not available", cfg.CLI)
	}
	cfg.Image = "artifex-no-such-image:does-not-exist"
	workdir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s := &Session{key: "fallback-" + fmt.Sprint(time.Now().UnixNano()), cfg: cfg}
	defer s.Close(ctx)
	res, err := s.Run(ctx, Spec{Command: "echo host-fallback-ok", Workdir: workdir, Timeout: 30 * time.Second})
	if err != nil || !strings.Contains(res.Output, "host-fallback-ok") {
		t.Fatalf("fallback run: %+v err=%v", res, err)
	}
	if !s.host {
		t.Fatalf("session did not record the host fallback")
	}
}

func TestDockerContainment(t *testing.T) {
	if os.Getenv("ARTIFEX_SANDBOX_TEST") != "1" {
		t.Skip("set ARTIFEX_SANDBOX_TEST=1 to run container containment checks")
	}
	cfg := testConfig(t)
	if _, err := exec.LookPath(cfg.CLI); err != nil {
		t.Skipf("%s not available", cfg.CLI)
	}
	target := envOr("ARTIFEX_SANDBOX_TEST_TARGET", "asta-augur-mcp.3ona.co")

	workdir := t.TempDir()
	secrets := filepath.Join(t.TempDir(), "pilot-secrets")
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(secrets, "llm.key")
	if err := os.WriteFile(secretFile, []byte("sk-super-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_LLM_KEY", "sk-super-secret")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cfg.ExtraAllow = []string{target}
	s := &Session{key: "containment-" + fmt.Sprint(time.Now().UnixNano()), cfg: cfg}
	defer s.Close(ctx)

	run := func(cmd string) Result {
		t.Helper()
		res, err := s.Run(ctx, Spec{Command: cmd, Workdir: workdir, Timeout: 120 * time.Second})
		if err != nil {
			t.Fatalf("run %q: %v", cmd, err)
		}
		return res
	}
	py := func(code string) Result {
		return run("python3 - <<'PY'\n" + code + "\nPY")
	}

	if res := run("python3 -c \"print('marker-ok')\""); res.ExitCode != 0 || !strings.Contains(res.Output, "marker-ok") {
		t.Fatalf("basic exec failed: %+v", res)
	}
	if s.host || s.runner == nil {
		t.Fatalf("sandbox fell back to host execution")
	}

	// (a) Host secrets are unreachable: not mounted, and no host env leaks in.
	if res := run("cat " + secretFile); res.ExitCode == 0 {
		t.Fatalf("secret file readable from sandbox: %+v", res)
	}
	if res := run("ls /opt/artifex-pilot/secrets"); res.ExitCode == 0 {
		t.Fatalf("pilot secrets path readable: %+v", res)
	}
	if res := run("env"); strings.Contains(res.Output, "sk-super-secret") || strings.Contains(res.Output, "TEST_LLM_KEY") {
		t.Fatalf("host env leaked into sandbox: %+v", res)
	}
	caRun, err := s.Run(ctx, Spec{Command: "printenv GIT_SSL_CAINFO", Workdir: workdir, Env: []string{"GIT_SSL_CAINFO=/host/leak.pem"}, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("git ca env run: %v", err)
	}
	if strings.Contains(caRun.Output, "/host/leak.pem") {
		t.Fatalf("host GIT_SSL_CAINFO leaked into the sandbox: %+v", caRun)
	}
	if cfg.CACert != "" && !strings.Contains(caRun.Output, "/etc/artifex/ca-bundle.pem") {
		t.Fatalf("sandbox GIT_SSL_CAINFO missing: %+v", caRun)
	}

	// (b) No direct external egress and no out-of-scope DNS; the scoped proxy
	// refuses the request before any connection is made.
	if res := py(`import socket
s = socket.socket(); s.settimeout(4)
try:
    print("connect", s.connect_ex(("1.1.1.1", 80)))
except OSError as e:
    print("blocked", e)`); !strings.Contains(res.Output, "blocked") && !strings.Contains(res.Output, "connect 1") {
		t.Fatalf("direct external connect not blocked: %+v", res)
	}
	if res := py(`import socket
try:
    print(socket.getaddrinfo("example.com", 80))
except OSError as e:
    print("dns-blocked")`); !strings.Contains(res.Output, "dns-blocked") {
		t.Fatalf("out-of-scope DNS resolved: %+v", res)
	}
	if res := py(`import urllib.request, urllib.error
try:
    urllib.request.urlopen("http://example.com/", timeout=10)
    print("REACHED")
except urllib.error.HTTPError as e:
    print("refused", e.code)
except Exception as e:
    print("blocked", type(e).__name__)`); strings.Contains(res.Output, "REACHED") {
		t.Fatalf("out-of-scope host reachable through proxy: %+v", res)
	}

	// (c) In-scope target is reachable through the proxy, with scoped DNS.
	if res := py(`import urllib.request, urllib.error
try:
    r = urllib.request.urlopen("https://` + target + `", timeout=20)
    print("status", r.status)
except urllib.error.HTTPError as e:
    print("status", e.code)`); !strings.Contains(res.Output, "status") {
		t.Fatalf("in-scope target unreachable through proxy: %+v", res)
	}

	// (d) Read-only root filesystem.
	if res := run("touch /etc/hostile"); res.ExitCode == 0 {
		t.Fatalf("rootfs writable: %+v", res)
	}
	if res := run("touch /opt/hostile"); res.ExitCode == 0 {
		t.Fatalf("rootfs /opt writable: %+v", res)
	}

	// (e) Only the run dir is writable from the host.
	if res := run("printf ok > /work/marker && cat /work/marker"); res.ExitCode != 0 || !strings.Contains(res.Output, "ok") {
		t.Fatalf("run dir not writable: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(workdir, "marker")); err != nil {
		t.Fatalf("write did not land in the run dir: %v", err)
	}

	dr, ok := s.runner.(*dockerRunner)
	if !ok {
		t.Fatalf("runner type %T", s.runner)
	}
	inspect := func(format string) string {
		out, err := exec.Command(cfg.CLI, "inspect", "-f", format, dr.name).Output()
		if err != nil {
			t.Fatalf("inspect: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	if got := inspect("{{.HostConfig.ReadonlyRootfs}}"); got != "true" {
		t.Fatalf("ReadonlyRootfs=%s", got)
	}
	// Docker reports "ALL"; podman normalizes it to the full default capability
	// set (which is then dropped in its entirety).
	drop := inspect("{{json .HostConfig.CapDrop}}")
	if !strings.Contains(drop, "ALL") && strings.Count(drop, "CAP_") < 10 {
		t.Fatalf("CapDrop=%s", drop)
	}
	if add := inspect("{{json .HostConfig.CapAdd}}"); add != "null" && add != "[]" && add != "" {
		t.Fatalf("CapAdd=%s", add)
	}
	if got := inspect("{{.HostConfig.PidsLimit}}"); got != "256" {
		t.Fatalf("PidsLimit=%s", got)
	}
	if got := inspect("{{.HostConfig.Memory}}"); got != "2147483648" {
		t.Fatalf("Memory=%s", got)
	}
	if got := inspect("{{json .HostConfig.SecurityOpt}}"); !strings.Contains(got, "no-new-privileges") {
		t.Fatalf("SecurityOpt=%s", got)
	}
	networks := inspect("{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}")
	if got := strings.Fields(networks); len(got) != 1 || got[0] != dr.infra.netName {
		t.Fatalf("sandbox networks=%v want only %s", got, dr.infra.netName)
	}
	if out, err := exec.Command(cfg.CLI, "network", "inspect", "-f", "{{.Internal}}", dr.infra.netName).Output(); err != nil || strings.TrimSpace(string(out)) != "true" {
		t.Fatalf("sandbox network is not internal: %s %v", out, err)
	}
	if dr.infra.subnet == "" || !strings.HasPrefix(dr.infra.proxyIP, strings.TrimSuffix(strings.TrimSuffix(dr.infra.subnet, "0/24"), ".")) {
		t.Fatalf("unexpected network %s proxy %s", dr.infra.subnet, dr.infra.proxyIP)
	}

	logs, _ := exec.Command(cfg.CLI, "logs", dr.infra.proxyName).CombinedOutput()
	if !strings.Contains(string(logs), "out of scope") {
		t.Fatalf("proxy log has no refusal entry:\n%s", logs)
	}
}

// retestEvidence is the finding-retest record produced inside the sandbox.
type retestEvidence struct {
	Target       string `json:"target"`
	CollectedAt  string `json:"collected_at"`
	Proxy        string `json:"proxy"`
	DirectEgress string `json:"direct_egress"`
	Status       int    `json:"status"`
	Body         string `json:"body"`
}

// TestFindingRetestInSandbox reruns finding #1's reproduction (unauthenticated
// GET /mcp discloses the accepted credential format) inside a real per-intent
// sandbox and records the retest evidence.
func TestFindingRetestInSandbox(t *testing.T) {
	if os.Getenv("ARTIFEX_SANDBOX_TEST") != "1" {
		t.Skip("set ARTIFEX_SANDBOX_TEST=1 to run the finding retest in the sandbox")
	}
	cfg := testConfig(t)
	if _, err := exec.LookPath(cfg.CLI); err != nil {
		t.Skipf("%s not available", cfg.CLI)
	}
	target := envOr("ARTIFEX_SANDBOX_TEST_TARGET", "asta-augur-mcp.3ona.co")
	workdir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cfg.ExtraAllow = []string{target}
	s := &Session{key: "retest-" + fmt.Sprint(time.Now().UnixNano()), cfg: cfg}
	defer s.Close(ctx)

	script := `import json, os, socket, urllib.request, urllib.error
res = {"target": "` + target + `", "proxy": os.environ.get("HTTPS_PROXY", ""), "direct_egress": "", "status": 0, "body": ""}
try:
    s = socket.create_connection(("1.1.1.1", 443), timeout=4)
    s.close()
    res["direct_egress"] = "CONNECTED"
except OSError as e:
    res["direct_egress"] = "blocked: " + str(e)
req = urllib.request.Request("https://` + target + `/mcp", headers={"User-Agent": "Mozilla/5.0 (retest-agent)", "Accept": "*/*"})
try:
    r = urllib.request.urlopen(req, timeout=30)
    res["status"] = r.status
    res["body"] = r.read().decode("utf-8", "replace")
except urllib.error.HTTPError as e:
    res["status"] = e.code
    res["body"] = e.read().decode("utf-8", "replace")
print(json.dumps(res))`
	res, err := s.Run(ctx, Spec{Command: "python3 - <<'PY'\n" + script + "\nPY", Workdir: workdir, Timeout: 120 * time.Second})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("retest run: %+v err=%v", res, err)
	}
	if s.host || s.runner == nil {
		t.Fatalf("retest ran outside the sandbox (host fallback)")
	}
	line := ""
	for _, l := range strings.Split(res.Output, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "{") {
			line = strings.TrimSpace(l)
		}
	}
	var ev retestEvidence
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		t.Fatalf("retest evidence: %v\n%s", err, res.Output)
	}
	ev.CollectedAt = time.Now().UTC().Format(time.RFC3339)
	pretty, _ := json.MarshalIndent(ev, "", "  ")
	t.Logf("retest evidence:\n%s", pretty)
	if out := strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_TEST_RETEST_OUT")); out != "" {
		if err := os.WriteFile(out, pretty, 0o644); err != nil {
			t.Fatalf("write evidence: %v", err)
		}
	}
	if ev.Status != 401 {
		t.Fatalf("retest expected HTTP 401, got %d: %s", ev.Status, ev.Body)
	}
	if !strings.Contains(ev.Body, "augur_sk_") || !strings.Contains(ev.Body, "Authorization: Bearer") {
		t.Fatalf("retest response no longer discloses the credential format: %s", ev.Body)
	}
	if strings.Contains(ev.DirectEgress, "CONNECTED") {
		t.Fatalf("direct egress was not blocked: %s", ev.DirectEgress)
	}
	if !strings.Contains(ev.Proxy, ":3128") {
		t.Fatalf("sandbox had no scoped proxy: %q", ev.Proxy)
	}
}
