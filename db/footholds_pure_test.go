package db

// Pure unit tests for the foothold state machine and validation. No database.

import (
	"strings"
	"testing"
)

func TestNextFootholdStatus(t *testing.T) {
	cases := []struct {
		name    string
		current string
		ok      bool
		streak  int
		ttl     bool
		want    string
	}{
		{"first success", FootholdPending, true, 0, false, FootholdActive},
		{"success resets a dormant row", FootholdDormant, true, 0, false, FootholdActive},
		{"one failure keeps the state", FootholdActive, false, 1, false, FootholdActive},
		{"three failures go dormant", FootholdActive, false, 3, false, FootholdDormant},
		{"ten failures are lost", FootholdDormant, false, 10, false, FootholdLost},
		{"lost is sticky", FootholdLost, false, 11, false, FootholdLost},
		{"ttl expiry wins", FootholdActive, true, 0, true, FootholdLost},
		{"revoked stays revoked on success", FootholdRevoked, true, 0, false, FootholdRevoked},
		{"purged stays purged on failure", FootholdPurged, false, 3, false, FootholdPurged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextFootholdStatus(tc.current, tc.ok, tc.streak, tc.ttl); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNormalizeAutoRedteam(t *testing.T) {
	for in, want := range map[string]string{"": "", "on": "on", "ON": "on", " off ": "off"} {
		got, err := NormalizeAutoRedteam(in)
		if err != nil || got != want {
			t.Fatalf("NormalizeAutoRedteam(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"true", "yes", "1", "inherit"} {
		if _, err := NormalizeAutoRedteam(bad); err == nil {
			t.Fatalf("NormalizeAutoRedteam(%q) accepted an invalid value", bad)
		}
	}
}

func TestFootholdFilterHidesClosedByDefault(t *testing.T) {
	where, args := footholdFilterSQL(FootholdFilter{TaskID: 3})
	if len(args) != 1 {
		t.Fatalf("args = %v", args)
	}
	if !strings.Contains(where, "status NOT IN ('revoked','purged')") {
		t.Fatalf("default filter must hide closed rows: %q", where)
	}
	where, _ = footholdFilterSQL(FootholdFilter{IncludeClosed: true})
	if strings.Contains(where, "NOT IN") {
		t.Fatalf("include_closed must not filter status: %q", where)
	}
	where, args = footholdFilterSQL(FootholdFilter{Statuses: []string{FootholdActive, FootholdDormant}})
	if !strings.Contains(where, "ANY(") || len(args) != 1 {
		t.Fatalf("status list filter malformed: %q args=%v", where, args)
	}
}
