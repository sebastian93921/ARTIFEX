package agent

// Prompt-contract tests for the foothold registry block. Pure functions only:
// no DB, no LLM. The block is what makes later tasks reuse an owned host, so the
// assertions cover the fields an agent needs to choose one (customer, address,
// capabilities, networks, egress availability) and the switch-off path.

import (
	"strings"
	"testing"
	"time"

	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/locale"
)

func TestRenderFootholdBriefSwitchesOffCleanly(t *testing.T) {
	if got := RenderFootholdBrief(nil, false, locale.En); got != "" {
		t.Fatalf("disabled registry rendered a block: %q", got)
	}
	if got := RenderFootholdBrief([]db.Foothold{{ID: 1, Label: "x"}}, false, locale.En); got != "" {
		t.Fatalf("disabled registry rendered rows: %q", got)
	}
	empty := RenderFootholdBrief(nil, true, locale.En)
	if !strings.Contains(empty, "no footholds yet") {
		t.Fatalf("enabled empty registry should explain how to register: %q", empty)
	}
}

func TestRenderFootholdBriefCarriesReuseSignals(t *testing.T) {
	seen := time.Now().Add(-3 * time.Minute)
	rows := []db.Foothold{{
		ID: 7, Label: "blue-web-01", CompanyName: "ACME", Host: "198.51.100.7", Port: 22,
		Status: db.FootholdActive, Privilege: "root", AccessKind: "ssh", AuthRef: "/keys/acme",
		PersistKind: "cron", Capabilities: []string{"lateral", "egress"},
		Reachable: []string{"198.51.100.0/24"}, LastSeen: &seen,
		Identity: map[string]any{"ua": "Mozilla/5.0 (X11; Linux x86_64) Chrome/121"},
	}}
	got := RenderFootholdBrief(rows, true, locale.En)
	for _, want := range []string{"#7", "blue-web-01", "customer=ACME", "198.51.100.7:22", "active",
		"priv=root", "caps=lateral,egress", "nets=198.51.100.0/24", "persist=cron", "egress=available"} {
		if !strings.Contains(got, want) {
			t.Fatalf("brief missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "199.") {
		t.Fatalf("brief leaked an unexpected address: %s", got)
	}
	if !strings.Contains(got, "foothold_use") || !strings.Contains(got, "foothold_purge") {
		t.Fatalf("brief must state the reuse and cleanup rules:\n%s", got)
	}
}

func TestSanitizeBriefStripsControlChars(t *testing.T) {
	if got := sanitizeBrief("a\nb\x01\tc  d", 20); got != "a b c d" {
		t.Fatalf("sanitizeBrief = %q, want %q", got, "a b c d")
	}
	if got := sanitizeBrief("abcdefghij", 4); got != "abcd…" {
		t.Fatalf("truncated sanitizeBrief = %q", got)
	}
	if got := sanitizeBrief("  ", 10); got != "" {
		t.Fatalf("blank sanitizeBrief = %q", got)
	}
}

func TestRenderFootholdBriefCapsRows(t *testing.T) {
	var rows []db.Foothold
	for i := int64(1); i <= 30; i++ {
		rows = append(rows, db.Foothold{ID: i, Label: "fh", Status: db.FootholdActive})
	}
	got := RenderFootholdBrief(rows, true, locale.En)
	if strings.Contains(got, "#21 ") || strings.Contains(got, "#30 ") {
		t.Fatalf("brief exceeded the 20-row cap:\n%s", got)
	}
	if !strings.Contains(got, "#1 ") {
		t.Fatalf("brief dropped the freshest rows:\n%s", got)
	}
}

func TestFootholdBlockUsesInjectedResolver(t *testing.T) {
	SetFootholdBrief(nil)
	if got := FootholdBlock(1, locale.En); got != "" {
		t.Fatalf("nil resolver should render nothing: %q", got)
	}
	SetFootholdBrief(func(taskID int64) string {
		if taskID == 5 {
			return "- #1 only-for-five"
		}
		return ""
	})
	t.Cleanup(func() { SetFootholdBrief(nil) })

	if got := FootholdBlock(5, locale.En); !strings.Contains(got, "only-for-five") || !strings.Contains(got, "Foothold Registry") {
		t.Fatalf("resolver output not wrapped with the registry header: %q", got)
	}
	if got := FootholdBlock(6, locale.En); got != "" {
		t.Fatalf("resolver returned nothing but a block appeared: %q", got)
	}
}
