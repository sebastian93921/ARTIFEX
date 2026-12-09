package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestAgentAdapterE2E exercises the remote MCP runtime (official Streamable
// HTTP client) and the Pi extension against the real HTTP handler and
// PostgreSQL. Opt-in because it needs npm ci in adapters/agent.
func TestAgentAdapterE2E(t *testing.T) {
	if os.Getenv("ARTIFEX_ADAPTER_E2E") != "1" {
		t.Skip("opt in with ARTIFEX_ADAPTER_E2E=1 and a disposable artifex_adapter_* database")
	}
	// Fail closed: never initialize/migrate the caller's normal application database.
	config, err := pgx.ParseConfig(os.Getenv("ARTIFEX_PG_DSN"))
	if err != nil || !strings.HasPrefix(config.Database, "artifex_adapter_") {
		t.Fatal("ARTIFEX_PG_DSN must explicitly select a disposable artifex_adapter_* database")
	}
	for _, key := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "ARTIFEX_LLM_PROVIDER"} {
		t.Setenv(key, "")
	}
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	var database string
	if err := m.pg.QueryRow("SELECT current_database()").Scan(&database); err != nil || !strings.HasPrefix(database, "artifex_adapter_") {
		t.Fatalf("expected isolated database, got %q: %v", database, err)
	}
	// Only a fresh disposable fixture is accepted; no stored providers or external MCP calls.
	var profiles int
	if err := m.pg.QueryRow("SELECT count(*) FROM llm_profiles").Scan(&profiles); err != nil || profiles != 0 {
		t.Fatalf("fixture must have no LLM profiles: count=%d err=%v", profiles, err)
	}
	if _, err := m.pg.Exec("UPDATE mcp_servers SET enabled=false"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	s := New(ctx, m, dir, dir, dir)
	httpServer := httptest.NewServer(s.Handler())
	defer httpServer.Close()

	const password = "artifex-adapter-disposable-test"
	response, err := http.Post(httpServer.URL+"/api/auth/init", "application/json", strings.NewReader(`{"password":"`+password+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("fixture initialization: HTTP %d", response.StatusCode)
	}
	jwtToken, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	mint := func(scopes string) (string, int64) {
		w := keyRequest(t, h, "POST", "/api/api-keys", jwtToken, `{"scopes":`+scopes+`}`)
		var minted struct {
			Key string `json:"key"`
			ID  int64  `json:"id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &minted); err != nil || minted.Key == "" {
			t.Fatalf("mint %s: %d %s", scopes, w.Code, w.Body.String())
		}
		return minted.Key, minted.ID
	}
	writeKey, _ := mint(`["mcp:read","mcp:write"]`)
	readKey, _ := mint(`["mcp:read"]`)
	tasksOnlyKey, _ := mint(`["tasks:read"]`)
	revokedKey, revokedID := mint(`["mcp:read"]`)
	if w := keyRequest(t, h, "DELETE", "/api/api-keys/"+strconv.FormatInt(revokedID, 10), jwtToken, ""); w.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", w.Code, w.Body.String())
	}
	expiredKey, _ := mint(`["mcp:read"]`)
	past := time.Now().Add(-time.Hour)
	// A key that authenticated once and has since expired is the interesting case.
	if _, err := m.pg.ExecContext(ctx, `UPDATE api_keys SET expires_at=$1 WHERE token_hash=$2`, past, apiKeyHash(expiredKey)); err != nil {
		t.Fatal(err)
	}
	invalidKey := apiKeyPrefix + strings.Repeat("f", 64)

	foreign, err := m.CreateTask("foreign fixture", "no scans", nil, 0, 600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.ExecContext(ctx, `UPDATE tasks SET owner='someone-else' WHERE id=$1`, foreign.ID); err != nil {
		t.Fatal(err)
	}
	// The readable finding belongs to an ARTIFEX-owned task: exploration findings
	// are owner-scoped for API keys, so an unassigned fixture would 404 by design.
	owned, err := m.CreateTask("adapter fixture task", "no scans", nil, 0, 600)
	if err != nil {
		t.Fatal(err)
	}
	ownedID, err := strconv.ParseInt(owned.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	findingID, err := m.pg.AddFinding(ownedID, 0, "fixture", "adapter fixture", "high", "SIMULATED adapter finding", "SIMULATED local evidence; no target was tested.", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	foreignID, err := strconv.ParseInt(foreign.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	foreignFindingID, err := m.pg.AddFinding(foreignID, 0, "fixture", "foreign adapter fixture", "high", "SIMULATED foreign finding", "SIMULATED foreign evidence", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Start the MCP runtime on an ephemeral loopback port and point /mcp at it.
	runtimeCtx, stopRuntime := context.WithCancel(ctx)
	defer stopRuntime()
	sidecar := exec.CommandContext(runtimeCtx, "node", "src/bin.js")
	sidecar.Dir = "../adapters/agent"
	sidecar.Env = append(os.Environ(), "ARTIFEX_URL="+httpServer.URL, "ARTIFEX_MCP_ADDR=127.0.0.1:0",
		"ARTIFEX_LANGUAGE=en", "ARTIFEX_TIMEOUT_MS=30000")
	stdout, err := sidecar.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	sidecar.Stderr = os.Stderr
	if err := sidecar.Start(); err != nil {
		t.Fatalf("start MCP runtime: %v", err)
	}
	lines := bufio.NewScanner(stdout)
	ready := make(chan string, 1)
	go func() {
		for lines.Scan() {
			if address, ok := strings.CutPrefix(lines.Text(), "artifex-mcp listening on "); ok {
				ready <- address
			}
		}
		close(ready)
	}()
	select {
	case address, ok := <-ready:
		if !ok {
			t.Fatal("MCP runtime exited before reporting its address")
		}
		t.Setenv("ARTIFEX_MCP_URL", address)
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the MCP runtime")
	}

	keys, err := json.Marshal(map[string]string{
		"write": writeKey, "read": readKey, "tasksOnly": tasksOnlyKey,
		"revoked": revokedKey, "expired": expiredKey, "invalid": invalidKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	commandCtx, stop := context.WithTimeout(ctx, 120*time.Second)
	defer stop()
	command := exec.CommandContext(commandCtx, "node", "--test", "../adapters/agent/test/e2e.test.js")
	command.Env = append(os.Environ(), "ARTIFEX_E2E_URL="+httpServer.URL,
		"ARTIFEX_E2E_KEYS="+string(keys), "ARTIFEX_E2E_PASSWORD="+password,
		"ARTIFEX_E2E_FINDING_ID="+strconv.FormatInt(findingID, 10),
		"ARTIFEX_E2E_FOREIGN_FINDING_ID="+strconv.FormatInt(foreignFindingID, 10),
		"ARTIFEX_E2E_FOREIGN_TASK_ID="+foreign.ID)
	output, err := command.CombinedOutput()
	t.Log(string(output))
	if err != nil {
		t.Fatalf("adapter E2E failed: %v", err)
	}
}
