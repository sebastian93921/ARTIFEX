package db

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

func chainDB(t *testing.T) (*DB, []int64) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	ids := make([]int64, 0, 3)
	for _, spec := range []struct{ class, severity string }{{"chain-source", "high"}, {"chain-enabled", "medium"}, {"chain-blocked", "low"}} {
		id, err := d.AddFinding(0, 0, spec.class, "Chain finding "+spec.class, spec.severity, "summary for "+spec.class, "original evidence "+spec.class, "chain-test", nil)
		if err != nil {
			d.Close()
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM conversations WHERE id IN (SELECT conversation_id FROM chain_analyses WHERE finding_id = ANY($1::bigint[]))`, ids)
		_, _ = d.Exec(`DELETE FROM findings WHERE worker='chain-test'`)
		d.Close()
	})
	return d, ids
}

func TestChainAnalysisAddsFindingsOnlyWhenSourceOnly(t *testing.T) {
	d, ids := chainDB(t)
	ctx := t.Context()
	a, c, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if len(a.FindingIDs) != 1 {
		t.Fatalf("source-only selection = %v", a.FindingIDs)
	}
	added, all, err := d.AddChainFindings(ctx, c.ID, []int64{ids[1], ids[2], ids[1]})
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 2 || len(all) != 3 || all[0] != ids[0] || all[1] != ids[1] || all[2] != ids[2] {
		t.Fatalf("added=%v all=%v", added, all)
	}
	if _, snapshots, err := d.ChainAnalysisContext(ctx, c.ID); err != nil || len(snapshots) != 3 {
		t.Fatalf("snapshots=%d err=%v", len(snapshots), err)
	}
	if _, _, err := d.AddChainFindings(ctx, c.ID, []int64{ids[1]}); err == nil {
		t.Fatal("a second expansion should be refused once related findings are selected")
	}
	if err := d.FinishChainAnalysis(a.ID, "stopped", "test"); err != nil {
		t.Fatal(err)
	}

	// A source-only analysis must still validate every provided ID.
	invalid, invalidConv, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.AddChainFindings(ctx, invalidConv.ID, []int64{ids[2], 999999999}); err == nil {
		t.Fatal("a non-existent finding should be refused")
	}
	if got, _ := d.ChainAnalysisForConversation(ctx, invalidConv.ID); got == nil || len(got.FindingIDs) != 1 {
		t.Fatalf("refused addition changed selection: %+v", got)
	}
	if err := d.FinishChainAnalysis(invalid.ID, "stopped", "test"); err != nil {
		t.Fatal(err)
	}

	for _, input := range [][]int64{{}, {0}, {-1}} {
		bad, badConv, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := d.AddChainFindings(ctx, badConv.ID, input); err == nil {
			t.Fatalf("invalid input %v was accepted", input)
		}
		if err := d.FinishChainAnalysis(bad.ID, "stopped", "test"); err != nil {
			t.Fatal(err)
		}
	}

	noop, noopConv, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.AddChainFindings(ctx, noopConv.ID, []int64{ids[0]}); err == nil {
		t.Fatal("adding only the source finding should be refused")
	}
	if err := d.FinishChainAnalysis(noop.ID, "stopped", "test"); err != nil {
		t.Fatal(err)
	}

	// A saved conclusion freezes the selection even while the run is still
	// marked running.
	sealed, sealedConv, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.StartChainAnalysis(ctx, sealed.ID); err != nil || !ok {
		t.Fatalf("start=%t err=%v", ok, err)
	}
	if err := d.SaveChainAnalysisResult(ctx, sealedConv.ID, json.RawMessage(`{"links":[],"summary":"complete"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.AddChainFindings(ctx, sealedConv.ID, []int64{ids[1]}); err == nil {
		t.Fatal("selection changed after the conclusion was saved")
	}
	if err := d.FinishChainAnalysis(sealed.ID, "completed", ""); err != nil {
		t.Fatal(err)
	}

	// An ended analysis cannot be expanded.
	ended, endedConv, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.FinishChainAnalysis(ended.ID, "stopped", "test"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.AddChainFindings(ctx, endedConv.ID, []int64{ids[1]}); err == nil {
		t.Fatal("an ended analysis was expanded")
	}

	// The 10-finding cap is inclusive of the source.
	extra := make([]int64, 0, 8)
	for i := 0; i < 8; i++ {
		id, err := d.AddFinding(0, 0, "chain-extra", "Chain extra", "low", "summary", "evidence", "chain-test", nil)
		if err != nil {
			t.Fatal(err)
		}
		extra = append(extra, id)
	}
	capped, cappedConv, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.AddChainFindings(ctx, cappedConv.ID, append([]int64{ids[1], ids[2]}, extra...)); err == nil {
		t.Fatal("11 findings were accepted")
	}
	if _, all, err := d.AddChainFindings(ctx, cappedConv.ID, append([]int64{ids[1], ids[2]}, extra[:7]...)); err != nil || len(all) != 10 {
		t.Fatalf("9 related findings: all=%v err=%v", all, err)
	}
	if err := d.FinishChainAnalysis(capped.ID, "stopped", "test"); err != nil {
		t.Fatal(err)
	}

	explicit, explicitConv, _, err := d.CreateChainAnalysis(ctx, ids[0], []int64{ids[1]}, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if len(explicit.FindingIDs) != 2 {
		t.Fatalf("explicit selection = %v", explicit.FindingIDs)
	}
	if _, _, err := d.AddChainFindings(ctx, explicitConv.ID, []int64{ids[2]}); err == nil {
		t.Fatal("an operator-selected chain must not be widened")
	}
}

func TestChainAnalysisCreateSnapshotsSelection(t *testing.T) {
	d, ids := chainDB(t)
	ctx := t.Context()
	a, c, created, err := d.CreateChainAnalysis(ctx, ids[0], []int64{ids[1], ids[0], ids[2], ids[1]}, "  operator note  ", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil || !created {
		t.Fatalf("create=%t err=%v", created, err)
	}
	if c == nil || c.AgentKey != ChainAnalystAgentKey {
		t.Fatalf("conversation=%+v", c)
	}
	want := []int64{ids[0], ids[1], ids[2]}
	if len(a.FindingIDs) != len(want) {
		t.Fatalf("finding ids=%v", a.FindingIDs)
	}
	for i := range want {
		if a.FindingIDs[i] != want[i] {
			t.Fatalf("order=%v want source first", a.FindingIDs)
		}
	}
	if a.Notes != "operator note" || a.Status != "pending" {
		t.Fatalf("analysis=%+v", a)
	}
	var body string
	if err := d.QueryRow(`SELECT detail FROM conversation_activities WHERE conversation_id=$1 AND kind='user' ORDER BY id LIMIT 1`, c.ID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"original evidence chain-source", "original evidence chain-enabled", "Operator notes", "operator note", "never probe new targets"} {
		if !strings.Contains(body, strings.TrimPrefix(needle, "#")) && !strings.Contains(body, needle) {
			t.Fatalf("initial message missing %q:\n%s", needle, body)
		}
	}
	analyses, err := d.ListChainAnalyses(ids[0])
	if err != nil || len(analyses) != 1 || analyses[0].ID != a.ID {
		t.Fatalf("history=%v err=%v", analyses, err)
	}
	if analyses[0].Result != nil {
		t.Fatal("history leaked a result before it was saved")
	}
}

func TestChainAnalysisActiveDeduplication(t *testing.T) {
	d, ids := chainDB(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	createdCount := 0
	idsSeen := map[int64]bool{}
	for range 8 {
		wg.Go(func() {
			a, _, created, err := d.CreateChainAnalysis(t.Context(), ids[0], []int64{ids[1]}, "", []string{ChainAnalystAgentKey, "pentest"})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			idsSeen[a.ID] = true
			if created {
				createdCount++
			}
		})
	}
	wg.Wait()
	if createdCount != 1 || len(idsSeen) != 1 {
		t.Fatalf("created=%d analyses=%v", createdCount, idsSeen)
	}
	rows, _ := d.ListChainAnalyses(ids[0])
	if len(rows) != 1 {
		t.Fatalf("history=%v", rows)
	}
	if err := d.FinishChainAnalysis(rows[0].ID, "stopped", "done"); err != nil {
		t.Fatal(err)
	}
	next, _, created, err := d.CreateChainAnalysis(t.Context(), ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil || !created || next.ID == rows[0].ID {
		t.Fatalf("new analysis blocked: %+v created=%t err=%v", next, created, err)
	}
}

func TestChainAnalysisResultLifecycleAndAdvisoryOnly(t *testing.T) {
	d, ids := chainDB(t)
	ctx := t.Context()
	a, c, _, err := d.CreateChainAnalysis(ctx, ids[0], []int64{ids[1], ids[2]}, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	before, err := d.GetFinding(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	result := json.RawMessage(`{"links":[{"from_finding_id":` + jsonInt(ids[0]) + `,"to_finding_id":` + jsonInt(ids[1]) + `,"status":"verified","precondition":"admin session","evidence":"captured request"}],"preconditions":["reachable internal host"],"severity":{"recommended":"critical","rationale":"demonstrated admin takeover","demonstrated_impact":"admin"},"summary":"chain works"}`)
	if err := d.SaveChainAnalysisResult(ctx, c.ID, result); !errors.Is(err, ErrChainAnalysisNotRunning) {
		t.Fatalf("pending accepted result: %v", err)
	}
	if ok, err := d.StartChainAnalysis(ctx, a.ID); err != nil || !ok {
		t.Fatalf("start=%t err=%v", ok, err)
	}
	for range 2 {
		if err := d.SaveChainAnalysisResult(ctx, c.ID, result); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.SaveChainAnalysisResult(ctx, c.ID, json.RawMessage(`{"links":[],"summary":"different"}`)); !errors.Is(err, ErrChainAnalysisNotRunning) {
		t.Fatal("overwrote a saved result", err)
	}
	if err := d.FinishChainAnalysis(a.ID, "completed", ""); err != nil {
		t.Fatal(err)
	}
	sealed, err := d.ChainAnalysisForConversation(ctx, c.ID)
	if err != nil || sealed.Status != "completed" || sealed.Result == nil {
		t.Fatalf("sealed=%+v err=%v", sealed, err)
	}
	var parsed chainResultCheck
	if err := json.Unmarshal(sealed.Result, &parsed); err != nil || len(parsed.Links) != 1 || parsed.Links[0].Status != "verified" {
		t.Fatalf("result=%s err=%v", sealed.Result, err)
	}
	after, err := d.GetFinding(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != before.Status || after.Severity != before.Severity || after.Evidence != before.Evidence || after.Report != before.Report {
		t.Fatalf("chain analysis changed the finding: before=%+v after=%+v", before, after)
	}
	if err := d.FinishChainAnalysis(a.ID, "completed", ""); err != nil {
		t.Fatal(err)
	}
}

func TestChainAnalysisCompletionWithoutResultFails(t *testing.T) {
	d, ids := chainDB(t)
	ctx := t.Context()
	a, c, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.StartChainAnalysis(ctx, a.ID); !ok {
		t.Fatal("start failed")
	}
	if err := d.FinishChainAnalysis(a.ID, "completed", ""); err != nil {
		t.Fatal(err)
	}
	sealed, _ := d.ChainAnalysisForConversation(ctx, c.ID)
	if sealed.Status != "failed" || sealed.Error == "" || sealed.FinishedAt == nil {
		t.Fatalf("completion without a conclusion was reported successful: %+v", sealed)
	}
	if err := d.FinishChainAnalysis(a.ID, "completed", ""); err != nil {
		t.Fatal("replay not idempotent", err)
	}
}

func TestChainAnalysisStopKeepsPartialResultAndRecovery(t *testing.T) {
	d, ids := chainDB(t)
	ctx := t.Context()
	a, c, _, err := d.CreateChainAnalysis(ctx, ids[0], []int64{ids[1]}, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.StartChainAnalysis(ctx, a.ID); !ok {
		t.Fatal("start failed")
	}
	partial := json.RawMessage(`{"links":[],"summary":"partial"}`)
	if err := d.SaveChainAnalysisResult(ctx, c.ID, partial); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishChainAnalysis(a.ID, "stopped", "stopped by user"); err != nil {
		t.Fatal(err)
	}
	sealed, _ := d.ChainAnalysisForConversation(ctx, c.ID)
	if sealed.Status != "stopped" || sealed.Result == nil || sealed.Error != "stopped by user" {
		t.Fatalf("stopped analysis=%+v", sealed)
	}
	if err := d.SaveChainAnalysisResult(ctx, c.ID, partial); !errors.Is(err, ErrChainAnalysisNotRunning) {
		t.Fatal("stopped analysis accepted a result")
	}
	next, _, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.StartChainAnalysis(ctx, next.ID); !ok {
		t.Fatal("second start failed")
	}
	if err := d.RecoverChainAnalyses(); err != nil {
		t.Fatal(err)
	}
	recovered, _ := d.ChainAnalysisByID(next.ID)
	if recovered.Status != "stopped" || recovered.FinishedAt == nil {
		t.Fatalf("recovery=%+v", recovered)
	}
}

func TestChainAnalysisDeletionAndValidation(t *testing.T) {
	d, ids := chainDB(t)
	ctx := t.Context()
	if _, _, _, err := d.CreateChainAnalysis(ctx, ids[0], []int64{999999999}, "", []string{ChainAnalystAgentKey, "pentest"}); err == nil {
		t.Fatal("missing related finding accepted")
	}
	if _, _, _, err := d.CreateChainAnalysis(ctx, ids[0], []int64{-1}, "", []string{ChainAnalystAgentKey, "pentest"}); err == nil {
		t.Fatal("negative finding id accepted")
	}
	if _, _, _, err := d.CreateChainAnalysis(ctx, 999999999, nil, "", []string{ChainAnalystAgentKey, "pentest"}); err == nil {
		t.Fatal("missing source finding accepted")
	}
	a, c, _, err := d.CreateChainAnalysis(ctx, ids[0], []int64{ids[1]}, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteConversation(c.ID); err != nil {
		t.Fatal(err)
	}
	rows, _ := d.ListChainAnalyses(ids[0])
	if len(rows) != 1 || rows[0].ConversationID != nil || rows[0].Status != "stopped" {
		t.Fatalf("deleted conversation analysis=%+v", rows)
	}
	if _, _, _, err := d.CreateChainAnalysis(ctx, ids[0], nil, "", []string{ChainAnalystAgentKey, "pentest"}); err != nil {
		t.Fatal("deleted session blocks retry", err)
	}
	if _, err := d.DeleteFinding(ids[0]); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := d.QueryRow(`SELECT count(*) FROM chain_analyses WHERE id=$1`, a.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("finding deletion did not cascade: %d %v", count, err)
	}
}

func TestChainAnalysisContextReturnsOrderedSnapshotsAndConstraints(t *testing.T) {
	d, ids := chainDB(t)
	ctx := t.Context()
	a, c, _, err := d.CreateChainAnalysis(ctx, ids[0], []int64{ids[2], ids[1]}, "", []string{ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	loaded, snapshots, err := d.ChainAnalysisContext(ctx, c.ID)
	if err != nil || loaded == nil {
		t.Fatalf("context=%+v err=%v", loaded, err)
	}
	if len(snapshots) != 3 {
		t.Fatalf("snapshots=%d", len(snapshots))
	}
	for i, want := range a.FindingIDs {
		if got := int64Field(snapshots[i].Finding, "id"); got != want {
			t.Fatalf("snapshot order %d=%d want %d", i, got, want)
		}
		if evidence := firstNonEmptyString(snapshots[i].Finding, "evidence"); !strings.Contains(evidence, "original evidence") {
			t.Fatalf("snapshot %d lost evidence: %q", i, evidence)
		}
	}
}

type chainResultCheck struct {
	Links []struct {
		Status string `json:"status"`
	} `json:"links"`
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
