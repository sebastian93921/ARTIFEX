package agent

// Edge scenarios for the foothold tool surface: registration in all three tool
// sets, nil-store behaviour and user-visible wording. DB-backed cases skip
// without a configured DSN; global hooks are restored on cleanup.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastian93921/artifex/db"
)

func findCoreTool(tools []actool.CoreTool, name string) bool {
	for _, tc := range tools {
		if tc.Name() == name {
			return true
		}
	}
	return false
}

func getCoreTool(tools []actool.CoreTool, name string) actool.CoreTool {
	for _, tc := range tools {
		if tc.Name() == name {
			return tc
		}
	}
	return nil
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

// TC-AG-04: update/appraise/revoke/probe must re-check the row's asset against
// the caller task's scope; a task cannot write a row for an out-of-scope asset.
func TestFHEdgeCrossTaskWritesRefused(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	SetFootholdStore(d, nil)
	t.Cleanup(func() { SetFootholdStore(nil, nil) })
	SetFootholdPolicy(func(int64) FootholdPolicy {
		return FootholdPolicy{Enabled: true, MaxPerTask: 8}
	})
	t.Cleanup(func() { SetFootholdPolicy(nil) })

	taskA, err := d.CreateTask("scope-a", "goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("create task A: %v", err)
	}
	taskB, err := d.CreateTask("scope-b", "goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("create task B: %v", err)
	}
	assetA, err := d.Assets().UpsertRootDomain(db.UpsertRootDomainReq{Domain: "scope-a.test", TaskID: taskA.ID})
	if err != nil {
		t.Fatalf("asset A: %v", err)
	}
	if _, err := d.Assets().UpsertRootDomain(db.UpsertRootDomainReq{Domain: "scope-b.test", TaskID: taskB.ID}); err != nil {
		t.Fatalf("asset B: %v", err)
	}
	f, err := d.RegisterFoothold(db.FootholdInput{
		TaskID: taskA.ID, AssetID: assetA, Label: "scope-a-fh", Host: "scope-a.test",
		AccessKind: "ssh", AccessUser: "ops", AuthRef: "/tmp/scope-key",
		Privilege: "user", PersistKind: "none",
	}, 8)
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	ts := NewToolSet(nil, "")
	ts.SetTaskID(taskB.ID)
	tools := ts.footholdTools()
	for _, name := range []string{"foothold_update", "foothold_appraise", "foothold_revoke", "foothold_probe"} {
		tool := getCoreTool(tools, name)
		if tool == nil {
			t.Fatalf("%s missing", name)
		}
		res, err := tool.Call(context.Background(), json.RawMessage(fmt.Sprintf(`{"id":%d}`, f.ID)), nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !res.IsError {
			t.Errorf("%s allowed a cross-task write", name)
		}
		if !strings.Contains(res.Flatten(), "refused:") {
			t.Errorf("%s: %q", name, res.Flatten())
		}
	}

	// The owning task can still write the same row.
	ts.SetTaskID(taskA.ID)
	tool := getCoreTool(tools, "foothold_appraise")
	if tool == nil {
		t.Fatal("foothold_appraise missing")
	}
	res, err := tool.Call(context.Background(), json.RawMessage(fmt.Sprintf(`{"id":%d}`, f.ID)), nil)
	if err != nil || res.IsError {
		t.Fatalf("owning task appraise failed: err=%v body=%q", err, res.Flatten())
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
