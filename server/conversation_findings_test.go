package server

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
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
		_, _ = s.m.pg.Exec(`DELETE FROM settings WHERE key='conversation_finding_tools_bindings_v1'`)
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

func TestSeedConversationFindingToolsBindsChatAgents(t *testing.T) {
	s, _ := newRetestServer(t)
	s.seedConversationFindingTools()
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM tools WHERE key='search_findings'`)
		_, _ = s.m.pg.Exec(`DELETE FROM settings WHERE key='conversation_finding_tools_bindings_v1'`)
	})
	tool, err := s.m.pg.GetTool("search_findings")
	if err != nil || tool == nil || !tool.Enabled {
		t.Fatalf("tool=%+v err=%v", tool, err)
	}
	for _, key := range []string{"auto", "pentest", "retester"} {
		if !slices.Contains(tool.Agents, key) {
			t.Fatalf("%s not bound: %v", key, tool.Agents)
		}
	}
}
