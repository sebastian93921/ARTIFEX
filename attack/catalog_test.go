package attack

import "testing"

func TestCatalogEntriesAreWellFormed(t *testing.T) {
	if CatalogVersion == "" {
		t.Fatal("CatalogVersion must be set")
	}
	if len(Tactics) != 15 {
		t.Fatalf("tactics = %d, want 15 (v19 split Defense Evasion into Stealth + Defense Impairment)", len(Tactics))
	}
	seen := map[string]bool{}
	for _, tech := range Techniques {
		if !idPattern.MatchString(tech.ID) {
			t.Errorf("bad technique ID %q", tech.ID)
		}
		if seen[tech.ID] {
			t.Errorf("duplicate technique ID %s", tech.ID)
		}
		seen[tech.ID] = true
		if tech.Name == "" {
			t.Errorf("%s has no name", tech.ID)
		}
		if _, ok := TacticOf(tech.Tactic); !ok {
			t.Errorf("%s references unknown tactic %q", tech.ID, tech.Tactic)
		}
		switch tech.Noise {
		case "loud", "moderate", "quiet":
		default:
			t.Errorf("%s has bad noise class %q", tech.ID, tech.Noise)
		}
		for _, old := range tech.Legacy {
			if !idPattern.MatchString(old) {
				t.Errorf("%s legacy id %q is malformed", tech.ID, old)
			}
			if seen[old] {
				t.Errorf("%s legacy id %q collides with a live technique", tech.ID, old)
			}
		}
	}
	// Every tactic must be reachable from at least one technique so the coverage
	// bar in the UI never has permanently empty columns by accident.
	for _, tac := range Tactics {
		if len(ByTactic()[tac.Slug]) == 0 {
			t.Errorf("tactic %q has no techniques", tac.Slug)
		}
	}
}

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		" t1505.003 ":     "T1505.003",
		"1505.003":        "T1505.003",
		"T1505-003":       "T1505.003",
		"MITRE:T1090.001": "T1090.001",
		"":                "",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveLegacyIDs(t *testing.T) {
	// v19 revoked T1070.001/.002 and T1562; they must resolve, not vanish.
	cases := map[string]string{
		"T1070.002": "T1685.006",
		"T1070.001": "T1685.005",
		"T1562":     "T1685",
		"T1562.004": "T1686",
		"T1562.003": "T1690",
	}
	for old, want := range cases {
		cur, wasLegacy, ok := Resolve(old)
		if !ok || !wasLegacy {
			t.Fatalf("Resolve(%s) = %q legacy=%v ok=%v", old, cur, wasLegacy, ok)
		}
		if cur != want {
			t.Errorf("Resolve(%s) = %s, want %s", old, cur, want)
		}
	}
	if _, wasLegacy, ok := Resolve("T1505.003"); !ok || wasLegacy {
		t.Fatal("a live ID must not be reported as legacy")
	}
	if _, _, ok := Resolve("T9999"); ok {
		t.Fatal("unknown ID resolved")
	}
}

func TestCandidatesHelpTypos(t *testing.T) {
	got := Candidates("T1505.03", 3)
	if len(got) == 0 || got[0] != "T1505.003" {
		t.Fatalf("Candidates = %v, want T1505.003 first", got)
	}
	if len(Candidates("T1090.001", 0)) != 0 {
		t.Fatal("zero candidates requested but got some")
	}
}

func TestValidateDedupesAndReportsUnknown(t *testing.T) {
	clean, changed, unknown := Validate([]string{"T1070.002", "T1685.006", "T1505.003", "T0000"})
	if len(unknown) != 1 || unknown[0] != "T0000" {
		t.Fatalf("unknown = %v", unknown)
	}
	if changed["T1070.002"] != "T1685.006" {
		t.Fatalf("changed = %v", changed)
	}
	if len(clean) != 2 {
		t.Fatalf("clean = %v, want dedupe to 2", clean)
	}
	// Ordering follows matrix order: persistence before defense-impairment.
	if clean[0] != "T1505.003" || clean[1] != "T1685.006" {
		t.Fatalf("clean order = %v", clean)
	}
}
