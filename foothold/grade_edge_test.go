package foothold

// Edge scenarios for deterministic grading: rule-only tiers, container flags
// and ATT&CK validation (legacy rewrites and unknown IDs).

import (
	"testing"

	"github.com/sebastian93921/artifex/attack"
)

func TestFHEdgeGradeRuleOnlyNotNarrative(t *testing.T) {
	base := GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "host"}
	withBogus := base
	withBogus.IsolationFlags = []string{"bogus-flag", "definitely-privileged"}
	withBogus.Capabilities = []string{"claimed-everything"}
	want := GradeFoothold(base).Tier
	got := GradeFoothold(withBogus).Tier
	if got != want {
		t.Errorf("DEF candidate: unknown flags/capabilities changed tier from %s to %s", want, got)
	}
}

func TestFHEdgeContainerEscapeMatrix(t *testing.T) {
	cases := []struct {
		name string
		in   GradeInput
		want string
	}{
		{"container root", GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "container"}, "T1"},
		{"container privileged", GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "container", IsolationFlags: []string{"privileged"}}, "T2"},
		{"container domain admin stays capped without escape", GradeInput{AccessKind: "ssh", Privilege: "domain_admin", Isolation: "container"}, "T1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := GradeFoothold(tc.in).Tier; got != tc.want {
				t.Errorf("tier=%s want %s", got, tc.want)
			}
		})
	}
}

func TestFHEdgeATTACKValidation(t *testing.T) {
	clean, changed, unknown := attack.Validate([]string{"T9999", " T1078 ", "T1078", ""})
	if len(unknown) == 0 {
		t.Errorf("DEF candidate: unknown technique ID was silently accepted: clean=%v changed=%v", clean, changed)
	}
	if len(clean) != 1 {
		t.Errorf("duplicate/blank IDs were not collapsed: %v", clean)
	}
	if _, ok := changed["T1078"]; ok {
		t.Errorf("current ID should not appear in legacy rewrite map: %v", changed)
	}
}
