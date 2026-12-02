package agent

// Edge scenarios for the foothold tool surface: registration in all three tool
// sets, nil-store behaviour and user-visible wording. DB-backed cases skip
// without a configured DSN; global hooks are restored on cleanup.

import (
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

func findCoreTool(tools []actool.CoreTool, name string) bool {
	for _, tc := range tools {
		if tc.Name() == name {
			return true
		}
	}
	return false
}

// TC-AG-01: with a store injected, all foothold tools must reach all three sets.
func TestFHEdgeToolSurfaces(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	SetFootholdStore(d, nil)
	t.Cleanup(func() { SetFootholdStore(nil, nil) })
	ts := NewToolSet(nil, "")
	want := []string{
		"foothold_list", "foothold_register", "foothold_use", "foothold_purge",
		"foothold_update", "foothold_revoke", "foothold_appraise",
	}
	sets := map[string][]actool.CoreTool{
		"planner":    ts.PlannerTools(),
		"worker":     ts.WorkerTools(),
		"main agent": ts.MainAgentTools(),
	}
	for set, tools := range sets {
		for _, name := range want {
			if !findCoreTool(tools, name) {
				t.Errorf("%s tool set is missing %s", set, name)
			}
		}
	}
}

// TC-AG-02: nil store must not advertise foothold tools (fail closed).
func TestFHEdgeNilStoreNoAdvertisement(t *testing.T) {
	SetFootholdStore(nil, nil)
	ts := NewToolSet(nil, "")
	for _, tools := range [][]actool.CoreTool{ts.PlannerTools(), ts.WorkerTools(), ts.MainAgentTools()} {
		if findCoreTool(tools, "foothold_register") {
			t.Errorf("DEF candidate: foothold_register advertised with nil store")
		}
	}
}

// TC-AG-03: the prompt block must guide an empty registry and leak no internals.
func TestFHEdgePromptNoLeak(t *testing.T) {
	SetFootholdBrief(func(int64) string {
		return "[Foothold Registry] (no footholds yet — register it with foothold_register)"
	})
	t.Cleanup(func() { SetFootholdBrief(nil) })
	text := FootholdBlock(7, "")
	if !strings.Contains(text, "foothold_register") {
		t.Errorf("empty prompt did not tell the user how to register: %q", text)
	}
	for _, forbidden := range []string{"auth_ref", "purge_script", "marker_token"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("prompt leaked internal field %s", forbidden)
		}
	}
}
