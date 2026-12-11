package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/intercept"
)

type chainProvider struct {
	complete func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error)
}

func (p chainProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return p.complete(ctx, req)
}
func (p chainProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("test expects non-streaming"))
	}
}

type chainFixture struct {
	s   *Server
	ids []int64
}

func newChainServer(t *testing.T) *chainFixture {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	td := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{ctx: ctx, m: &Manager{pg: pg, dir: td, tasks: map[string]*Task{}},
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}, retestQueuePumps: map[int64]bool{}}
	if err := s.seedFindingRetester(); err != nil {
		t.Fatal(err)
	}
	s.seedFindingRetestQueueTools()
	s.seedConversationFindingTools()
	s.seedChainAnalyst()
	ids := make([]int64, 0, 3)
	for _, class := range []string{"chain-source", "chain-enabled", "chain-target"} {
		id, err := pg.AddFinding(0, 0, "chain-server-"+class, "Chain "+class, "high", "summary "+class, "original evidence "+class, "chain-server-test", nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	oldAugment, oldResolve, oldPrompt := agent.ToolAugment, agent.ToolResolve, agent.PromptOverride
	agent.ToolAugment = func(ctx context.Context, key string) ([]actool.CoreTool, agent.DeferredInfo, func()) {
		switch key {
		case db.ChainAnalystAgentKey:
			return s.chainAnalysisTools(), agent.DeferredInfo{}, func() {}
		case db.FindingRetestAgentKey:
			return s.findingRetestTools(), agent.DeferredInfo{}, func() {}
		default:
			return s.findingRetestQueueTools(), agent.DeferredInfo{}, func() {}
		}
	}
	agent.ToolResolve = nil
	agent.PromptOverride = func(string) (string, bool) { return agent.ChainAnalystDefaultPrompt, true }
	t.Cleanup(func() {
		cancel()
		waitChainIdle(t, s)
		agent.ToolAugment, agent.ToolResolve, agent.PromptOverride = oldAugment, oldResolve, oldPrompt
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN (SELECT conversation_id FROM chain_analyses WHERE finding_id = ANY($1::bigint[]))`, ids)
		_, _ = pg.Exec(`DELETE FROM findings WHERE worker='chain-server-test'`)
		pg.Close()
	})
	return &chainFixture{s: s, ids: ids}
}

func (f *chainFixture) useProvider(p chainProvider) {
	f.s.chatAgent = agent.NewChatAgent(p, "test", f.s.m.dir, nil, 10000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })
}

func waitChainIdle(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		s.chatMu.Lock()
		busy := len(s.chatBusy)
		s.chatMu.Unlock()
		s.retestQueueMu.Lock()
		pumps := len(s.retestQueuePumps)
		s.retestQueueMu.Unlock()
		if busy == 0 && pumps == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("chain analysis did not become idle")
}

func chainRequest(handler http.HandlerFunc, method string, id int64, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/", strings.NewReader(body))
	r.SetPathValue("id", strconv.FormatInt(id, 10))
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

func decodeChainResponse(t *testing.T, w *httptest.ResponseRecorder) (db.ChainAnalysis, bool) {
	t.Helper()
	var body struct {
		Analysis db.ChainAnalysis `json:"analysis"`
		Created  bool             `json:"created"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	return body.Analysis, body.Created
}

// chainSaveMessage builds a valid save_chain_analysis_result call for two links
// that only use selected findings.
func chainSaveMessage(source, mid, target int64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{
	  "links": [
	    {"from_finding_id": %d, "to_finding_id": %d, "status": "verified", "precondition": "admin session", "evidence": "captured request"},
	    {"from_finding_id": %d, "to_finding_id": %d, "status": "potential", "precondition": "internal reachability", "evidence": ""}
	  ],
	  "preconditions": ["internal reachability"],
	  "severity": {"recommended": "critical", "rationale": "demonstrated admin takeover", "demonstrated_impact": "admin"},
	  "summary": "chain summary",
	  "report_path": "chain-report.html"
	}`, source, mid, mid, target))
}

func TestChainAnalystSeededAndVisibleInRegistry(t *testing.T) {
	f := newChainServer(t)
	a, err := f.s.m.pg.GetAgentByKey(db.ChainAnalystAgentKey)
	if err != nil || a == nil {
		t.Fatalf("chain analyst missing: %+v %v", a, err)
	}
	if !a.Builtin || !a.Enabled || a.Role != "assistant" || a.Name != "Chain Vulnerability Analyst" {
		t.Fatalf("agent=%+v", a)
	}
	registry, err := f.s.chatAgentRegistry(f.s.m.pg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(registry, func(candidate *db.Agent) bool { return candidate.Key == db.ChainAnalystAgentKey }) {
		t.Fatal("chain analyst is not visible to the chat/A2A registry")
	}
	for _, key := range []string{"get_chain_analysis_context", "add_chain_findings", "save_chain_analysis_result", "search_findings", "queue_finding_retests", "collect_finding_retest_results"} {
		tool, err := f.s.m.pg.GetTool(key)
		if err != nil || tool == nil || !tool.Enabled || !slices.Contains(tool.Agents, db.ChainAnalystAgentKey) {
			t.Fatalf("tool %s not enabled and bound: %+v %v", key, tool, err)
		}
	}
	prompt := agent.BuiltinPromptSeeds()[db.ChainAnalystAgentKey]
	for _, needle := range []string{"existing findings", "assets", "traffic", "precondition", "verified", "potential", "blocked", "never invent", "expand testing", "demonstrated end impact", "not automatically", "Never modify"} {
		if !strings.Contains(prompt, needle) {
			t.Fatalf("prompt missing %q", needle)
		}
	}
}

func TestChainAnalysisHandlerCreatesLinkedConversation(t *testing.T) {
	f := newChainServer(t)
	source, enabled, target := f.ids[0], f.ids[1], f.ids[2]
	var calls atomic.Int32
	f.useProvider(chainProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		last := ""
		if len(req.Messages) > 0 {
			last = req.Messages[len(req.Messages)-1].Text()
		}
		if strings.Contains(last, "adjudication") {
			calls.Add(1)
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "chain-save", Name: "save_chain_analysis_result", Input: chainSaveMessage(source, enabled, target)}}}, "tool_use", llm.Usage{}, nil
		}
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("evidence pass")}}, "end_turn", llm.Usage{}, nil
	}})
	w := chainRequest(f.s.startFindingChainAnalysis, http.MethodPost, source, fmt.Sprintf(`{"finding_ids":[%d,%d],"notes":"chain it"}`, enabled, target))
	if w.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	analysis, created := decodeChainResponse(t, w)
	if !created || analysis.ConversationID == nil {
		t.Fatalf("analysis=%+v created=%t", analysis, created)
	}
	conv, err := f.s.m.pg.GetConversation(*analysis.ConversationID)
	if err != nil || conv == nil {
		t.Fatalf("conversation: %+v %v", conv, err)
	}
	if conv.AgentKey != db.ChainAnalystAgentKey {
		t.Fatalf("agent=%s", conv.AgentKey)
	}
	if strings.Join(conv.Participants, ",") != db.ChainAnalystAgentKey+",pentest" {
		t.Fatalf("participants=%v", conv.Participants)
	}
	if conv.ParentConversationID != nil {
		t.Fatal("chain conversation must be top-level")
	}
	waitChainIdle(t, f.s)
	if calls.Load() == 0 {
		t.Fatal("analyst never saved a conclusion")
	}
	sealed, _ := f.s.m.pg.ChainAnalysisForConversation(t.Context(), conv.ID)
	if sealed.Status != "completed" || sealed.Result == nil {
		t.Fatalf("sealed=%+v", sealed)
	}
	var result chainResult
	if err := json.Unmarshal(sealed.Result, &result); err != nil || len(result.Links) != 2 || result.Severity.Recommended != "critical" || result.ReportPath != "chain-report.html" {
		t.Fatalf("result=%s err=%v", sealed.Result, err)
	}
	finding, _ := f.s.m.pg.GetFinding(source)
	if finding.Severity != "high" || finding.Status != db.FindingPending || finding.Report != "" {
		t.Fatalf("chain analysis changed the finding: %+v", finding)
	}
	// The linked conversation and the finding history both expose the analysis.
	w = chainRequest(f.s.getConversationChainAnalysis, http.MethodGet, conv.ID, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"completed"`) {
		t.Fatalf("conversation chain: %d %s", w.Code, w.Body)
	}
	w = chainRequest(f.s.listFindingChainAnalyses, http.MethodGet, source, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"finding_ids":[`) {
		t.Fatalf("finding history: %d %s", w.Code, w.Body)
	}
}

func TestChainAnalysisParticipantAndScopeValidation(t *testing.T) {
	f := newChainServer(t)
	source, related := f.ids[0], f.ids[1]
	f.useProvider(chainProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("no conclusion")}}, "end_turn", llm.Usage{}, nil
	}})
	for _, tc := range []struct {
		name string
		body string
		code int
	}{
		{"missing analyst", fmt.Sprintf(`{"participants":["pentest"],"finding_ids":[%d]}`, related), http.StatusBadRequest},
		{"unknown participant", fmt.Sprintf(`{"participants":["chain_analyst","nope"],"finding_ids":[%d]}`, related), http.StatusBadRequest},
		{"too many participants", fmt.Sprintf(`{"participants":["chain_analyst","pentest","retester","auto"]}`), http.StatusBadRequest},
		{"notes too long", fmt.Sprintf(`{"notes":%q}`, strings.Repeat("文", 4001)), http.StatusBadRequest},
		{"unknown related finding", `{"finding_ids":[999999999]}`, http.StatusBadRequest},
		{"unknown source finding", `{}`, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := source
			if tc.name == "unknown source finding" {
				id = 999999999
			}
			w := chainRequest(f.s.startFindingChainAnalysis, http.MethodPost, id, tc.body)
			if w.Code != tc.code {
				t.Fatalf("code=%d want=%d body=%s", w.Code, tc.code, w.Body)
			}
		})
	}
	// Only the analyst is selected: a specialist joins by default within the cap.
	w := chainRequest(f.s.startFindingChainAnalysis, http.MethodPost, source, `{"participants":["chain_analyst"]}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("default specialist: %d %s", w.Code, w.Body)
	}
	analysis, _ := decodeChainResponse(t, w)
	conv, _ := f.s.m.pg.GetConversation(*analysis.ConversationID)
	if len(conv.Participants) != 2 || conv.Participants[0] != db.ChainAnalystAgentKey || conv.Participants[1] != "pentest" {
		t.Fatalf("participants=%v", conv.Participants)
	}
	waitChainIdle(t, f.s)
}

func TestChainAnalysisAutoAddsFindingsWhenSourceOnly(t *testing.T) {
	f := newChainServer(t)
	source, related, outside := f.ids[0], f.ids[1], f.ids[2]
	analysis, conv, _, err := f.s.m.pg.CreateChainAnalysis(t.Context(), source, nil, "", []string{db.ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.s.m.pg.StartChainAnalysis(t.Context(), analysis.ID); err != nil || !ok {
		t.Fatalf("start=%t err=%v", ok, err)
	}
	ctx := agent.WithRunInfo(intercept.WithConvID(t.Context(), conv.ID),
		agent.RunInfo{SessionID: multiAgentSessionID(conv.ID, db.ChainAnalystAgentKey)})
	add := f.s.chainAnalysisTools()[1]
	if res, err := add.Call(intercept.WithConvID(t.Context(), conv.ID), json.RawMessage(fmt.Sprintf(`{"finding_ids":[%d]}`, related)), nil); err != nil || !res.IsError {
		t.Fatalf("missing run identity accepted: %v %s", err, res.Flatten())
	}
	specialistCtx := agent.WithRunInfo(intercept.WithConvID(t.Context(), conv.ID),
		agent.RunInfo{SessionID: multiAgentSessionID(conv.ID, "pentest")})
	if res, err := add.Call(specialistCtx, json.RawMessage(fmt.Sprintf(`{"finding_ids":[%d]}`, related)), nil); err != nil || !res.IsError {
		t.Fatalf("specialist run accepted: %v %s", err, res.Flatten())
	}
	if res, err := add.Call(ctx, json.RawMessage(fmt.Sprintf(`{"finding_ids":[%d]}`, source)), nil); err != nil || !res.IsError {
		t.Fatalf("source-only add accepted: %v %s", err, res.Flatten())
	}
	if res, err := add.Call(ctx, json.RawMessage(fmt.Sprintf(`{"finding_ids":["%d","%d"]}`, related, outside)), nil); err != nil || res.IsError {
		t.Fatalf("add findings: %v %s", err, res.Flatten())
	}
	sealed, err := f.s.m.pg.ChainAnalysisForConversation(t.Context(), conv.ID)
	if err != nil || sealed == nil || len(sealed.FindingIDs) != 3 {
		t.Fatalf("selection=%v err=%v", sealed, err)
	}
	if res, err := add.Call(ctx, json.RawMessage(fmt.Sprintf(`{"finding_ids":[%d]}`, outside)), nil); err != nil || !res.IsError {
		t.Fatalf("second expansion accepted: %v %s", err, res.Flatten())
	}
	if err := f.s.m.pg.FinishChainAnalysis(analysis.ID, "stopped", "test"); err != nil {
		t.Fatal(err)
	}
	explicit, explicitConv, _, err := f.s.m.pg.CreateChainAnalysis(t.Context(), source, []int64{related}, "", []string{db.ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	_ = explicit
	explicitCtx := agent.WithRunInfo(intercept.WithConvID(t.Context(), explicitConv.ID),
		agent.RunInfo{SessionID: multiAgentSessionID(explicitConv.ID, db.ChainAnalystAgentKey)})
	if res, err := add.Call(explicitCtx, json.RawMessage(fmt.Sprintf(`{"finding_ids":[%d]}`, outside)), nil); err != nil || !res.IsError {
		t.Fatalf("operator-selected chain widened: %v %s", err, res.Flatten())
	}
}

func TestChainAnalysisNoUnconfirmedExecution(t *testing.T) {
	f := newChainServer(t)
	source, related, outside := f.ids[0], f.ids[1], f.ids[2]
	analysis, conv, _, err := f.s.m.pg.CreateChainAnalysis(t.Context(), source, []int64{related}, "", []string{db.ChainAnalystAgentKey, "pentest"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := f.s.m.pg.StartChainAnalysis(t.Context(), analysis.ID); !ok {
		t.Fatal("start failed")
	}
	// Creating the analysis must not run the model: no turn, no result.
	if sealed, _ := f.s.m.pg.ChainAnalysisForConversation(t.Context(), conv.ID); sealed.Result != nil {
		t.Fatal("analysis produced a result without confirmation")
	}
	ctx := intercept.WithConvID(t.Context(), conv.ID)
	// A direct tool call stands in for the analyst's adjudication phase of its own
	// run; Phase 1 (no adjudication marker) must not be able to seal the result.
	saveCtx := agent.WithRunInfo(withChainAdjudication(ctx, conv.ID, db.ChainAnalystAgentKey),
		agent.RunInfo{SessionID: multiAgentSessionID(conv.ID, db.ChainAnalystAgentKey)})
	phase1Ctx := agent.WithRunInfo(ctx, agent.RunInfo{SessionID: multiAgentSessionID(conv.ID, db.ChainAnalystAgentKey)})
	// A conclusion naming an unselected finding is refused.
	bad := json.RawMessage(fmt.Sprintf(`{"links":[{"from_finding_id":%d,"to_finding_id":%d,"status":"verified","evidence":"x"}],"severity":{"rationale":"r"},"summary":"s"}`, source, outside))
	res, err := f.s.chainAnalysisTools()[2].Call(saveCtx, bad, nil)
	if err != nil || !res.IsError {
		t.Fatalf("out-of-scope link accepted: %v %s", err, res.Flatten())
	}
	// A verified link without evidence, a potential link without a precondition,
	// a duplicate pair and a severity without links are all refused.
	for _, body := range []string{
		fmt.Sprintf(`{"links":[{"from_finding_id":%d,"to_finding_id":%d,"status":"verified"}],"severity":{"rationale":"r"},"summary":"s"}`, source, related),
		fmt.Sprintf(`{"links":[{"from_finding_id":%d,"to_finding_id":%d,"status":"potential"}],"severity":{"rationale":"r"},"summary":"s"}`, source, related),
		fmt.Sprintf(`{"links":[{"from_finding_id":%d,"to_finding_id":%d,"status":"potential","precondition":"p"},{"from_finding_id":%d,"to_finding_id":%d,"status":"potential","precondition":"p"}],"severity":{"rationale":"r"},"summary":"s"}`, source, related, source, related),
		`{"links":[],"severity":{"recommended":"high","rationale":"r"},"summary":"s"}`,
		`{"links":[],"summary":" "}`,
	} {
		res, err := f.s.chainAnalysisTools()[2].Call(saveCtx, json.RawMessage(body), nil)
		if err != nil || !res.IsError {
			t.Fatalf("invalid conclusion accepted: %s %v %s", body, err, res.Flatten())
		}
	}
	// The evidence pass has no adjudication marker, so it cannot lock Phase 3 out.
	if res, err := f.s.chainAnalysisTools()[2].Call(phase1Ctx, json.RawMessage(`{"links":[],"severity":{"rationale":"early"},"summary":"sealed too early"}`), nil); err != nil || !res.IsError {
		t.Fatalf("phase 1 sealed the conclusion: %v %s", err, res.Flatten())
	}
	if sealed, _ := f.s.m.pg.ChainAnalysisForConversation(t.Context(), conv.ID); sealed.Result != nil {
		t.Fatalf("phase 1 wrote a result: %s", sealed.Result)
	}
	// Empty summary variants and no-conversation calls are refused too.
	if res, _ := f.s.chainAnalysisTools()[0].Call(t.Context(), nil, nil); !res.IsError {
		t.Fatal("chain context accepted outside a conversation")
	}
	// A valid conclusion saves once; a different second one is refused.
	res, err = f.s.chainAnalysisTools()[2].Call(saveCtx, json.RawMessage(`{"links":[],"severity":{"rationale":"no path"},"summary":"no chain demonstrated"}`), nil)
	if err != nil || res.IsError {
		t.Fatalf("valid conclusion refused: %v %s", err, res.Flatten())
	}
	res, err = f.s.chainAnalysisTools()[2].Call(saveCtx, json.RawMessage(`{"links":[],"severity":{"rationale":"different"},"summary":"different"}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("second conclusion accepted: %v %s", err, res.Flatten())
	}
	if sealed, _ := f.s.m.pg.ChainAnalysisForConversation(t.Context(), conv.ID); sealed.Result == nil || !strings.Contains(string(sealed.Result), "no chain demonstrated") {
		t.Fatalf("result=%s", sealed.Result)
	}
	// The queue tool may only retest selected findings.
	input, _ := json.Marshal(map[string]any{"finding_ids": []int64{outside}})
	qres, err := f.s.findingRetestQueueTools()[0].Call(ctx, input, nil)
	if err != nil || !qres.IsError || !strings.Contains(qres.Flatten(), "selected") {
		t.Fatalf("out-of-scope retest queued: %v %s", err, qres.Flatten())
	}
	if err := f.s.m.pg.FinishChainAnalysis(analysis.ID, "stopped", "test"); err != nil {
		t.Fatal(err)
	}
}

// TestChainAnalysisToolsReachTheAnalystThroughHostPipeline is the H1 regression:
// the seeded chain tools must arrive through the real hostTools/wireAgentAugment
// path, because production installs no test ToolAugment stub. Without this wiring
// the HTTP preflight passes but every run fails at finishChainAnalysis.
func TestChainAnalysisToolsReachTheAnalystThroughHostPipeline(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{ctx: context.Background(), m: &Manager{pg: pg, dir: t.TempDir(), tasks: map[string]*Task{}},
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}, retestQueuePumps: map[int64]bool{}}
	s.seedChainAnalyst()
	oldAugment, oldResolve := agent.ToolAugment, agent.ToolResolve
	t.Cleanup(func() {
		agent.ToolAugment, agent.ToolResolve = oldAugment, oldResolve
		_, _ = pg.Exec(`DELETE FROM settings WHERE key IN ('chain_analyst_tool_bindings_v1')`)
		pg.Close()
	})
	wireAgentAugment(pg, t.TempDir(), s.hostTools)
	wireTools(pg, nil)

	chainToolNames := []string{"get_chain_analysis_context", "add_chain_findings", "save_chain_analysis_result",
		"search_findings", "queue_finding_retests", "collect_finding_retest_results"}
	tools, _, cleanup := agent.AugmentTools(context.Background(), db.ChainAnalystAgentKey, actool.DefaultTools())
	cleanup()
	names := map[string]bool{}
	for _, tool := range tools {
		names[tool.Name()] = true
	}
	for _, want := range chainToolNames {
		if !names[want] {
			t.Fatalf("chain analyst is missing %s through hostTools: %v", want, names)
		}
	}
	// Binding still decides visibility: another agent never receives them.
	other, _, cleanupOther := agent.AugmentTools(context.Background(), "auto", actool.DefaultTools())
	cleanupOther()
	for _, tool := range other {
		if tool.Name() == "save_chain_analysis_result" || tool.Name() == "get_chain_analysis_context" {
			t.Fatalf("chain tool leaked to auto: %s", tool.Name())
		}
	}
}

// TestChainAnalysisRunIsAnalysisOnly is the H4 regression: every participant of a
// chain-analysis thread runs read/analysis-only, so injected evidence text cannot
// turn the turn into shell, file-write, fetch or MCP activity.
func TestChainAnalysisRunIsAnalysisOnly(t *testing.T) {
	f := newChainServer(t)
	var mu sync.Mutex
	offered := map[string]bool{}
	f.useProvider(chainProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		mu.Lock()
		for _, tool := range req.Tools {
			offered[tool.Name] = true
		}
		mu.Unlock()
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("evidence pass")}}, "end_turn", llm.Usage{}, nil
	}})
	w := chainRequest(f.s.startFindingChainAnalysis, http.MethodPost, f.ids[0], fmt.Sprintf(`{"finding_ids":[%d]}`, f.ids[1]))
	if w.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	waitChainIdle(t, f.s)
	mu.Lock()
	defer mu.Unlock()
	if len(offered) == 0 {
		t.Fatal("provider saw no tools")
	}
	for _, banned := range []string{"Bash", "Write", "Edit", "MultiEdit", "Skill"} {
		if offered[banned] {
			t.Fatalf("analysis-only run was offered %s: %v", banned, offered)
		}
	}
	for name := range offered {
		if strings.HasPrefix(name, "shell_") || strings.HasPrefix(name, "mcp__") {
			t.Fatalf("analysis-only run was offered %s: %v", name, offered)
		}
	}
	if !offered["get_chain_analysis_context"] || !offered["add_chain_findings"] || !offered["save_chain_analysis_result"] {
		t.Fatalf("chain tools missing from the analysis-only run: %v", offered)
	}
}

// TestChainAnalystBindingsMigrateOnce is the L3 regression: the default read
// bindings are a one-time migration, so a restart cannot silently re-add a tool an
// operator deliberately unbound from the chain analyst.
func TestChainAnalystBindingsMigrateOnce(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{m: &Manager{pg: pg}}
	t.Cleanup(func() {
		_ = pg.AddAgentToToolBinding(db.ChainAnalystAgentKey, []string{"search_findings"})
		_, _ = pg.Exec(`DELETE FROM settings WHERE key='chain_analyst_tool_bindings_v1'`)
		pg.Close()
	})
	if _, err := pg.Exec(`DELETE FROM settings WHERE key='chain_analyst_tool_bindings_v1'`); err != nil {
		t.Fatal(err)
	}
	s.seedChainAnalyst()
	if err := pg.RemoveAgentFromTool(db.ChainAnalystAgentKey, "search_findings"); err != nil {
		t.Fatal(err)
	}
	s.seedChainAnalyst()
	tool, err := pg.GetTool("search_findings")
	if err != nil || tool == nil {
		t.Fatalf("search_findings row: %+v %v", tool, err)
	}
	if slices.Contains(tool.Agents, db.ChainAnalystAgentKey) {
		t.Fatalf("restart re-bound a tool the operator removed: %v", tool.Agents)
	}
}
