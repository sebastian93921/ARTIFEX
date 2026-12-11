package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/locale"
	"github.com/sebastianmkk/artifex/notify"
)

// statusToolFixture creates a standalone finding and returns the tool under test.
func statusToolFixture(t *testing.T) (*Server, actool.CoreTool, int64) {
	t.Helper()
	s, _ := newRetestServer(t)
	fid, err := s.m.pg.AddFinding(0, 0, "status-tool", "Status tool finding", "high", "summary", "proof", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.DeleteFinding(fid) })
	return s, s.toolUpdateFindingStatus(locale.En), fid
}

func callStatusTool(t *testing.T, tool actool.CoreTool, input map[string]any) actool.Result {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tool.Call(context.Background(), raw, nil)
	if err != nil {
		t.Fatalf("%s call failed: %v", tool.Name(), err)
	}
	return res
}

func findingStatus(t *testing.T, s *Server, id int64) string {
	t.Helper()
	var status string
	if err := s.m.pg.QueryRow(`SELECT status FROM findings WHERE id=$1`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func statusChangeEvents(t *testing.T, s *Server, id int64) int {
	t.Helper()
	var n int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM notification_events WHERE finding_id=$1 AND kind=$2`,
		id, notify.EventFindingStatusChanged).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestUpdateFindingStatusToolAcceptsEveryAllowedStatus walks the documented enum.
func TestUpdateFindingStatusToolAcceptsEveryAllowedStatus(t *testing.T) {
	s, tool, fid := statusToolFixture(t)
	for _, status := range []string{
		db.FindingInProgress, db.FindingConfirmed, db.FindingResolved, db.FindingFixed,
		db.FindingFalsePositive, db.FindingIgnored, db.FindingDuplicate, db.FindingRiskAccepted, db.FindingPending,
	} {
		res := callStatusTool(t, tool, map[string]any{
			"finding_id": fid, "status": status, "reason": "verified during triage " + status,
		})
		if res.IsError {
			t.Fatalf("%s rejected: %s", status, res.Flatten())
		}
		if got := findingStatus(t, s, fid); got != status {
			t.Fatalf("status = %q, want %q", got, status)
		}
	}
}

// TestUpdateFindingStatusToolRejectsInvalidInput keeps bad calls from mutating anything.
func TestUpdateFindingStatusToolRejectsInvalidInput(t *testing.T) {
	s, tool, fid := statusToolFixture(t)
	before := findingStatus(t, s, fid)
	long := strings.Repeat("x", maxFindingStatusReasonRunes+1)
	cases := map[string]map[string]any{
		"zero id":            {"finding_id": 0, "status": "confirmed", "reason": "why"},
		"negative id":        {"finding_id": -3, "status": "confirmed", "reason": "why"},
		"non-numeric id":     {"finding_id": "abc", "status": "confirmed", "reason": "why"},
		"unknown status":     {"finding_id": fid, "status": "exploited", "reason": "why"},
		"unknown expected":   {"finding_id": fid, "status": "confirmed", "expected_status": "nope", "reason": "why"},
		"blank reason":       {"finding_id": fid, "status": "confirmed", "reason": "   "},
		"nul reason":         {"finding_id": fid, "status": "confirmed", "reason": "why\x00"},
		"control reason":     {"finding_id": fid, "status": "confirmed", "reason": "why\x07"},
		"missing reason":     {"finding_id": fid, "status": "confirmed"},
		"reason too long":    {"finding_id": fid, "status": "confirmed", "reason": long},
		"empty expected":     {"finding_id": fid, "status": "confirmed", "reason": "why", "expected_status": ""},
		"blank expected":     {"finding_id": fid, "status": "confirmed", "reason": "why", "expected_status": "   "},
		"null expected":      {"finding_id": fid, "status": "confirmed", "reason": "why", "expected_status": nil},
		"missing status":     {"finding_id": fid, "reason": "why"},
		"missing finding id": {"status": "confirmed", "reason": "why"},
	}
	for name, input := range cases {
		res := callStatusTool(t, tool, input)
		if !res.IsError {
			t.Fatalf("%s should be rejected: %s", name, res.Flatten())
		}
		if got := findingStatus(t, s, fid); got != before {
			t.Fatalf("%s mutated status to %q", name, got)
		}
	}
	if n := statusChangeEvents(t, s, fid); n != 0 {
		t.Fatalf("rejected calls emitted %d event(s)", n)
	}
	res := callStatusTool(t, tool, map[string]any{"finding_id": 999999999, "status": "confirmed", "reason": "why"})
	if !res.IsError {
		t.Fatalf("unknown finding should error: %s", res.Flatten())
	}
}

// TestUpdateFindingStatusToolExpectedConflict proves a stale guard changes nothing.
func TestUpdateFindingStatusToolExpectedConflict(t *testing.T) {
	s, tool, fid := statusToolFixture(t)
	if res := callStatusTool(t, tool, map[string]any{"finding_id": fid, "status": "confirmed", "reason": "triaged"}); res.IsError {
		t.Fatalf("setup transition failed: %s", res.Flatten())
	}
	events := statusChangeEvents(t, s, fid)
	res := callStatusTool(t, tool, map[string]any{
		"finding_id": fid, "status": "fixed", "expected_status": "pending", "reason": "stale",
	})
	if !res.IsError || !strings.Contains(res.Flatten(), "confirmed") {
		t.Fatalf("conflict result = %s", res.Flatten())
	}
	if got := findingStatus(t, s, fid); got != db.FindingConfirmed {
		t.Fatalf("conflict mutated status to %q", got)
	}
	if got := statusChangeEvents(t, s, fid); got != events {
		t.Fatalf("conflict emitted %d event(s)", got-events)
	}
}

// TestUpdateFindingStatusToolRecordsReasonAndReplaysIdempotently covers the audit
// snapshot and the no-duplicate-event replay rule.
func TestUpdateFindingStatusToolRecordsReasonAndReplaysIdempotently(t *testing.T) {
	s, tool, fid := statusToolFixture(t)
	res := callStatusTool(t, tool, map[string]any{
		"finding_id": fid, "status": "confirmed", "expected_status": "pending",
		"reason": "  reproduced with a saved request  ",
	})
	if res.IsError || !strings.Contains(res.Flatten(), "pending -> confirmed") {
		t.Fatalf("transition result = %s", res.Flatten())
	}
	var raw []byte
	if err := s.m.pg.QueryRow(`SELECT snapshot FROM notification_events WHERE finding_id=$1 AND kind=$2`,
		fid, notify.EventFindingStatusChanged).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var snap notify.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.FromStatus != db.FindingPending || snap.ToStatus != db.FindingConfirmed {
		t.Fatalf("snapshot transition = %s -> %s", snap.FromStatus, snap.ToStatus)
	}
	if snap.Reason != "reproduced with a saved request" {
		t.Fatalf("snapshot reason = %q", snap.Reason)
	}

	events := statusChangeEvents(t, s, fid)
	replay := callStatusTool(t, tool, map[string]any{"finding_id": fid, "status": "confirmed", "reason": "again"})
	if replay.IsError || !strings.Contains(replay.Flatten(), "already confirmed") {
		t.Fatalf("replay result = %s", replay.Flatten())
	}
	if got := statusChangeEvents(t, s, fid); got != events {
		t.Fatalf("replay emitted %d extra event(s)", got-events)
	}
}

// TestUpdateFindingStatusToolDefaultBindingIsAutoOnly checks the seeded default
// binding: Auto may use it, the built-in specialist agents may not.
func TestUpdateFindingStatusToolDefaultBindingIsAutoOnly(t *testing.T) {
	s, _ := newRetestServer(t)
	s.seedOrchestrationTools()

	var agents []byte
	if err := s.m.pg.QueryRow(`SELECT agents FROM tools WHERE key='update_finding_status'`).Scan(&agents); err != nil {
		t.Fatalf("update_finding_status tool was not seeded: %v", err)
	}
	var bound []string
	if err := json.Unmarshal(agents, &bound); err != nil {
		t.Fatal(err)
	}
	if strings.Join(bound, ",") != "auto" {
		t.Fatalf("default bindings = %v, want only auto", bound)
	}
	for _, forbidden := range []string{"reporter", "pentest", "retester", "chain_analyst"} {
		for _, b := range bound {
			if b == forbidden {
				t.Fatalf("%s is bound by default", forbidden)
			}
		}
	}
	// The tool must also be part of the orchestration set the host serves.
	found := false
	for _, tool := range s.orchestrationTools(locale.En) {
		if tool.Name() == "update_finding_status" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("update_finding_status missing from orchestrationTools")
	}
}

// TestUpdateFindingStatusToolSchema pins the advertised contract.
func TestUpdateFindingStatusToolSchema(t *testing.T) {
	_, tool, _ := statusToolFixture(t)
	props, ok := tool.InputSchema()["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema = %v", tool.InputSchema())
	}
	for _, key := range []string{"finding_id", "status", "reason", "expected_status"} {
		if _, ok := props[key]; !ok {
			t.Fatalf("schema missing %s: %v", key, props)
		}
	}
	required, _ := tool.InputSchema()["required"].([]any)
	joined := fmt.Sprint(required)
	for _, key := range []string{"finding_id", "status", "reason"} {
		if !strings.Contains(joined, key) {
			t.Fatalf("required = %v, missing %s", required, key)
		}
	}
	if strings.Contains(joined, "expected_status") {
		t.Fatalf("expected_status must stay optional: %v", required)
	}
	status := props["status"].(map[string]any)
	enum := fmt.Sprint(status["enum"])
	for _, want := range []string{"pending", "in_progress", "confirmed", "resolved", "fixed", "false_positive", "ignored", "duplicate", "risk_accepted"} {
		if !strings.Contains(enum, want) {
			t.Fatalf("status enum missing %s: %v", want, enum)
		}
	}
}
