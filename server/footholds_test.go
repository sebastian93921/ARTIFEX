package server

// Component tests for the full-auto-red-team switch and the foothold REST
// surface. Same fixture as settings_persona_api_test.go: real mux + real JWT,
// skip without PostgreSQL, save-and-restore the GLOBAL settings on cleanup —
// a leaked "true" here would arm persistence on every live agent.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sebastian93921/artifex/db"
)

func TestFullAutoRedteamSettingsAndFootholdAPI(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("database unavailable (%v) — skipping foothold API suite", err)
	}
	if m.pg == nil {
		t.Skip("postgres unavailable — skipping foothold API suite")
	}
	td := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := New(ctx, m, td, td, td)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}

	do := func(method, path string, body any) (int, map[string]any) {
		var r *http.Request
		if body != nil {
			b, _ := json.Marshal(body)
			r = httptest.NewRequest(method, path, bytes.NewReader(b))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// Restore every global key this test mutates.
	keys := []string{
		settingFullAutoRedteam, settingFullAutoRedteamAck,
		settingFootholdBeatSeconds, settingFootholdTTLHours, settingFootholdMaxPerTask,
	}
	prev := make(map[string]string, len(keys))
	prevSet := make(map[string]bool, len(keys))
	for _, k := range keys {
		v, ok, _ := m.pg.GetSetting(k)
		prev[k], prevSet[k] = v, ok
	}
	t.Cleanup(func() {
		for _, k := range keys {
			if prevSet[k] {
				_ = m.pg.SetSetting(k, prev[k])
			} else {
				_ = m.pg.DeleteSetting(k)
			}
		}
	})
	for _, k := range keys {
		if err := m.pg.DeleteSetting(k); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("enabling without the confirmation word is rejected", func(t *testing.T) {
		if code, _ := do("PUT", "/api/settings", map[string]any{"full_auto_redteam": true}); code != 400 {
			t.Fatalf("bare enable: status %d, want 400", code)
		}
		if code, _ := do("PUT", "/api/settings", map[string]any{
			"full_auto_redteam": true, "full_auto_redteam_confirm": "yes",
		}); code != 400 {
			t.Fatalf("wrong word: status %d, want 400", code)
		}
		if m.FullAutoRedteam() {
			t.Fatal("switch armed by a rejected request")
		}
	})

	t.Run("confirmation word arms the switch and records the acknowledgement", func(t *testing.T) {
		code, out := do("PUT", "/api/settings", map[string]any{
			"full_auto_redteam": true, "full_auto_redteam_confirm": FullAutoRedteamConfirmWord,
		})
		if code != 200 {
			t.Fatalf("enable: status %d body=%v", code, out)
		}
		if out["full_auto_redteam"] != true {
			t.Fatalf("settings echo: %v", out["full_auto_redteam"])
		}
		if ack, _ := out["full_auto_redteam_ack"].(string); ack == "" {
			t.Fatal("acknowledgement timestamp not recorded")
		}
		code, meta := do("GET", "/api/footholds/meta", nil)
		if code != 200 || meta["enabled"] != true {
			t.Fatalf("meta: status %d enabled=%v", code, meta["enabled"])
		}
		if word, _ := meta["confirm_word"].(string); word != FullAutoRedteamConfirmWord {
			t.Fatalf("meta confirm word = %q", word)
		}
	})

	t.Run("an ack without the boolean still reads as disabled", func(t *testing.T) {
		if err := m.pg.SetBool(settingFullAutoRedteam, false); err != nil {
			t.Fatal(err)
		}
		if m.FullAutoRedteam() {
			t.Fatal("switch is on with full_auto_redteam=false")
		}
	})

	t.Run("disabling needs no word", func(t *testing.T) {
		if code, _ := do("PUT", "/api/settings", map[string]any{"full_auto_redteam": true, "full_auto_redteam_confirm": FullAutoRedteamConfirmWord}); code != 200 {
			t.Fatalf("re-enable: status %d", code)
		}
		if code, _ := do("PUT", "/api/settings", map[string]any{"full_auto_redteam": false}); code != 200 {
			t.Fatalf("disable: status %d", code)
		}
		if m.FullAutoRedteam() {
			t.Fatal("switch stayed on after disable")
		}
	})

	t.Run("knobs round-trip and a partial PUT preserves them", func(t *testing.T) {
		code, out := do("PUT", "/api/settings", map[string]any{
			"foothold_beat_seconds": 120, "foothold_ttl_hours": 12,
			"foothold_max_per_task": 4, "foothold_autopurge_on_task_end": false,
		})
		if code != 200 {
			t.Fatalf("knobs: status %d body=%v", code, out)
		}
		if out["foothold_beat_seconds"] != float64(120) || out["foothold_max_per_task"] != float64(4) {
			t.Fatalf("knobs echo: %v / %v", out["foothold_beat_seconds"], out["foothold_max_per_task"])
		}
		// An unrelated partial PUT must not wipe the registry knobs.
		if code, _ := do("PUT", "/api/settings", map[string]any{"workers": 3}); code != 200 {
			t.Fatalf("partial PUT: status %d", code)
		}
		code, out = do("GET", "/api/settings", nil)
		if code != 200 {
			t.Fatalf("GET settings: status %d", code)
		}
		if out["foothold_ttl_hours"] != float64(12) || out["foothold_autopurge_on_task_end"] != false {
			t.Fatalf("partial PUT wiped foothold settings: ttl=%v autopurge=%v",
				out["foothold_ttl_hours"], out["foothold_autopurge_on_task_end"])
		}
		// Out-of-range values are rejected instead of silently clamped.
		if code, _ := do("PUT", "/api/settings", map[string]any{"foothold_beat_seconds": 5}); code != 400 {
			t.Fatalf("beat=5: status %d, want 400", code)
		}
		if code, _ := do("PUT", "/api/settings", map[string]any{"foothold_ttl_hours": 9000}); code != 400 {
			t.Fatalf("ttl=9000: status %d, want 400", code)
		}
	})

	t.Run("registry listing and cleanup scopes are reachable", func(t *testing.T) {
		code, out := do("GET", "/api/footholds", nil)
		if code != 200 {
			t.Fatalf("list: status %d", code)
		}
		if _, ok := out["counts"].(map[string]any); !ok {
			t.Fatalf("list payload missing counts: %v", out)
		}
		if code, _ := do("GET", "/api/footholds/99999999", nil); code != 404 {
			t.Fatalf("missing id: status %d, want 404", code)
		}
		if code, _ := do("POST", "/api/footholds/purge", map[string]any{"scope": "all"}); code != 400 {
			t.Fatalf("all-scope purge without confirm: status %d, want 400", code)
		}
		// Never run an unscoped purge against a developer database: use a
		// company id that cannot own a foothold, so the run is a no-op and the
		// response shape is still exercised.
		code, out = do("POST", "/api/footholds/purge", map[string]any{
			"scope": "company", "company_id": 99999999,
		})
		if code != 200 {
			t.Fatalf("empty purge: status %d body=%v", code, out)
		}
		if total, _ := out["total"].(float64); total != 0 {
			t.Fatalf("empty purge touched %v rows", total)
		}
	})

	t.Run("appraisal REST contract on a real row", func(t *testing.T) {
		task, err := m.pg.CreateTaskWithOptions("api appraisal", "contract", db.TaskCreateOptions{})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		assetID, err := m.pg.Assets().UpsertRootDomain(db.UpsertRootDomainReq{
			Domain: fmt.Sprintf("api-%d.example.net", time.Now().UnixNano()), TaskID: task.ID,
		})
		if err != nil {
			t.Fatalf("create asset: %v", err)
		}
		f, err := m.pg.RegisterFoothold(db.FootholdInput{
			TaskID: task.ID, AssetID: assetID, Label: "api-web", Host: "198.51.100.44", Port: 443,
			AccessKind: "web_shell", Privilege: "user", AccessUser: "www",
			PersistKind: "none", BeatProtocol: "http", BeatSeconds: 300, TTL: 24 * time.Hour,
			Isolation: "host",
		}, 8)
		if err != nil {
			t.Fatalf("register: %v", err)
		}
		t.Cleanup(func() {
			_, _ = m.pg.Exec(`DELETE FROM footholds WHERE task_id=$1`, task.ID)
			_, _ = m.pg.Exec(`DELETE FROM assets WHERE id=$1`, assetID)
			_, _ = m.pg.DeleteTaskCascade(task.ID, false, false)
		})
		path := func(suffix string) string { return fmt.Sprintf("/api/footholds/%d%s", f.ID, suffix) }

		// Invalid tier is rejected; a valid one shadows the computed tier.
		if code, _ := do("PUT", path("/tier"), map[string]any{"tier": "T9"}); code != 400 {
			t.Fatalf("tier=T9: status %d, want 400", code)
		}
		code, out := do("PUT", path("/tier"), map[string]any{"tier": "T2"})
		if code != 200 {
			t.Fatalf("override: status %d body=%v", code, out)
		}
		row, _ := out["foothold"].(map[string]any)
		if row["tier_override"] != "T2" || row["tier"] == "T2" {
			t.Fatalf("override must not rewrite the computed tier: %v / %v", row["tier"], row["tier_override"])
		}
		if code, out := do("PUT", path("/tier"), map[string]any{"tier": ""}); code != 200 || out["foothold"] == nil {
			t.Fatalf("clear override: status %d body=%v", code, out)
		}

		// Unknown technique ids are rejected with candidates.
		code, out = do("PUT", path("/ttps"), map[string]any{"ttps": []string{"T9999"}})
		if code != 400 {
			t.Fatalf("unknown ttp: status %d body=%v", code, out)
		}
		if cands, _ := out["candidates"].([]any); len(cands) == 0 {
			t.Fatalf("no candidates suggested: %v", out)
		}
		code, out = do("PUT", path("/ttps"), map[string]any{"ttps": []string{"T1090.001"}})
		if code != 200 {
			t.Fatalf("set ttp: status %d body=%v", code, out)
		}
		row, _ = out["foothold"].(map[string]any)
		if ids, _ := row["ttps"].([]any); len(ids) == 0 {
			t.Fatalf("technique not stored: %v", row)
		}

		// Rules-only appraisal through the API.
		code, out = do("POST", path("/appraise"), map[string]any{})
		if code != 200 {
			t.Fatalf("appraise: status %d body=%v", code, out)
		}
		row, _ = out["foothold"].(map[string]any)
		if row["appraise_source"] != "rules" || row["tier"] == "" {
			t.Fatalf("appraise did not write a grade: %v", row)
		}

		// History and filters.
		code, out = do("GET", path("/appraisals"), nil)
		if code != 200 {
			t.Fatalf("appraisals: status %d", code)
		}
		if n, _ := out["count"].(float64); n < 1 {
			t.Fatalf("no appraisal history recorded: %v", out)
		}
		code, out = do("GET", fmt.Sprintf("/api/footholds?ttp=%s", "T1090.001"), nil)
		if code != 200 {
			t.Fatalf("ttp filter: status %d", code)
		}
		if rows, _ := out["footholds"].([]any); len(rows) == 0 {
			t.Fatalf("ttp filter returned nothing for the row just tagged")
		}
		code, out = do("GET", "/api/footholds?tier=T2", nil)
		if code != 200 {
			t.Fatalf("tier filter: status %d", code)
		}
	})

	t.Run("appraisal surface answers with the catalog version", func(t *testing.T) {
		code, sum := do("GET", "/api/footholds/summary", nil)
		if code != 200 {
			t.Fatalf("summary: status %d body=%v", code, sum)
		}
		if sum["tactics"] == nil || sum["tiers"] == nil {
			t.Fatalf("summary payload missing matrix metadata: %v", sum)
		}
		if v, _ := sum["summary"].(map[string]any); v == nil {
			t.Fatalf("summary payload missing counters: %v", sum)
		}

		// Unknown row: the appraise/tier/ttps endpoints answer 404, not 500.
		if code, _ := do("POST", "/api/footholds/99999999/appraise", map[string]any{}); code != 404 {
			t.Fatalf("appraise missing row: status %d, want 404", code)
		}
		if code, _ := do("PUT", "/api/footholds/99999999/tier", map[string]any{"tier": "T2"}); code != 404 {
			t.Fatalf("tier missing row: status %d, want 404", code)
		}
		if code, _ := do("PUT", "/api/footholds/99999999/ttps", map[string]any{"ttps": []string{"T1090.001"}}); code != 404 {
			t.Fatalf("ttps missing row: status %d, want 404", code)
		}
		if code, out := do("GET", "/api/footholds/99999999/appraisals", nil); code != 200 {
			t.Fatalf("appraisals: status %d body=%v", code, out)
		} else if out["catalog_version"] == nil || out["catalog_version"] == "" {
			t.Fatalf("appraisals missing catalog version: %v", out)
		}
	})
}
