package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// mcpTestServer is a keyTestServer with the /mcp gateway pointed at a fake
// runtime on loopback.
func mcpTestServer(t *testing.T) (*Server, http.Handler, *runtimeRecorder) {
	t.Helper()
	s := keyTestServer(t)
	rec := &runtimeRecorder{headers: make(chan http.Header, 8), bodies: make(chan string, 8)}
	runtime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		select {
		case rec.headers <- r.Header.Clone():
		default:
		}
		select {
		case rec.bodies <- string(body):
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"fake"}}}`))
	}))
	t.Cleanup(runtime.Close)
	t.Setenv("ARTIFEX_MCP_URL", runtime.URL)
	return s, s.Handler(), rec
}

type runtimeRecorder struct {
	headers chan http.Header
	bodies  chan string
}

func mintKey(t *testing.T, h http.Handler, s *Server, scopes string) (string, int64) {
	t.Helper()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	w := keyRequest(t, h, "POST", "/api/api-keys", token, `{"scopes":`+scopes+`}`)
	var minted struct {
		Key string `json:"key"`
		ID  int64  `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &minted); err != nil || minted.Key == "" {
		t.Fatalf("mint %s: %d %s", scopes, w.Code, w.Body.String())
	}
	return minted.Key, minted.ID
}

func mcpRequest(h http.Handler, method, authorization, scopes string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	r.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	if scopes != "" {
		r.Header.Set("X-Artifex-Mcp-Scopes", scopes)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestMCPGatewayRequiresReadScopeAndForwardsTheCallersKey(t *testing.T) {
	s, h, rec := mcpTestServer(t)
	write, _ := mintKey(t, h, s, `["mcp:read","mcp:write"]`)
	read, _ := mintKey(t, h, s, `["mcp:read"]`)
	tasksOnly, _ := mintKey(t, h, s, `["tasks:read"]`)
	jwt, _ := signJWT(s.jwtKey)

	for _, tc := range []struct {
		name          string
		authorization string
		want          int
	}{
		{"missing credential", "", 401},
		{"admin JWT", "Bearer " + jwt, 401},
		{"malformed key", "Bearer " + apiKeyPrefix + strings.Repeat("a", 63), 401},
		{"unknown key", "Bearer " + apiKeyPrefix + strings.Repeat("a", 64), 401},
		{"tasks-only key", "Bearer " + tasksOnly, 403},
	} {
		if w := mcpRequest(h, "POST", tc.authorization, ""); w.Code != tc.want {
			t.Fatalf("%s: got %d want %d (%s)", tc.name, w.Code, tc.want, w.Body.String())
		}
	}

	if w := mcpRequest(h, "POST", "Bearer "+read, ""); w.Code != 200 {
		t.Fatalf("canonical /mcp: %d", w.Code)
	}
	<-rec.headers
	// The trailing-slash form is served directly instead of a redirect that
	// would drop the POST body.
	slash := httptest.NewRequest("POST", "/mcp/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	slash.Header.Set("Authorization", "Bearer "+read)
	slashRec := httptest.NewRecorder()
	h.ServeHTTP(slashRec, slash)
	if slashRec.Code != 200 {
		t.Fatalf("/mcp/ redirect or failure: %d", slashRec.Code)
	}
	<-rec.headers

	// A caller-supplied scope header is replaced, never trusted.
	if w := mcpRequest(h, "POST", "Bearer "+read, "mcp:read,mcp:write"); w.Code != 200 {
		t.Fatalf("read key: %d %s", w.Code, w.Body.String())
	}
	got := <-rec.headers
	if got.Get("X-Artifex-Mcp-Scopes") != "mcp:read" {
		t.Fatalf("read scopes leaked: %q", got.Get("X-Artifex-Mcp-Scopes"))
	}
	if got.Get("Authorization") != "Bearer "+read {
		t.Fatalf("caller key not forwarded: %q", got.Get("Authorization"))
	}

	if w := mcpRequest(h, "POST", "Bearer "+write, ""); w.Code != 200 {
		t.Fatalf("write key: %d %s", w.Code, w.Body.String())
	}
	if got := <-rec.headers; got.Get("X-Artifex-Mcp-Scopes") != "mcp:read,mcp:write" {
		t.Fatalf("write scopes: %q", got.Get("X-Artifex-Mcp-Scopes"))
	}

	// X-API-Key is not an MCP credential, and neither header is passed through.
	keyHeader := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{}`))
	keyHeader.Header.Set("X-API-Key", read)
	keyRec := httptest.NewRecorder()
	h.ServeHTTP(keyRec, keyHeader)
	if keyRec.Code != 401 {
		t.Fatalf("X-API-Key accepted on /mcp: %d", keyRec.Code)
	}
}

func TestMCPGatewayRejectsOversizedRequestsAndUnreachableRuntime(t *testing.T) {
	s, h, _ := mcpTestServer(t)
	read, _ := mintKey(t, h, s, `["mcp:read"]`)

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"padding":"` + strings.Repeat("x", mcpMaxRequestBytes) + `"}}`
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+read)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatalf("oversized body: %d", w.Code)
	}

	t.Setenv("ARTIFEX_MCP_URL", "http://127.0.0.1:1") // nothing listens there
	if w := mcpRequest(h, "POST", "Bearer "+read, ""); w.Code != 502 {
		t.Fatalf("unreachable runtime: %d %s", w.Code, w.Body.String())
	}
}

func TestMCPGatewayRefusesNonLoopbackRuntimeConfiguration(t *testing.T) {
	s, h, _ := mcpTestServer(t)
	read, _ := mintKey(t, h, s, `["mcp:read"]`)
	for _, target := range []string{"http://10.0.0.5:8790", "https://127.0.0.1:8790", "http://127.0.0.1:8790/mcp", "http://user:pw@127.0.0.1:8790"} {
		t.Setenv("ARTIFEX_MCP_URL", target)
		if w := mcpRequest(h, "POST", "Bearer "+read, ""); w.Code != 503 {
			t.Fatalf("%s accepted: %d", target, w.Code)
		}
	}
}

// The official clients cancel a running tool call with notifications/cancelled
// on a fresh POST; the gateway must forward that frame (and the caller's key)
// untouched so the runtime can abort the backend call it still owns.
func TestMCPGatewayForwardsCancellationNotifications(t *testing.T) {
	s, h, rec := mcpTestServer(t)
	read, _ := mintKey(t, h, s, `["mcp:read"]`)
	frame := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7,"reason":"user"}}`
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(frame))
	r.Header.Set("Authorization", "Bearer "+read)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("notification: %d %s", w.Code, w.Body.String())
	}
	if body := <-rec.bodies; body != frame {
		t.Fatalf("cancel frame altered: %q", body)
	}
	if got := <-rec.headers; got.Get("Authorization") != "Bearer "+read {
		t.Fatalf("cancel frame lost the caller key: %q", got.Get("Authorization"))
	}
}

func TestAPIKeyMCPScopeMatrix(t *testing.T) {
	s := keyTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.ctx = ctx
	h := s.Handler()
	read, _ := mintKey(t, h, s, `["mcp:read"]`)
	write, _ := mintKey(t, h, s, `["mcp:read","mcp:write"]`)
	tasksRead, _ := mintKey(t, h, s, `["tasks:read"]`)

	// Creation rules: mcp:write needs mcp:read; unknown and duplicate scopes fail.
	jwt, _ := signJWT(s.jwtKey)
	for _, body := range []string{`{"scopes":["mcp:write"]}`, `{"scopes":["mcp:read","mcp:read"]}`,
		`{"scopes":["mcp:admin"]}`, `{"scopes":["tasks:read","tasks:write","mcp:read","mcp:write","mcp:read"]}`} {
		if w := keyRequest(t, h, "POST", "/api/api-keys", jwt, body); w.Code != 400 {
			t.Fatalf("invalid scope set accepted (%s): %d %s", body, w.Code, w.Body.String())
		}
	}

	task, err := s.m.CreateTask("mcp fixture", "no scans", nil, 0, 600)
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	finding, err := s.m.pg.AddFinding(taskID, 0, "fixture", "mcp fixture", "low", "SIMULATED", "SIMULATED", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}

	// mcp:read reaches the extra coverage and findings routes but cannot write.
	for _, path := range []string{
		"/api/tasks", "/api/tasks/" + task.ID, "/api/tasks/" + task.ID + "/coverage",
		"/api/exploration/findings", "/api/exploration/findings/" + strconv.FormatInt(finding, 10),
	} {
		if w := keyRequest(t, h, "GET", path, read, ""); w.Code != 200 {
			t.Fatalf("mcp:read %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	if w := keyRequest(t, h, "POST", "/api/tasks", read, `{"description":"inert","goal":"inert"}`); w.Code != 403 {
		t.Fatalf("mcp:read created a task: %d", w.Code)
	}
	if w := keyRequest(t, h, "POST", "/api/tasks/"+task.ID+"/control", read, `{"action":"pause"}`); w.Code != 403 {
		t.Fatalf("mcp:read controlled a task: %d", w.Code)
	}

	// mcp:write covers creation and control.
	if w := keyRequest(t, h, "POST", "/api/tasks", write, `{"name":"mcp","description":"inert fixture","goal":"no targets"}`); w.Code != 201 {
		t.Fatalf("mcp:write create: %d %s", w.Code, w.Body.String())
	}
	if w := keyRequest(t, h, "POST", "/api/tasks/"+task.ID+"/control", write, `{"action":"pause"}`); w.Code != 200 {
		t.Fatalf("mcp:write control: %d %s", w.Code, w.Body.String())
	}

	// Existing tasks:* keys keep exactly their old surface: no findings, no
	// coverage and no control.
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/exploration/findings"},
		{"GET", "/api/tasks/" + task.ID + "/coverage"},
		{"POST", "/api/tasks/" + task.ID + "/control"},
	} {
		if w := keyRequest(t, h, tc.method, tc.path, tasksRead, `{"action":"pause"}`); w.Code != 403 {
			t.Fatalf("tasks:read gained %s %s: %d", tc.method, tc.path, w.Code)
		}
	}
	if w := keyRequest(t, h, "GET", "/api/tasks", tasksRead, ""); w.Code != 200 {
		t.Fatalf("tasks:read lost task listing: %d", w.Code)
	}

	// Findings routes are not task-scoped: an unknown finding is a plain 404,
	// not a task-ownership failure that hides existence.
	if w := keyRequest(t, h, "GET", "/api/exploration/findings/999999999", read, ""); w.Code != 404 {
		t.Fatalf("unknown finding: %d %s", w.Code, w.Body.String())
	}
}

// TestMCPGatewayProvesItselfToTheRuntime is the M5 defense-in-depth regression: a
// configured loopback secret is attached to every proxied request and a
// caller-supplied value is overwritten, so a local process cannot drive the
// runtime directly.
func TestMCPGatewayProvesItselfToTheRuntime(t *testing.T) {
	s, h, rec := mcpTestServer(t)
	read, _ := mintKey(t, h, s, `["mcp:read"]`)
	secret := strings.Repeat("ab", 32)
	path := filepath.Join(t.TempDir(), "mcp.secret")
	if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTIFEX_MCP_LOCAL_SECRET_FILE", path)

	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+read)
	r.Header.Set(mcpLocalSecretHeader, "caller-supplied")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("gateway: %d %s", w.Code, w.Body.String())
	}
	forwarded := <-rec.headers
	if got := forwarded.Get(mcpLocalSecretHeader); got != secret {
		t.Fatalf("forwarded loopback secret = %q, want the configured value", got)
	}
}
