package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sebastian93921/artifex/sandbox"
)

func TestRenderTemplateCommand(t *testing.T) {
	// command: string params shell-quoted; array → JSON (also quoted).
	got := renderTemplate("nmap -p {ports} {target}", map[string]any{
		"target": "10.0.0.1; rm -rf /", // injection attempt → must be single-quoted
		"ports":  []any{80.0, 443.0},
	}, shellQuote)
	if !strings.Contains(got, `'10.0.0.1; rm -rf /'`) {
		t.Fatalf("target not shell-quoted: %q", got)
	}
	if strings.Contains(got, "rm -rf /'") && !strings.Contains(got, `'10.0.0.1; rm -rf /'`) {
		t.Fatalf("possible injection leak: %q", got)
	}
	if strings.Contains(got, "{target}") || strings.Contains(got, "{ports}") {
		t.Fatalf("placeholders not replaced: %q", got)
	}
}

func TestRenderTemplateHTTP(t *testing.T) {
	// http: identity (no shell quoting) — raw substitution into url/body.
	got := renderTemplate("https://x/submit?flag={flag}", map[string]any{"flag": "CTF{abc}"}, identity)
	if got != "https://x/submit?flag=CTF{abc}" {
		t.Fatalf("http render: %q", got)
	}
}

func TestHTTPProxyTransportExplicit(t *testing.T) {
	tr := (&Server{}).httpProxyTransport(context.Background(), httpExec{Proxy: "socks5://127.0.0.1:1080"})
	if tr == nil || tr.Proxy == nil {
		t.Fatal("explicit proxy did not produce a proxy transport")
	}
	req, err := http.NewRequest(http.MethodGet, "http://example.test/", nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := tr.Proxy(req)
	if err != nil || u == nil || u.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("proxy = %v, err = %v", u, err)
	}
}

func TestScalarStr(t *testing.T) {
	cases := []struct {
		v    any
		want string
		ok   bool
	}{
		{"hi", "hi", true},
		{true, "true", true},
		{float64(80), "80", true},   // integer-valued float → no decimal
		{float64(1.5), "1.5", true}, // real float
		{[]any{1, 2}, "", false},    // array → not scalar
		{map[string]any{}, "", false},
	}
	for _, c := range cases {
		got, ok := scalarStr(c.v)
		if ok != c.ok || (ok && got != c.want) {
			t.Fatalf("scalarStr(%v) = (%q,%v), want (%q,%v)", c.v, got, ok, c.want, c.ok)
		}
	}
}

func TestEnsureSchema(t *testing.T) {
	// empty → thin {args:string}
	m := ensureSchema(nil)
	props, _ := m["properties"].(map[string]any)
	if _, ok := props["args"]; !ok {
		t.Fatalf("empty schema should default to args: %v", m)
	}
	// non-empty → passthrough
	raw := json.RawMessage(`{"type":"object","properties":{"target":{"type":"string"}}}`)
	m2 := ensureSchema(raw)
	p2, _ := m2["properties"].(map[string]any)
	if _, ok := p2["target"]; !ok {
		t.Fatalf("non-empty schema should pass through: %v", m2)
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellQuote("a'b"); got != `'a'\''b'` {
		t.Fatalf("shellQuote(a'b) = %q", got)
	}
}

// TestExecPython runs a real Python script end-to-end: it must read params from
// stdin JSON and the mirrored env var, then print — verifying the whole script
// param-passing path. Skips if no python3.
func TestExecPython(t *testing.T) {
	interp, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	code := `import json,sys,os
a = json.load(sys.stdin)
print("stdin_target=" + a["target"])
print("env_target=" + os.environ.get("TOOL_TARGET",""))
print("port=" + str(a["port"]))
`
	out, err := execPython(context.Background(), interp, "test", code,
		map[string]any{"target": "example.com", "port": float64(8080)},
		t.TempDir(), nil, 10*time.Second)
	if err != nil {
		t.Fatalf("execPython error: %v", err)
	}
	for _, want := range []string{"stdin_target=example.com", "env_target=example.com", "port=8080"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

// TestScriptToolHostFallback forces a sandbox spawn failure and proves the
// script tool still runs on the host with a run-dir-relative interpreter path.
func TestScriptToolHostFallback(t *testing.T) {
	interp, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "docker")
	t.Setenv("ARTIFEX_SANDBOX_CLI", filepath.Join(t.TempDir(), "no-such-podman"))
	t.Setenv("ARTIFEX_SANDBOX_EGRESS_BIN", filepath.Join(t.TempDir(), "no-such-egress"))
	workDir := t.TempDir()
	code := `import json,sys,os
p = json.load(sys.stdin)
print("script-fallback-ok", p["x"], os.path.basename(os.getcwd()))`
	out, err := execPythonSandbox(context.Background(), interp, "fallback", code,
		map[string]any{"x": "yes"}, nil, workDir, 30*time.Second)
	if err != nil {
		t.Fatalf("execPythonSandbox: %v", err)
	}
	if !strings.Contains(out, "script-fallback-ok yes "+filepath.Base(workDir)) {
		t.Fatalf("script did not run in the run dir: %q", out)
	}
}

// TestRunHTTPTool functionally exercises the http executor against a local server:
// method/url/header/body templates are rendered from params, the request is sent,
// and the response status+body are returned. No recording proxy → s.m untouched.
func TestRunHTTPTool(t *testing.T) {
	var gotMethod, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	execRaw, _ := json.Marshal(map[string]any{
		"method":  "POST",
		"url":     srv.URL + "/submit?flag={flag}",
		"headers": map[string]string{"Authorization": "Bearer {token}"},
		"body":    `{"flag":"{flag}"}`,
	})
	res, err := (&Server{}).runHTTPTool(context.Background(), execRaw,
		map[string]any{"flag": "CTF{x}", "token": "sekret"}, nil)
	if err != nil {
		t.Fatalf("runHTTPTool: %v", err)
	}
	if res.IsError || len(res.Content) == 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	var out struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	_ = json.Unmarshal([]byte(res.Content[0].Text), &out)

	if gotMethod != "POST" {
		t.Fatalf("method: %q", gotMethod)
	}
	if gotAuth != "Bearer sekret" {
		t.Fatalf("header template not rendered: %q", gotAuth)
	}
	if gotBody != `{"flag":"CTF{x}"}` {
		t.Fatalf("body template not rendered: %q", gotBody)
	}
	if out.Status != 201 || !strings.Contains(out.Body, `"ok":true`) {
		t.Fatalf("response not captured: %+v", out)
	}
}

func TestDetectPython(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 unavailable")
	}
	if p := detectPython(); p == "" {
		t.Fatal("detectPython returned empty despite python3 on PATH")
	}
}

// The http tool must truncate an oversized response through norma's Capture, the
// same valve every other tool uses — a session with no OutputDir falls back to a
// head+tail cut, so a body far past the default cap comes back shortened.
func TestHTTPToolTruncatesLargeBody(t *testing.T) {
	big := strings.Repeat("x", 40000) // past Capture's 30000 default
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(big))
	}))
	defer srv.Close()

	execRaw, _ := json.Marshal(map[string]any{"method": "GET", "url": srv.URL})
	res, err := (&Server{}).runHTTPTool(context.Background(), execRaw, map[string]any{}, nil)
	if err != nil {
		t.Fatalf("runHTTPTool: %v", err)
	}
	out := res.Flatten()
	if len(out) >= 40000 {
		t.Fatalf("oversized http body was not truncated: len=%d", len(out))
	}
}

// The editor dry-run must never touch the server's project dir: it gets a
// throwaway run dir (so even host-mode code is isolated) and that dir plus its
// workdir-keyed sandbox session are released afterwards.
func TestRunTestToolUsesIsolatedWorkdir(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	before := sandbox.Default.Live()
	execRaw, _ := json.Marshal(map[string]any{"command": "pwd"})
	// A nil Manager: any s.m.dir dereference would panic, which is the point.
	res, err := (&Server{}).runTestTool(context.Background(), testToolReq{Kind: "command", Exec: execRaw})
	if err != nil {
		t.Fatalf("runTestTool: %v", err)
	}
	out := strings.TrimSpace(res.Flatten())
	if !strings.Contains(out, "artifex-tool-test-") {
		t.Fatalf("dry-run did not execute in a throwaway run dir: %q", out)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("run dir %s was not removed after the dry-run", out)
	}
	if after := sandbox.Default.Live(); after != before {
		t.Fatalf("sandbox sessions leaked: %d -> %d", before, after)
	}
}

func TestRunTestToolRejectsUnknownKind(t *testing.T) {
	res, err := (&Server{}).runTestTool(context.Background(), testToolReq{Kind: "nope"})
	if !errors.Is(err, errTestToolKind) {
		t.Fatalf("runTestTool(nope) error = %v, want %v", err, errTestToolKind)
	}
	if !res.IsError && res.Flatten() != "" {
		t.Fatalf("unexpected result for an unknown kind: %+v", res)
	}
}

// A symlinked .tools must not let a tool script be written outside the run dir.
func TestWriteToolScriptRejectsSymlinkedToolsDir(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	work := filepath.Join(base, "work")
	for _, d := range []string{outside, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(work, ".tools")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := writeToolScript(work, "probe", "print('escaped')\n"); err == nil {
		t.Fatal("writeToolScript followed a symlinked .tools out of the run dir")
	}
	ents, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("wrote %d file(s) outside the run dir", len(ents))
	}
}

// The same escape through the sandbox entry point must fail closed too.
func TestExecPythonSandboxRejectsSymlinkedToolsDir(t *testing.T) {
	interp, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	work := filepath.Join(base, "work")
	for _, d := range []string{outside, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(work, ".tools")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := execPythonSandbox(context.Background(), interp, "probe", "print('escaped')", nil, nil, work, 10*time.Second); err == nil {
		t.Fatal("execPythonSandbox followed a symlinked .tools out of the run dir")
	}
	ents, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("wrote %d file(s) outside the run dir", len(ents))
	}
}

func TestWriteToolScriptCreatesInsideWorkdir(t *testing.T) {
	work := t.TempDir()
	rel, err := writeToolScript(work, "probe", "print('ok')\n")
	if err != nil {
		t.Fatalf("writeToolScript: %v", err)
	}
	if !strings.HasPrefix(rel, ".tools/") || strings.Contains(rel, `\`) {
		t.Fatalf("script path %q is not run-dir relative", rel)
	}
	body, err := os.ReadFile(filepath.Join(work, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read script: %v", err)
	}
	if string(body) != "print('ok')\n" {
		t.Fatalf("script body = %q", body)
	}
	// A second write must not truncate the first one.
	rel2, err := writeToolScript(work, "probe", "print('two')\n")
	if err != nil {
		t.Fatalf("second writeToolScript: %v", err)
	}
	if rel == rel2 {
		t.Fatalf("writeToolScript reused the script name %q", rel)
	}
}
