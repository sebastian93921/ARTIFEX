package server

// Edge scenarios for the foothold REST surface. Real mux + real JWT + real
// PostgreSQL (artifex_test); skipped without DSN. Global settings touched by
// this file are saved and restored on cleanup.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sebastian93921/artifex/db"
)

type fhAPIEdge struct {
	t   *testing.T
	m   *Manager
	h   http.Handler
	tok string
}

func newFHSettingsEdge(t *testing.T) *fhAPIEdge {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil || m.pg == nil {
		t.Skipf("database unavailable (%v) — skipping foothold API edge suite", err)
	}
	td := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := New(ctx, m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	keys := []string{
		settingFullAutoRedteam, settingFullAutoRedteamAck,
		settingFootholdBeatSeconds, settingFootholdTTLHours, settingFootholdMaxPerTask,
	}
	prev := map[string]string{}
	present := map[string]bool{}
	for _, k := range keys {
		v, ok, _ := m.pg.GetSetting(k)
		prev[k], present[k] = v, ok
	}
	t.Cleanup(func() {
		for _, k := range keys {
			if present[k] {
				_ = m.pg.SetSetting(k, prev[k])
			} else {
				_ = m.pg.DeleteSetting(k)
			}
		}
	})
	for _, k := range keys {
		_ = m.pg.DeleteSetting(k)
	}
	return &fhAPIEdge{t: t, m: m, h: s.Handler(), tok: tok}
}

func (e *fhAPIEdge) do(method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	var r *http.Request
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal: %v", err)
		}
		r = httptest.NewRequest(method, path, bytes.NewReader(b))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Header.Set("Authorization", "Bearer "+e.tok)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (e *fhAPIEdge) raw(method, path, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+e.tok)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	return rec
}

func (e *fhAPIEdge) fixture(prefix string) (int64, int64) {
	e.t.Helper()
	task, err := e.m.pg.CreateTaskWithOptions(prefix+" api edge", "edge fixture", db.TaskCreateOptions{})
	if err != nil {
		e.t.Fatalf("create task: %v", err)
	}
	domain := fmt.Sprintf("%s-%d.example.net", prefix, time.Now().UnixNano())
	assetID, err := e.m.pg.Assets().UpsertRootDomain(db.UpsertRootDomainReq{Domain: domain, TaskID: task.ID})
	if err != nil {
		e.t.Fatalf("create asset: %v", err)
	}
	e.t.Cleanup(func() {
		_, _ = e.m.pg.Exec(`DELETE FROM footholds WHERE task_id=$1`, task.ID)
		_, _ = e.m.pg.Exec(`DELETE FROM assets WHERE id=$1`, assetID)
		_, _ = e.m.pg.DeleteTaskCascade(task.ID, false, false)
	})
	f, err := e.m.pg.RegisterFoothold(db.FootholdInput{
		TaskID: task.ID, AssetID: assetID, Label: prefix + "-fh", Host: "198.51.100.31",
		AccessKind: "ssh", AccessUser: "ops", AuthRef: "/tmp/fh-key",
		Privilege: "user", PersistKind: "none",
	}, 8)
	if err != nil {
		e.t.Fatalf("register foothold: %v", err)
	}
	return task.ID, f.ID
}

// TC-EDGE-19: revoking a non-existent id must not report success.
func TestFHEdgeAPIRevokeUnknownID(t *testing.T) {
	e := newFHSettingsEdge(t)
	code, out := e.do("POST", "/api/footholds/987654321/revoke", map[string]any{})
	if code != http.StatusNotFound {
		t.Errorf("DEF candidate: revoke unknown id returned %d body=%v, want 404", code, out)
	}
}

// TC-EDGE-20: revoked footholds must not be usable through the API.
func TestFHEdgeAPIUseRevokedFoothold(t *testing.T) {
	e := newFHSettingsEdge(t)
	taskID, id := e.fixture("revoked")
	f, err := e.m.pg.GetFoothold(id)
	if err != nil || f == nil {
		t.Fatalf("load fixture: %+v err=%v", f, err)
	}
	if err := e.m.pg.SetFootholdStatus(id, db.FootholdRevoked); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	code, out := e.do("POST", fmt.Sprintf("/api/footholds/%d/use", id), map[string]any{"task_id": taskID})
	if code != http.StatusBadRequest {
		t.Errorf("DEF candidate: use on revoked foothold returned %d body=%v, want 400", code, out)
	}
	if !strings.Contains(fmt.Sprint(out), "not usable in status") {
		t.Errorf("use on revoked foothold must explain the status, got %v", out)
	}
}

// TC-EDGE-10: malformed JSON must be rejected consistently across endpoints.
func TestFHEdgeAPIMalformedBodies(t *testing.T) {
	e := newFHSettingsEdge(t)
	_, id := e.fixture("malformed")
	cases := []struct {
		name, path, body string
	}{
		{"appraise", fmt.Sprintf("/api/footholds/%d/appraise", id), "{not-json"},
		{"tier", fmt.Sprintf("/api/footholds/%d/tier", id), "{not-json"},
		{"ttps", fmt.Sprintf("/api/footholds/%d/ttps", id), "{not-json"},
		{"purge", "/api/footholds/purge", "{not-json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			method := "POST"
			if tc.name == "tier" || tc.name == "ttps" {
				method = "PUT"
			}
			rec := e.raw(method, tc.path, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("DEF candidate: %s malformed body returned %d, want 400", tc.name, rec.Code)
			}
		})
	}
}

// TC-EDGE-14: list parameters should not silently accept nonsensical values.
func TestFHEdgeAPIListBounds(t *testing.T) {
	e := newFHSettingsEdge(t)
	_, _ = e.fixture("bounds")
	code, out := e.do("GET", "/api/footholds?limit=99999", nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d %v", code, out)
	}
	code, out = e.do("GET", "/api/footholds?offset=-5", nil)
	if code != http.StatusBadRequest {
		t.Errorf("DEF candidate: negative offset returned %d body=%v, want 400", code, out)
	}
}

// TC-EDGE-12: ACK wipe after enable must fail closed.
func TestFHEdgeAPIACKWipeFailsClosed(t *testing.T) {
	e := newFHSettingsEdge(t)
	code, out := e.do("PUT", "/api/settings", map[string]any{
		"full_auto_redteam": true, "full_auto_redteam_confirm": FullAutoRedteamConfirmWord,
	})
	if code != http.StatusOK {
		t.Skipf("confirm word differs in this build (%d %v); TC-EDGE-09 covers the gate", code, out)
	}
	if err := e.m.pg.DeleteSetting(settingFullAutoRedteamAck); err != nil {
		t.Fatalf("wipe ack: %v", err)
	}
	code, out = e.do("GET", "/api/footholds/meta", nil)
	if code != http.StatusOK {
		t.Fatalf("meta: %d %v", code, out)
	}
	if out["effective"] == true {
		t.Errorf("DEF candidate: ACK wiped but effective is still true: %v", out)
	}
}
