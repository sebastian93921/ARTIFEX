package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func keyTestServer(t *testing.T) *Server {
	t.Helper()
	dsn := os.Getenv("ARTIFEX_PG_DSN")
	if dsn == "" {
		t.Skip("ARTIFEX_PG_DSN required for isolated integration tests")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" {
		t.Skip("API key integration tests require local PostgreSQL")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("apikey_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(`DROP DATABASE "` + name + `" WITH (FORCE)`); admin.Close() })
	u.Path = "/" + name
	t.Setenv("ARTIFEX_PG_DSN", u.String())
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatalf("isolated postgres required: %v", err)
	}
	t.Cleanup(func() { m.Close() })
	return &Server{m: m, engine: NewEngine(m), ctx: context.Background(), jwtKey: []byte("test-only-signing-key-32-bytes-long")}
}

func keyRequest(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestAPIKeyTaskIsolation(t *testing.T) {
	s := keyTestServer(t)
	h := s.Handler()
	jwtToken, _ := signJWT(s.jwtKey)
	keyResponse := keyRequest(t, h, "POST", "/api/api-keys", jwtToken, `{"scopes":["tasks:read","tasks:write"]}`)
	var k struct {
		Key string
		ID  int64
	}
	if err := json.Unmarshal(keyResponse.Body.Bytes(), &k); err != nil || k.Key == "" {
		t.Fatalf("key: %s", keyResponse.Body.String())
	}
	own, err := s.m.CreateTask("isolated fixture", "no scans", nil, 0, 600)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.m.CreateTask("hidden fixture", "no scans", nil, 0, 600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.m.pg.Exec(`UPDATE tasks SET owner='someone-else' WHERE id=$1`, other.ID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/tasks/" + own.ID, "/api/tasks/" + own.ID + "/status"} {
		w := keyRequest(t, h, "GET", path, k.Key, "")
		if w.Code != 200 {
			t.Fatalf("owned %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/api/tasks/" + other.ID, "/api/tasks/" + other.ID + "/status"} {
		w := keyRequest(t, h, "GET", path, k.Key, "")
		if w.Code != 404 {
			t.Fatalf("foreign %s: %d", path, w.Code)
		}
	}
	w := keyRequest(t, h, "GET", "/api/tasks", k.Key, "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "hidden fixture") {
		t.Fatalf("list exposes other owner: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/api/llm", "/api/tasks/" + own.ID + "/scope", "/api/stats", "/api/tasks/" + own.ID + "/coverage", "/api/tasks/categories"} {
		w = keyRequest(t, h, "GET", path, k.Key, "")
		if w.Code != 403 {
			t.Fatalf("key overreach %s: %d", path, w.Code)
		}
	}
	for _, method := range []string{"PATCH", "DELETE"} {
		w = keyRequest(t, h, method, "/api/tasks/"+own.ID, k.Key, "{}")
		if w.Code != 403 {
			t.Fatalf("key mutation: %d", w.Code)
		}
	}
	for _, path := range []string{"/api/tasks?token=" + k.Key, "/api/tasks"} {
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(&http.Cookie{Name: "artifex_token", Value: k.Key})
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("cookie/query key accepted: %d", w.Code)
		}
	}
	r := httptest.NewRequest("GET", "/api/tasks/"+own.ID+"/status", nil)
	r.Header.Set("X-API-Key", k.Key)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("X-API-Key: %d", w.Code)
	}
	r.Header.Del("X-API-Key")
	r.Header.Set("Authorization", k.Key)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("non-Bearer authorization accepted: %d", w.Code)
	}
	r.Header.Del("Authorization")
	r.Header.Set("X-API-Key", k.Key)
	r.Header.Set("Authorization", "Bearer "+jwtToken)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("mixed credentials: %d", w.Code)
	}
	w = keyRequest(t, h, "DELETE", "/api/api-keys/"+strconv.FormatInt(k.ID, 10), jwtToken, "")
	if w.Code != 200 {
		t.Fatalf("revoke: %d", w.Code)
	}
	w = keyRequest(t, h, "GET", "/api/tasks", k.Key, "")
	if w.Code != 401 {
		t.Fatalf("revoked key: %d", w.Code)
	}
	stored, err := s.m.pg.ListAPIKeys(context.Background(), "ARTIFEX")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range stored {
		if v.ID == k.ID {
			found = v.RevokedAt != nil
		}
	}
	if !found {
		t.Fatal("revocation not persisted")
	}
	var hash string
	if err := s.m.pg.QueryRow(`SELECT token_hash FROM api_keys WHERE id=$1`, k.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if hash == k.Key || len(hash) != 64 {
		t.Fatal("plaintext key stored")
	}
	expiredRaw := apiKeyPrefix + strings.Repeat("a", 64)
	past := time.Now().Add(-time.Hour)
	if _, err := s.m.pg.CreateAPIKey(context.Background(), apiKeyHash(expiredRaw), "ARTIFEX", "expired", []string{"tasks:read"}, &past); err != nil {
		t.Fatal(err)
	}
	w = keyRequest(t, h, "GET", "/api/tasks", expiredRaw, "")
	if w.Code != 401 {
		t.Fatalf("expired key: %d", w.Code)
	}
	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}
	w = keyRequest(t, h, "GET", "/api/tasks", k.Key, "")
	if w.Code != 503 {
		t.Fatalf("storage failure: %d", w.Code)
	}
}

func TestAPIKeyCreateTaskScopes(t *testing.T) {
	s := keyTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.ctx = ctx
	h := s.Handler()
	jwtToken, _ := signJWT(s.jwtKey)
	mint := func(scopes string) string {
		w := keyRequest(t, h, "POST", "/api/api-keys", jwtToken, `{"scopes":`+scopes+`}`)
		var k struct{ Key string }
		json.Unmarshal(w.Body.Bytes(), &k)
		if k.Key == "" {
			t.Fatalf("mint: %s", w.Body.String())
		}
		return k.Key
	}
	read := mint(`["tasks:read"]`)
	write := mint(`["tasks:write"]`)
	w := keyRequest(t, h, "POST", "/api/tasks", read, `{"description":"inert fixture"}`)
	if w.Code != 403 {
		t.Fatalf("read key created task: %d", w.Code)
	}
	w = keyRequest(t, h, "GET", "/api/tasks", write, "")
	if w.Code != 403 {
		t.Fatalf("write key read tasks: %d", w.Code)
	}
	for _, body := range []string{`{"owner":"other"}`, `{"source_task_ids":["1"]}`, `{"company_ids":[1]}`, `{"llm_profile_id":1}`, `{"intercept_rules":[]}`} {
		w = keyRequest(t, h, "POST", "/api/tasks", write, body)
		if w.Code != 400 {
			t.Fatalf("unsafe create accepted: %d %s", w.Code, w.Body.String())
		}
	}
	w = keyRequest(t, h, "POST", "/api/tasks", write, `{"name":"key fixture","description":"inert fixture","goal":"no network targets","coverage_enabled":false}`)
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var task struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	owned, err := s.m.pg.TaskOwnedBy(context.Background(), task.ID, "ARTIFEX")
	if err != nil || !owned {
		t.Fatalf("owner not bound: %v %v", owned, err)
	}
	w = keyRequest(t, h, "GET", "/api/tasks/"+task.ID+"/status", read, "")
	if w.Code != 200 {
		t.Fatalf("status: %d", w.Code)
	}
}

func TestAPIKeyLocalHTTPWithCurl(t *testing.T) {
	s := keyTestServer(t)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	jwtToken, _ := signJWT(s.jwtKey)
	w := keyRequest(t, s.Handler(), "POST", "/api/api-keys", jwtToken, `{"scopes":["tasks:read"]}`)
	var k struct{ Key string }
	if err := json.Unmarshal(w.Body.Bytes(), &k); err != nil || k.Key == "" {
		t.Fatal("mint failed")
	}
	task, err := s.m.CreateTask("curl fixture", "no scans", nil, 0, 600)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/tasks", "/api/tasks/" + task.ID, "/api/tasks/" + task.ID + "/status"} {
		cmd := exec.Command("curl", "--silent", "--show-error", "--fail", "--config", "-")
		cmd.Stdin = strings.NewReader("header = \"X-API-Key: " + k.Key + "\"\nurl = \"" + ts.URL + path + "\"\n")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("curl %s: %v", path, err)
		}
		if !json.Valid(out) {
			t.Fatalf("curl returned invalid JSON for %s", path)
		}
		t.Logf("curl GET %s: 200 JSON", path)
	}
}

func TestAPIKeyJWTSubjectAndExpiry(t *testing.T) {
	s := keyTestServer(t)
	h := s.Handler()
	for _, claims := range []jwt.RegisteredClaims{
		{Subject: "other", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))},
		{Subject: "ARTIFEX"},
		{Subject: "ARTIFEX", ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour))},
	} {
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.jwtKey)
		if err != nil {
			t.Fatal(err)
		}
		w := keyRequest(t, h, "POST", "/api/api-keys", token, `{"scopes":["tasks:read"]}`)
		if w.Code != 401 {
			t.Fatalf("untrusted identity minted key: %d", w.Code)
		}
	}
}

func TestAPIKeyManagementLifecycle(t *testing.T) {
	s := keyTestServer(t)
	h := s.Handler()
	jwtToken, _ := signJWT(s.jwtKey)
	w := keyRequest(t, h, "POST", "/api/api-keys", jwtToken, `{"name":"integration","scopes":["tasks:read"]}`)
	if w.Code != 201 {
		t.Fatalf("create key: %d %s", w.Code, w.Body.String())
	}
	var result struct {
		Key   string `json:"key"`
		ID    int64  `json:"id"`
		Owner string `json:"owner"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Key == "" || result.ID == 0 || result.Owner != "ARTIFEX" {
		t.Fatalf("bad key metadata: %s", w.Body.String())
	}
	w = keyRequest(t, h, "GET", "/api/api-keys", jwtToken, "")
	if w.Code != 200 || strings.Contains(w.Body.String(), result.Key) || strings.Contains(w.Body.String(), "token_hash") {
		t.Fatalf("list leaked key or failed: %d %s", w.Code, w.Body.String())
	}
	for _, body := range []string{`{"owner":"other","scopes":["tasks:read"]}`, `{"scopes":["admin"]}`, `{"scopes":[]}`, `{"scopes":["tasks:read"],"expires_at":"2000-01-01T00:00:00Z"}`} {
		w = keyRequest(t, h, "POST", "/api/api-keys", jwtToken, body)
		if w.Code != 400 {
			t.Fatalf("invalid create accepted: %d %s", w.Code, w.Body.String())
		}
	}
	w = keyRequest(t, h, "GET", "/api/api-keys", result.Key, "")
	if w.Code != 403 {
		t.Fatalf("key management by key: %d", w.Code)
	}
	w = keyRequest(t, h, "POST", "/api/api-keys", "", `{"scopes":["tasks:read"]}`)
	if w.Code != 401 {
		t.Fatalf("anonymous management: %d", w.Code)
	}
}

// TestAPIKeyFindingOwnershipIsolation covers the exploration finding surface an
// mcp:read key can reach. List, detail, ?task= and ?task_id= stay inside the key
// owner's tasks, and a finding without a task (never assigned, or retained after
// its task was deleted) carries no ownership metadata, so a key never reads it.
func TestAPIKeyFindingOwnershipIsolation(t *testing.T) {
	s := keyTestServer(t)
	h := s.Handler()
	jwtToken, _ := signJWT(s.jwtKey)
	w := keyRequest(t, h, "POST", "/api/api-keys", jwtToken, `{"scopes":["mcp:read"]}`)
	var k struct{ Key string }
	if err := json.Unmarshal(w.Body.Bytes(), &k); err != nil || k.Key == "" {
		t.Fatalf("key: %d %s", w.Code, w.Body.String())
	}
	own, err := s.m.CreateTask("owned findings fixture", "no scans", nil, 0, 600)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := s.m.CreateTask("foreign findings fixture", "no scans", nil, 0, 600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.pg.Exec(`UPDATE tasks SET owner='someone-else' WHERE id=$1`, foreign.ID); err != nil {
		t.Fatal(err)
	}
	ownID, _ := strconv.ParseInt(own.ID, 10, 64)
	foreignID, _ := strconv.ParseInt(foreign.ID, 10, 64)
	add := func(taskID int64, name string) int64 {
		t.Helper()
		id, err := s.m.pg.AddFinding(taskID, 0, "api-key-owner", name, "high", "summary", "evidence", "apikey-owner-test", nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	add(ownID, "owned finding")
	add(foreignID, "foreign finding")
	unassigned := add(0, "unassigned finding")

	// Paginated list.
	w = keyRequest(t, h, "GET", "/api/exploration/findings?page=1&limit=20", k.Key, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "owned finding") {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "foreign finding") || strings.Contains(w.Body.String(), "unassigned finding") {
		t.Fatalf("list leaked another owner: %s", w.Body.String())
	}
	// Raw dashboard array (no page/limit) is the same surface.
	w = keyRequest(t, h, "GET", "/api/exploration/findings", k.Key, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "owned finding") ||
		strings.Contains(w.Body.String(), "foreign finding") || strings.Contains(w.Body.String(), "unassigned finding") {
		t.Fatalf("raw list: %d %s", w.Code, w.Body.String())
	}
	// Task-node view and the standalone task filter both refuse a foreign task.
	for _, path := range []string{
		"/api/exploration/findings?task=" + foreign.ID,
		"/api/exploration/findings?page=1&limit=20&task_id=" + foreign.ID,
	} {
		if w = keyRequest(t, h, "GET", path, k.Key, ""); w.Code != 404 {
			t.Fatalf("foreign %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{
		"/api/exploration/findings?task=" + own.ID,
		"/api/exploration/findings?page=1&limit=20&task_id=" + own.ID,
	} {
		if w = keyRequest(t, h, "GET", path, k.Key, ""); w.Code != 200 {
			t.Fatalf("owned %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	// Detail by id.
	detail := func(id int64, query string) *httptest.ResponseRecorder {
		return keyRequest(t, h, "GET", "/api/exploration/findings/"+strconv.FormatInt(id, 10)+query, k.Key, "")
	}
	if w = detail(ownID, ""); w.Code != 200 {
		t.Fatalf("owned detail: %d %s", w.Code, w.Body.String())
	}
	if w = detail(foreignID, ""); w.Code != 404 {
		t.Fatalf("foreign detail: %d %s", w.Code, w.Body.String())
	}
	if w = detail(unassigned, ""); w.Code != 404 {
		t.Fatalf("unassigned detail: %d %s", w.Code, w.Body.String())
	}
	// context_task probes task provenance, so it is ownership-checked too.
	if w = detail(ownID, "?context_task="+foreign.ID); w.Code != 404 {
		t.Fatalf("foreign context_task: %d %s", w.Code, w.Body.String())
	}
	if w = detail(ownID, "?context_task="+own.ID); w.Code != 200 {
		t.Fatalf("owned context_task: %d %s", w.Code, w.Body.String())
	}
}

// TestAPIKeyUpdateFindingStatus covers the MCP write surface: a write-scoped
// key changes status with an audit reason, a stale expectation conflicts, and
// read-only keys cannot reach the route.
func TestAPIKeyUpdateFindingStatus(t *testing.T) {
	s := keyTestServer(t)
	h := s.Handler()
	jwtToken, _ := signJWT(s.jwtKey)
	w := keyRequest(t, h, "POST", "/api/api-keys", jwtToken, `{"scopes":["mcp:read","mcp:write"]}`)
	var k struct{ Key string }
	if err := json.Unmarshal(w.Body.Bytes(), &k); err != nil || k.Key == "" {
		t.Fatalf("key: %d %s", w.Code, w.Body.String())
	}
	task, err := s.m.CreateTask("mcp status fixture", "no scans", nil, 0, 600)
	if err != nil {
		t.Fatal(err)
	}
	fid, err := s.m.pg.AddFinding(0, 0, "mcp-status", "MCP status finding", "high", "summary", "evidence", "mcp-status-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	taskID, _ := strconv.ParseInt(task.ID, 10, 64)
	if _, err := s.m.pg.Exec(`UPDATE findings SET task_id=$1 WHERE id=$2`, taskID, fid); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/exploration/findings/%d/status", fid)
	w = keyRequest(t, h, "PATCH", path, k.Key, `{"status":"confirmed","reason":"verified during triage","expected_status":"pending"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"confirmed"`) {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	if got := findingStatus(t, s, fid); got != "confirmed" {
		t.Fatalf("status = %q", got)
	}
	w = keyRequest(t, h, "PATCH", path, k.Key, `{"status":"fixed","reason":"stale guard","expected_status":"pending"}`)
	if w.Code != 409 {
		t.Fatalf("stale expectation: %d %s", w.Code, w.Body.String())
	}
	if got := findingStatus(t, s, fid); got != "confirmed" {
		t.Fatalf("conflict changed status: %q", got)
	}
	if w = keyRequest(t, h, "PATCH", path, k.Key, `{"status":"fixed"}`); w.Code != 400 {
		t.Fatalf("missing reason: %d %s", w.Code, w.Body.String())
	}
	for _, body := range []string{
		`{"status":"not-a-status","reason":"evidence"}`,
		`{"status":"fixed","reason":"   "}`,
		`{"status":"fixed","reason":"\u0000"}`,
		`{"status":"fixed","reason":"evidence\u0007"}`,
		`{"status":"fixed","reason":"evidence","expected_status":"not-a-status"}`,
		`{"status":"fixed","reason":"evidence","expected_status":""}`,
		`{"status":"fixed","reason":"evidence","expected_status":"   "}`,
		`{"status":"fixed","reason":"evidence","expected_status":null}`,
		`{"status":"fixed","reason":"evidence","extra":true}`,
		`{"status":"fixed","reason":"evidence"} {}`,
	} {
		if w = keyRequest(t, h, "PATCH", path, k.Key, body); w.Code != 400 {
			t.Fatalf("invalid body %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if got := findingStatus(t, s, fid); got != "confirmed" {
		t.Fatalf("invalid input changed status: %q", got)
	}
	tooLong := fmt.Sprintf(`{"status":"fixed","reason":%q}`, strings.Repeat("x", maxFindingStatusReasonRunes+1))
	if w = keyRequest(t, h, "PATCH", path, k.Key, tooLong); w.Code != 400 {
		t.Fatalf("long reason: %d %s", w.Code, w.Body.String())
	}
	oversized := fmt.Sprintf(`{"status":"fixed","reason":%q}`, strings.Repeat("x", maxFindingStatusBodyBytes+1))
	if w = keyRequest(t, h, "PATCH", path, k.Key, oversized); w.Code != 413 {
		t.Fatalf("oversized body: %d %s", w.Code, w.Body.String())
	}
	trailingOversized := `{"status":"fixed","reason":"evidence"}` + strings.Repeat(" ", maxFindingStatusBodyBytes)
	if w = keyRequest(t, h, "PATCH", path, k.Key, trailingOversized); w.Code != 413 {
		t.Fatalf("oversized trailing body: %d %s", w.Code, w.Body.String())
	}
	unassignedID, err := s.m.pg.AddFinding(0, 0, "mcp-status", "Unassigned MCP status finding", "high", "summary", "evidence", "mcp-status-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if w = keyRequest(t, h, "PATCH", fmt.Sprintf("/api/exploration/findings/%d/status", unassignedID), k.Key, `{"status":"fixed","reason":"evidence"}`); w.Code != 404 {
		t.Fatalf("unassigned finding: %d %s", w.Code, w.Body.String())
	}
	nonCanonical := fmt.Sprintf("/api/exploration/findings/0%d/status", fid)
	if w = keyRequest(t, h, "PATCH", nonCanonical, k.Key, `{"status":"fixed","reason":"evidence"}`); w.Code != 403 {
		t.Fatalf("non-canonical API-key id: %d %s", w.Code, w.Body.String())
	}
	if w = keyRequest(t, h, "PATCH", nonCanonical, jwtToken, `{"status":"fixed","reason":"evidence"}`); w.Code != 400 {
		t.Fatalf("non-canonical id: %d %s", w.Code, w.Body.String())
	}
	readKey := keyRequest(t, h, "POST", "/api/api-keys", jwtToken, `{"scopes":["mcp:read"]}`)
	var rk struct{ Key string }
	if err := json.Unmarshal(readKey.Body.Bytes(), &rk); err != nil || rk.Key == "" {
		t.Fatalf("read key: %d %s", readKey.Code, readKey.Body.String())
	}
	if w = keyRequest(t, h, "PATCH", path, rk.Key, `{"status":"fixed","reason":"read only"}`); w.Code != 403 {
		t.Fatalf("read-only key: %d %s", w.Code, w.Body.String())
	}
}

// TestAPIKeyDeleteLifecycle covers the permanent delete route: the row and its
// credential disappear at once, already-revoked keys stay deletable, and only
// the administrator JWT may call it.
func TestAPIKeyDeleteLifecycle(t *testing.T) {
	s := keyTestServer(t)
	h := s.Handler()
	jwtToken, _ := signJWT(s.jwtKey)
	create := func(name string) (int64, string) {
		t.Helper()
		w := keyRequest(t, h, "POST", "/api/api-keys", jwtToken, `{"name":"`+name+`","scopes":["tasks:read"]}`)
		if w.Code != 201 {
			t.Fatalf("create %s: %d %s", name, w.Code, w.Body.String())
		}
		var result struct {
			ID  int64  `json:"id"`
			Key string `json:"key"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.ID == 0 || result.Key == "" {
			t.Fatalf("create %s: %v %s", name, err, w.Body.String())
		}
		return result.ID, result.Key
	}
	listed := func(name string) bool {
		t.Helper()
		w := keyRequest(t, h, "GET", "/api/api-keys", jwtToken, "")
		if w.Code != 200 {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
		var result struct {
			Keys []struct{ Name string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		for _, k := range result.Keys {
			if k.Name == name {
				return true
			}
		}
		return false
	}
	deletePath := func(id int64) string { return "/api/api-keys/" + strconv.FormatInt(id, 10) + "/permanent" }

	// An active key stops authenticating the moment it is deleted.
	activeID, activeKey := create("delete-active")
	if w := keyRequest(t, h, "GET", "/api/tasks", activeKey, ""); w.Code != 200 {
		t.Fatalf("new key unusable: %d %s", w.Code, w.Body.String())
	}
	if w := keyRequest(t, h, "DELETE", deletePath(activeID), jwtToken, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"deleted":true`) {
		t.Fatalf("delete active: %d %s", w.Code, w.Body.String())
	}
	if w := keyRequest(t, h, "GET", "/api/tasks", activeKey, ""); w.Code != 401 {
		t.Fatalf("deleted key still authenticates: %d %s", w.Code, w.Body.String())
	}
	if listed("delete-active") {
		t.Fatal("deleted key still listed")
	}

	// Revocation keeps the audit row; permanent delete then removes it.
	revokedID, revokedKey := create("delete-revoked")
	if w := keyRequest(t, h, "DELETE", "/api/api-keys/"+strconv.FormatInt(revokedID, 10), jwtToken, ""); w.Code != 200 {
		t.Fatalf("revoke: %d %s", w.Code, w.Body.String())
	}
	if !listed("delete-revoked") {
		t.Fatal("revoked key missing from audit list")
	}
	if w := keyRequest(t, h, "DELETE", deletePath(revokedID), jwtToken, ""); w.Code != 200 {
		t.Fatalf("delete revoked: %d %s", w.Code, w.Body.String())
	}
	if listed("delete-revoked") {
		t.Fatal("revoked key still listed after delete")
	}
	if w := keyRequest(t, h, "GET", "/api/tasks", revokedKey, ""); w.Code != 401 {
		t.Fatalf("deleted revoked key still authenticates: %d %s", w.Code, w.Body.String())
	}

	// Missing and malformed IDs report 404.
	for _, p := range []string{deletePath(activeID), deletePath(revokedID), "/api/api-keys/abc/permanent", "/api/api-keys/0/permanent", "/api/api-keys/999999/permanent"} {
		if w := keyRequest(t, h, "DELETE", p, jwtToken, ""); w.Code != 404 {
			t.Fatalf("missing %s: %d %s", p, w.Code, w.Body.String())
		}
	}

	// Management authorization: keys cannot delete keys, anonymously is 401.
	guardID, guardKey := create("delete-guard")
	if w := keyRequest(t, h, "DELETE", deletePath(guardID), guardKey, ""); w.Code != 403 {
		t.Fatalf("key deleted keys: %d %s", w.Code, w.Body.String())
	}
	r := httptest.NewRequest("DELETE", deletePath(guardID), nil)
	r.Header.Set("X-API-Key", guardKey)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("X-API-Key deleted keys: %d %s", w.Code, w.Body.String())
	}
	if w = keyRequest(t, h, "DELETE", deletePath(guardID), "", ""); w.Code != 401 {
		t.Fatalf("anonymous delete: %d %s", w.Code, w.Body.String())
	}
	if !listed("delete-guard") {
		t.Fatal("guarded key disappeared without authorization")
	}
	if w = keyRequest(t, h, "GET", "/api/tasks", guardKey, ""); w.Code != 200 {
		t.Fatalf("guard key no longer authenticates: %d %s", w.Code, w.Body.String())
	}
}
