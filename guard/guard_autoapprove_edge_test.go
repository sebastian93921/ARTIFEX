package guard

// Edge scenarios for full-auto-red-team approval: global vs instance decision
// and nil restoring human-in-the-loop. The ask-only boundary is enforced by
// applyIntercept's control flow (autoApproveDecision is called only in "ask").

import (
	"context"
	"encoding/json"
	"testing"
)

func TestFHEdgeAutoApproveGlobalAndInstance(t *testing.T) {
	defer SetAutoApprove(nil)
	globalCalls := 0
	SetAutoApprove(func(context.Context, string, json.RawMessage) (bool, string) {
		globalCalls++
		return true, "global"
	})
	g := New()
	if allow, reason := g.autoApproveDecision(context.Background(), "foothold_register", nil); !allow || reason != "global" {
		t.Fatalf("global decision not used: allow=%v reason=%q", allow, reason)
	}
	instanceCalls := 0
	g.SetAutoApprove(func(context.Context, string, json.RawMessage) (bool, string) {
		instanceCalls++
		return false, "instance-deny"
	})
	before := globalCalls
	if allow, reason := g.autoApproveDecision(context.Background(), "foothold_register", nil); allow || reason != "instance-deny" {
		t.Fatalf("instance decision did not override global: allow=%v reason=%q", allow, reason)
	}
	if globalCalls != before {
		t.Errorf("global decision consulted despite instance override")
	}
	SetAutoApprove(nil)
	g.SetAutoApprove(nil)
	if allow, reason := g.autoApproveDecision(context.Background(), "foothold_register", nil); allow || reason != "" {
		t.Errorf("nil decisions must restore human-in-the-loop: allow=%v reason=%q", allow, reason)
	}
	if instanceCalls != 1 {
		t.Errorf("unexpected instance call count %d", instanceCalls)
	}
}
