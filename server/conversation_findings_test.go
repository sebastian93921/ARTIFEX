package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sebastianmkk/artifex/db"
)

func TestConversationSearchFindingsAcrossTasks(t *testing.T) {
	s, _ := newRetestServer(t)
	const (
		class  = "conversation-search-fixture"
		worker = "conversation-search-test"
	)
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM findings WHERE worker=$1`, worker)
		_, _ = s.m.pg.Exec(`DELETE FROM tools WHERE key='search_findings'`)
		_, _ = s.m.pg.Exec(`DELETE FROM settings WHERE key IN ('conversation_finding_tools_bindings_v1','conversation_finding_tools_bindings_v2')`)
	})
	criticalID, err := s.m.pg.AddFinding(0, 0, class, "critical fixture", "critical", "critical summary", "critical proof", worker, nil)
	if err != nil {
		t.Fatal(err)
	}
	highID, err := s.m.pg.AddFinding(0, 0, class, "high fixture", "high", "high summary", "high proof", worker, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.m.pg.AddFinding(0, 0, class, "medium fixture", "medium", "medium summary", "medium proof", worker, nil); err != nil {
		t.Fatal(err)
	}

	tool := s.conversationFindingTools()[0]
	res, err := tool.Call(t.Context(), json.RawMessage(`{"severities":["critical","high"],"vulnclass":"conversation-search-fixture","sort":"severity"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Items []struct {
			FindingID string `json:"finding_id"`
			Severity  string `json:"severity"`
			VulnClass string `json:"vulnclass"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal([]byte(res.Flatten()), &payload); err != nil {
		t.Fatalf("decode: %v raw=%s", err, res.Flatten())
	}
	if payload.Total != 2 || len(payload.Items) != 2 {
		t.Fatalf("total=%d items=%d raw=%s", payload.Total, len(payload.Items), res.Flatten())
	}
	if payload.Items[0].FindingID != strconv.FormatInt(criticalID, 10) || payload.Items[0].Severity != "critical" ||
		payload.Items[1].FindingID != strconv.FormatInt(highID, 10) || payload.Items[1].Severity != "high" {
		t.Fatalf("unexpected items: %+v", payload.Items)
	}
	for _, item := range payload.Items {
		if item.VulnClass != class {
			t.Fatalf("unexpected class: %+v", item)
		}
	}

	res, err = tool.Call(t.Context(), json.RawMessage(`{"severities":["impossible"]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Flatten(), "Invalid severity") {
		t.Fatalf("invalid severity response: %s", res.Flatten())
	}
}

// Existing installations already recorded the v1 migration when search_findings
// was bound to auto/pentest/retester only. The reporter repair must not be
// skipped just because the legacy flag says the migration already ran.
func TestSeedConversationFindingToolsRepairsLegacyV1Binding(t *testing.T) {
	s, _ := newRetestServer(t)
	const (
		legacy  = "conversation_finding_tools_bindings_v1"
		current = "conversation_finding_tools_bindings_v2"
	)
	reset := func() {
		_, _ = s.m.pg.Exec(`DELETE FROM tools WHERE key='search_findings'`)
		_, _ = s.m.pg.Exec(`DELETE FROM settings WHERE key IN ($1,$2)`, legacy, current)
	}
	reset()
	t.Cleanup(reset)

	s.seedConversationFindingTools()
	if err := s.m.pg.RemoveAgentFromTool("reporter", "search_findings"); err != nil {
		t.Fatal(err)
	}
	if err := s.m.pg.SetSetting(legacy, "true"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.pg.Exec(`DELETE FROM settings WHERE key=$1`, current); err != nil {
		t.Fatal(err)
	}
	// A user-added binding must survive the repair migration.
	if err := s.m.pg.AddAgentToToolBinding("custom-agent", []string{"search_findings"}); err != nil {
		t.Fatal(err)
	}

	s.seedConversationFindingTools()
	tool, err := s.m.pg.GetTool("search_findings")
	if err != nil || tool == nil {
		t.Fatalf("tool=%+v err=%v", tool, err)
	}
	counts := map[string]int{}
	for _, agent := range tool.Agents {
		counts[agent]++
	}
	for _, key := range []string{"auto", "pentest", "retester", "reporter", "custom-agent"} {
		if counts[key] != 1 {
			t.Fatalf("%s bound %d times after legacy v1 migration: %v", key, counts[key], tool.Agents)
		}
	}
	if v, ok, err := s.m.pg.GetSetting(current); err != nil || !ok || v != "true" {
		t.Fatalf("v2 migration not recorded: value=%q ok=%v err=%v", v, ok, err)
	}
}

func TestSeedConversationFindingToolsBindsChatAgents(t *testing.T) {
	s, _ := newRetestServer(t)
	s.seedConversationFindingTools()
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM tools WHERE key='search_findings'`)
		_, _ = s.m.pg.Exec(`DELETE FROM settings WHERE key IN ('conversation_finding_tools_bindings_v1','conversation_finding_tools_bindings_v2')`)
	})
	tool, err := s.m.pg.GetTool("search_findings")
	if err != nil || tool == nil || !tool.Enabled {
		t.Fatalf("tool=%+v err=%v", tool, err)
	}
	for _, key := range []string{"auto", "pentest", "retester", "reporter"} {
		if !slices.Contains(tool.Agents, key) {
			t.Fatalf("%s not bound: %v", key, tool.Agents)
		}
	}
	if v, ok, err := s.m.pg.GetSetting("conversation_finding_tools_bindings_v2"); err != nil || !ok || v != "true" {
		t.Fatalf("migration not recorded: value=%q ok=%v err=%v", v, ok, err)
	}
}

// A malformed task filter used to broaden the search silently. Only empty, the
// unassigned sentinel, or a positive integer may reach the query.
func TestConversationSearchRejectsMalformedTaskFilter(t *testing.T) {
	s, _ := newRetestServer(t)
	const worker = "conversation-search-task-filter"
	if _, err := s.m.pg.AddFinding(0, 0, "conversation-search-fixture", "task filter fixture", "high", "summary", "evidence", worker, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM findings WHERE worker=$1`, worker) })

	tool := s.conversationFindingTools()[0]
	for _, bad := range []string{"abc", "0", "-1", "12x", "1.5", "+5", "007", "99999999999999999999", "__assigned__"} {
		res, err := tool.Call(t.Context(), json.RawMessage(`{"task_id":`+strconv.Quote(bad)+`}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Fatalf("malformed task_id %q was accepted: %s", bad, res.Flatten())
		}
	}
	for _, ok := range []string{"", db.FindingUnassignedTask, "12", " 12 ", " 12"} {
		res, err := tool.Call(t.Context(), json.RawMessage(`{"task_id":`+strconv.Quote(ok)+`}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Fatalf("valid task_id %q was rejected: %s", ok, res.Flatten())
		}
	}
}

// The binding migration may only record success once every operation succeeded;
// otherwise a partial migration would never be retried on the next startup.
func TestSeedConversationFindingToolsSetsFlagOnlyAfterEveryBind(t *testing.T) {
	s, _ := newRetestServer(t)
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatal(err)
	}
	const flag = "conversation_finding_tools_bindings_v2"
	reset := func() {
		_, _ = s.m.pg.Exec(`DELETE FROM settings WHERE key IN ('conversation_finding_tools_bindings_v1','conversation_finding_tools_bindings_v2')`)
		_, _ = s.m.pg.Exec(`DELETE FROM tools WHERE key='search_findings'`)
	}
	reset()
	t.Cleanup(reset)

	blocker, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { blocker.Close() })
	conn, err := blocker.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.ExecContext(t.Context(), `SET lock_timeout='3s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `LOCK TABLE tools IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
	}
	defer release()

	// One pinned connection with a short lock timeout: tool seeding and bindings
	// time out, while the settings table stays writable.
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	pinned, err := sqlDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pinned.ExecContext(t.Context(), `SET lock_timeout='250ms'`); err != nil {
		t.Fatal(err)
	}
	pinned.Close()
	ls := &Server{ctx: context.Background(), m: &Manager{pg: &db.DB{DB: sqlDB}}, chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	ls.seedConversationFindingTools()
	if v, ok, err := s.m.pg.GetSetting(flag); err != nil || (ok && v == "true") {
		t.Fatalf("migration reported success after a failed bind: value=%q ok=%v err=%v", v, ok, err)
	}
	release()

	if _, err := s.m.pg.Exec(`DELETE FROM settings WHERE key=$1`, flag); err != nil {
		t.Fatal(err)
	}
	s.seedConversationFindingTools()
	if v, ok, err := s.m.pg.GetSetting(flag); err != nil || !ok || v != "true" {
		t.Fatalf("successful migration did not record itself: value=%q ok=%v err=%v", v, ok, err)
	}
	tool, err := s.m.pg.GetTool("search_findings")
	if err != nil || tool == nil {
		t.Fatalf("tool=%+v err=%v", tool, err)
	}
	for _, key := range []string{"auto", "pentest", "retester", "reporter"} {
		if !slices.Contains(tool.Agents, key) {
			t.Fatalf("%s not bound after retry: %v", key, tool.Agents)
		}
	}
}
