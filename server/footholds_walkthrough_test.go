package server

// User-perspective walkthrough of the foothold REST surface. These tests print
// the real JSON an operator/agent would read, then assert the next-step hints
// are present. Temporary dump-style assertions are kept as permanent guards.

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/sebastian93921/artifex/db"
)

// TC-WL-01 / TC-WL-02: register -> list -> read -> attempted use must tell the
// reader what the row means and what to do next.
func TestFHWalkthroughListReadUse(t *testing.T) {
	e := newFHSettingsEdge(t)
	taskID, id := e.fixture("walkthrough")

	code, list := e.do("GET", fmt.Sprintf("/api/footholds?task_id=%d", taskID), nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d %v", code, list)
	}
	t.Logf("LIST RESPONSE: %v", list)
	if list["count"] == nil {
		t.Errorf("WL defect: list response has no count for the operator")
	}

	code, detail := e.do("GET", fmt.Sprintf("/api/footholds/%d", id), nil)
	if code != http.StatusOK {
		t.Fatalf("detail: %d %v", code, detail)
	}
	t.Logf("DETAIL RESPONSE: %v", detail)
	if detail["foothold"] == nil {
		t.Errorf("WL defect: detail response has no foothold object")
	}

	code, use := e.do("POST", fmt.Sprintf("/api/footholds/%d/use", id), map[string]any{"task_id": taskID})
	t.Logf("USE RESPONSE: status=%d body=%v", code, use)
	if code == http.StatusOK {
		return
	}
	hint, _ := use["hint"].(string) // some errors use "error"
	if hint == "" {
		hint, _ = use["error"].(string)
	}
	if hint == "" {
		t.Errorf("WL defect: failed use gave no readable reason/next step: %v", use)
	}
}

// TC-WL-04: purge reporting must expose per-row outcome, not just a bare count.
func TestFHWalkthroughPurgeReport(t *testing.T) {
	e := newFHSettingsEdge(t)
	_, id := e.fixture("walkthrough-purge")
	f, err := e.m.pg.GetFoothold(id)
	if err != nil || f == nil {
		t.Fatalf("load fixture: %+v err=%v", f, err)
	}
	code, out := e.do("POST", "/api/footholds/purge", map[string]any{
		"scope": "single", "foothold_id": id,
	})
	t.Logf("PURGE RESPONSE: status=%d body=%v", code, out)
	if code != http.StatusOK {
		t.Errorf("WL defect: purge endpoint returned %d %v", code, out)
	}
	if out["results"] == nil && out["purged"] == nil {
		t.Errorf("WL defect: purge response has no per-row outcome: %v", out)
	}
	_ = db.FootholdActive // keep import meaningful if fixture semantics change
}
