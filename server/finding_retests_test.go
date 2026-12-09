package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/intercept"
	"github.com/sebastianmkk/artifex/locale"
)

type retestProvider struct {
	complete func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error)
}

func (p retestProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return p.complete(ctx, req)
}
func (p retestProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("test expects non-streaming"))
	}
}

func newRetestServer(t *testing.T) (*Server, int64) {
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
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	if err := s.seedFindingRetester(); err != nil {
		t.Fatal(err)
	}
	fid, err := pg.AddFinding(0, 0, "retest-server", "复测测试", "high", "summary", "original proof", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	oldAugment, oldResolve, oldPrompt := agent.ToolAugment, agent.ToolResolve, agent.PromptOverride
	agent.ToolAugment = func(context.Context, string) ([]actool.CoreTool, agent.DeferredInfo, func()) {
		return s.findingRetestTools(), agent.DeferredInfo{}, func() {}
	}
	agent.ToolResolve = nil
	agent.PromptOverride = func(string) (string, bool) { return agent.RetesterDefaultPrompt, true }
	t.Cleanup(func() {
		cancel()
		waitRetestIdle(t, s)
		agent.ToolAugment, agent.ToolResolve, agent.PromptOverride = oldAugment, oldResolve, oldPrompt
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id IN (SELECT conversation_id FROM finding_retests WHERE finding_id=$1)`, fid)
		_, _ = pg.DeleteFinding(fid)
		pg.Close()
	})
	return s, fid
}

func setRetestProvider(s *Server, p retestProvider) {
	s.chatAgent = agent.NewChatAgent(p, "test", s.m.dir, nil, 10000)
	s.chatAgent.SetNonStreaming(func() bool { return true })
}

func retestRequest(handler http.HandlerFunc, method string, id int64, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/", strings.NewReader(body))
	r.SetPathValue("id", strconv.FormatInt(id, 10))
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

func waitRetestIdle(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.chatMu.Lock()
		n := len(s.chatBusy)
		s.chatMu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("conversation did not become idle")
}

func TestRetestActiveStatusLifecycle(t *testing.T) {
	s, fid := newRetestServer(t)
	check := func(want string, conversationID int64) {
		t.Helper()
		w := retestRequest(s.listActiveFindingRetests, http.MethodGet, 0, "")
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var body struct {
			Retests []db.ActiveFindingRetest `json:"retests"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		var matches []db.ActiveFindingRetest
		for _, item := range body.Retests {
			if item.FindingID == fid {
				matches = append(matches, item)
			}
		}
		if want == "" {
			if len(matches) != 0 {
				t.Fatalf("terminal retest still active: %+v", matches)
			}
		} else if len(matches) != 1 || matches[0].Status != want || matches[0].ConversationID != conversationID {
			t.Fatalf("active=%+v want status=%s conversation=%d", matches, want, conversationID)
		}
		for _, field := range []string{`"snapshot"`, `"evidence"`, `"notes"`, `"summary"`} {
			if strings.Contains(w.Body.String(), field) {
				t.Fatalf("status response leaks %s", field)
			}
		}
	}
	check("", 0)
	for _, terminal := range []string{"completed", "failed", "stopped"} {
		r, c, _, err := s.m.pg.CreateFindingRetest(t.Context(), fid, "private notes")
		if err != nil {
			t.Fatal(err)
		}
		check("pending", c.ID)
		if _, err := s.m.pg.StartFindingRetest(t.Context(), r.ID); err != nil {
			t.Fatal(err)
		}
		check("running", c.ID)
		if terminal == "completed" {
			if err := s.m.pg.RecordFindingRetestResult(t.Context(), c.ID, "fixed", "summary", "proof"); err != nil {
				t.Fatal(err)
			}
			check("running", c.ID) // A staged verdict is still running until the turn ends.
		}
		if err := s.m.pg.FinishFindingRetest(r.ID, terminal, ""); err != nil {
			t.Fatal(err)
		}
		check("", 0)
	}
}

func TestRetestHTTPThroughConversationAndTools(t *testing.T) {
	s, fid := newRetestServer(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	setRetestProvider(s, retestProvider{complete: func(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return llm.Message{}, "", llm.Usage{}, ctx.Err()
			}
		}
		name, input := "get_finding_retest_context", `{}`
		if n == 2 {
			serialized, _ := json.Marshal(req.Messages)
			if !bytes.Contains(serialized, []byte("original proof")) {
				t.Error("agent did not receive source evidence")
			}
			name, input = "record_finding_retest_result", `{"verdict":"inconclusive","summary":"缺少测试登录态","evidence":"已检查原证据；当前缺少有效登录态，无法确认修复状态。"}`
		}
		if n > 2 {
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("复测结论已保存")}}, "end_turn", llm.Usage{}, nil
		}
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: strconv.Itoa(int(n)), Name: name, Input: json.RawMessage(input)}}}, "tool_use", llm.Usage{}, nil
	}})
	w := retestRequest(s.startFindingRetest, "POST", fid, `{"notes":"仅验证原接口"}`)
	if w.Code != 202 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("provider not called")
	}
	dup := retestRequest(s.startFindingRetest, "POST", fid, `{}`)
	if dup.Code != 200 || !strings.Contains(dup.Body.String(), `"created":false`) {
		t.Fatalf("duplicate %d %s", dup.Code, dup.Body)
	}
	close(release)
	waitRetestIdle(t, s)
	rows, err := s.m.pg.ListFindingRetests(fid)
	if err != nil || len(rows) != 1 || rows[0].Status != "completed" || rows[0].Verdict != "inconclusive" {
		t.Fatalf("history=%+v err=%v", rows, err)
	}
	if calls.Load() != 3 {
		t.Fatal("unexpected LLM calls", calls.Load())
	}
	f, _ := s.m.pg.GetFinding(fid)
	if f.Status != db.FindingPending || f.Evidence != "original proof" {
		t.Fatal("source modified")
	}
	listing := retestRequest(s.listFindingRetests, "GET", fid, "")
	if listing.Code != 200 || strings.Contains(listing.Body.String(), `"snapshot"`) {
		t.Fatalf("history %d %s", listing.Code, listing.Body)
	}
	sealedCtx := intercept.WithConvID(t.Context(), *rows[0].ConversationID)
	sealedCtx = agent.WithRunInfo(sealedCtx, agent.RunInfo{SessionID: s.convBusyKey(*rows[0].ConversationID)})
	res, err := s.findingRetestTools()[1].Call(sealedCtx, json.RawMessage(`{"verdict":"fixed","summary":"bad overwrite","evidence":"bad"}`), nil)
	if err != nil || !res.IsError {
		t.Fatal("sealed result accepted", res, err)
	}
}

func TestRetestStopsFailuresAndNoVerdict(t *testing.T) {
	for _, mode := range []string{"stop", "failure", "no_verdict"} {
		t.Run(mode, func(t *testing.T) {
			s, fid := newRetestServer(t)
			setRetestProvider(s, retestProvider{complete: func(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
				if mode == "stop" {
					<-ctx.Done()
					return llm.Message{}, "", llm.Usage{}, ctx.Err()
				}
				if mode == "failure" {
					return llm.Message{}, "", llm.Usage{}, errors.New("test model failed")
				}
				return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("未保存结论")}}, "end_turn", llm.Usage{}, nil
			}})
			w := retestRequest(s.startFindingRetest, "POST", fid, `{}`)
			if w.Code != 202 {
				t.Fatalf("create %d %s", w.Code, w.Body)
			}
			if mode == "stop" {
				var body struct {
					Retest db.FindingRetest `json:"retest"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &body)
				stop := retestRequest(s.pgStopConversation, "POST", *body.Retest.ConversationID, `{}`)
				if stop.Code != 200 || !strings.Contains(stop.Body.String(), "stopping") {
					t.Fatalf("immediate stop: %d %s", stop.Code, stop.Body)
				}
			}
			waitRetestIdle(t, s)
			rows, _ := s.m.pg.ListFindingRetests(fid)
			want := "failed"
			if mode == "stop" {
				want = "stopped"
			}
			if len(rows) != 1 || rows[0].Status != want || rows[0].Error == "" {
				t.Fatalf("expected %s: %+v", want, rows)
			}
		})
	}
}

func TestRetestFixedUpdatesFindingThroughConversation(t *testing.T) {
	s, fid := newRetestServer(t)
	var calls atomic.Int32
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		if calls.Add(1) == 1 {
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "fixed-result", Name: "record_finding_retest_result", Input: json.RawMessage(`{"verdict":"fixed","summary":"修复生效","evidence":"原触发条件失效，正常对照仍可用。"}`)}}}, "tool_use", llm.Usage{}, nil
		}
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("结论已保存")}}, "end_turn", llm.Usage{}, nil
	}})
	w := retestRequest(s.startFindingRetest, "POST", fid, `{}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	waitRetestIdle(t, s)
	f, err := s.m.pg.GetFinding(fid)
	if err != nil || f.Status != db.FindingFixed || f.Evidence != "original proof" {
		t.Fatalf("fixed finding=%+v err=%v", f, err)
	}
	// The new manual status is also accepted by the existing update API.
	w = retestRequest(s.patchFinding, "PATCH", fid, `{"status":"fixed"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"fixed"`) {
		t.Fatalf("manual fixed: %d %s", w.Code, w.Body)
	}
}

func TestRetestValidationSeedingAndScope(t *testing.T) {
	s, fid := newRetestServer(t)
	for _, tc := range []struct {
		id   int64
		body string
		code int
	}{{0, `{}`, 400}, {fid, `{`, 400}, {fid, `{"notes":"` + strings.Repeat("文", 4001) + `"}`, 400}, {999999999, `{}`, 404}, {fid, `{}`, 503}} {
		w := retestRequest(s.startFindingRetest, "POST", tc.id, tc.body)
		if w.Code != tc.code {
			t.Fatalf("code=%d want=%d %s", w.Code, tc.code, w.Body)
		}
	}
	rows, _ := s.m.pg.ListFindingRetests(fid)
	if len(rows) != 0 {
		t.Fatal("invalid request created state")
	}
	for _, tool := range s.findingRetestTools() {
		res, err := tool.Call(t.Context(), json.RawMessage(`{"verdict":"fixed","summary":"x","evidence":"y"}`), nil)
		if err != nil || !res.IsError {
			t.Fatal("unassociated conversation accepted", tool.Name(), res, err)
		}
	}
	a, _ := s.m.pg.GetAgentByKey(db.FindingRetestAgentKey)
	if a == nil || a.Builtin {
		t.Fatal("missing editable retester")
	}
	var triggers int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM agent_triggers WHERE agent_key=$1`, db.FindingRetestAgentKey).Scan(&triggers); err != nil || triggers != 0 {
		t.Fatal("unexpected automatic trigger", triggers, err)
	}
	if _, err := s.m.pg.SavePrompt(a.ID, "customized retest prompt", "test", "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.seedFindingRetester(); err != nil {
		t.Fatal(err)
	}
	var prompt string
	if err := s.m.pg.QueryRow(`SELECT p.template_text FROM agent_prompts p JOIN agents a ON a.current_prompt_id=p.id WHERE a.key=$1`, a.Key).Scan(&prompt); err != nil || prompt != "customized retest prompt" {
		t.Fatal("seed overwrote prompt", prompt, err)
	}
	if _, err := s.m.pg.SavePrompt(a.ID, agent.RetesterDefaultPrompt, "restore", "test"); err != nil {
		t.Fatal(err)
	}
}

// startRunningRetest creates a running retest conversation for one focused check.
func startRunningRetest(t *testing.T, s *Server, fid int64, participants []string) (*db.FindingRetest, int64) {
	t.Helper()
	r, c, _, err := s.m.pg.CreateFindingRetestWithParticipants(t.Context(), fid, "", participants)
	if err != nil {
		t.Fatal(err)
	}
	started, err := s.m.pg.StartFindingRetest(t.Context(), r.ID)
	if err != nil || !started {
		t.Fatalf("start retest: started=%v err=%v", started, err)
	}
	t.Cleanup(func() { _ = s.m.pg.FinishFindingRetest(r.ID, "failed", "test cleanup") })
	return r, c.ID
}

func retestVerdict(t *testing.T, s *Server, convID int64) string {
	t.Helper()
	r, err := s.m.pg.FindingRetestForConversation(t.Context(), convID)
	if err != nil || r == nil {
		t.Fatalf("retest for conversation %d: %+v err=%v", convID, r, err)
	}
	return r.Verdict
}

// The verdict is authorised by the runtime session identity, never by the
// conversation id alone: an auxiliary participant or the retester's own
// pre-adjudication pass cannot save it.
func TestRetestResultRequiresRetesterRuntimeIdentity(t *testing.T) {
	s, fid := newRetestServer(t)
	const input = `{"verdict":"fixed","summary":"saved","evidence":"verified"}`
	legacy := func(id int64) string { return "conv-" + strconv.FormatInt(id, 10) }
	for _, tc := range []struct {
		name         string
		participants []string
		session      func(int64) string
		wantSaved    bool
	}{
		{"single retester legacy session", nil, legacy, true},
		{"auxiliary participant session", nil, func(id int64) string { return fmt.Sprintf("conv-%d-p-analyst", id) }, false},
		{"retester participant before adjudication", nil, func(id int64) string { return fmt.Sprintf("conv-%d-p-retester", id) }, false},
		{"joint conversation legacy session", []string{db.FindingRetestAgentKey, "analyst"}, legacy, false},
		{"session belongs to another conversation", nil, func(id int64) string { return "conv-" + strconv.FormatInt(id+1, 10) }, false},
		{"malformed participant suffix", nil, func(id int64) string { return fmt.Sprintf("conv-%d-p-", id) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, convID := startRunningRetest(t, s, fid, tc.participants)
			ctx := intercept.WithConvID(t.Context(), convID)
			ctx = agent.WithRunInfo(ctx, agent.RunInfo{SessionID: tc.session(convID)})
			res, err := s.findingRetestTools()[1].Call(ctx, json.RawMessage(input), nil)
			if err != nil {
				t.Fatal(err)
			}
			got := retestVerdict(t, s, convID)
			if tc.wantSaved {
				if res.IsError || got != "fixed" {
					t.Fatalf("saved=%v verdict=%q result=%s", !res.IsError, got, res.Flatten())
				}
				return
			}
			if !res.IsError || got != "" {
				t.Fatalf("unexpected verdict %q from %s: %s", got, tc.session(convID), res.Flatten())
			}
		})
	}
}

// A joint retest must not let an auxiliary participant's early verdict win: the
// retester's adjudication is the only write that survives.
func TestJointRetestAuxiliaryVerdictCannotPreemptAdjudication(t *testing.T) {
	s, fid := newRetestServer(t)
	mustTestAgent(t, s, "analyst", "Evidence Analyst")
	var analystWrites, adjudicationWrites int
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		if call.phase == "evidence" && call.key == "analyst" && analystWrites == 0 {
			analystWrites++
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{
				Type: llm.BlockToolUse, ID: "aux-verdict", Name: "record_finding_retest_result",
				Input: json.RawMessage(`{"verdict":"fixed","summary":"auxiliary fixed","evidence":"auxiliary evidence"}`),
			}}}, "tool_use", llm.Usage{}, nil
		}
		if call.phase == "adjudication" && call.key == db.FindingRetestAgentKey && adjudicationWrites == 0 {
			adjudicationWrites++
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{
				Type: llm.BlockToolUse, ID: "joint-verdict", Name: "record_finding_retest_result",
				Input: json.RawMessage(`{"verdict":"reproduced","summary":"still exploitable","evidence":"replayed the original trigger"}`),
			}}}, "tool_use", llm.Usage{}, nil
		}
		return textReply("EVIDENCE-FROM-" + call.key + "-" + call.phase)
	}})
	w := retestRequest(s.startFindingRetest, "POST", fid, `{"participants":["analyst","retester"],"notes":"joint retest"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	waitRetestIdle(t, s)
	rows, err := s.m.pg.ListFindingRetests(fid)
	if err != nil || len(rows) != 1 {
		t.Fatalf("history=%+v err=%v", rows, err)
	}
	if rows[0].Status != "completed" || rows[0].Verdict != "reproduced" {
		t.Fatalf("auxiliary verdict won: %+v", rows[0])
	}
	items, _, err := s.m.pg.ConvActivityList(*rows[0].ConversationID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	blocked := false
	for _, a := range items {
		if a.Tool == "record_finding_retest_result" && a.IsError && strings.Contains(a.Summary, "adjudication") {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("auxiliary verdict was not rejected in the transcript: %+v", items)
	}
}

// The retester's adjudication phase is marked on the run context; it is the only
// joint phase allowed to save, and only for the retester identity.
func TestRetestResultAllowsOnlyRetesterAdjudication(t *testing.T) {
	s, fid := newRetestServer(t)
	const input = `{"verdict":"reproduced","summary":"adjudicated","evidence":"joint evidence"}`
	legacy := func(id int64) string { return "conv-" + strconv.FormatInt(id, 10) }
	for _, tc := range []struct {
		name         string
		participants []string
		session      func(int64) string
		agentKey     string
		wantSaved    bool
	}{
		{"retester participant adjudication", []string{db.FindingRetestAgentKey, "analyst"}, func(id int64) string { return fmt.Sprintf("conv-%d-p-retester", id) }, db.FindingRetestAgentKey, true},
		{"primary legacy adjudication", []string{db.FindingRetestAgentKey, "analyst"}, legacy, db.FindingRetestAgentKey, true},
		{"auxiliary participant with phase marker", nil, func(id int64) string { return fmt.Sprintf("conv-%d-p-analyst", id) }, "analyst", false},
		{"non-retester phase marker", nil, legacy, "analyst", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, convID := startRunningRetest(t, s, fid, tc.participants)
			ctx := intercept.WithConvID(t.Context(), convID)
			ctx = agent.WithRunInfo(ctx, agent.RunInfo{SessionID: tc.session(convID)})
			ctx = withRetestAdjudication(ctx, convID, tc.agentKey)
			res, err := s.findingRetestTools()[1].Call(ctx, json.RawMessage(input), nil)
			if err != nil {
				t.Fatal(err)
			}
			got := retestVerdict(t, s, convID)
			if tc.wantSaved != (!res.IsError) {
				t.Fatalf("saved=%v verdict=%q result=%s", !res.IsError, got, res.Flatten())
			}
			if tc.wantSaved && got != "reproduced" {
				t.Fatalf("verdict=%q want reproduced", got)
			}
			if !tc.wantSaved && got != "" {
				t.Fatalf("rejected adjudication still wrote verdict %q", got)
			}
		})
	}
}

// validateRetestExecution is the one admission used by manual and queued starts:
// agent/tool admission is 409, unavailable LLM or shutdown is 503.
func TestValidateRetestExecutionStatuses(t *testing.T) {
	s, fid := newRetestServer(t)
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return textReply("ok")
	}})
	if code, err := s.validateRetestExecution(locale.En); err != nil || code != 0 {
		t.Fatalf("healthy admission = (%d, %v), want success", code, err)
	}

	restoreAgent := func() {
		_, _ = s.m.pg.Exec(`UPDATE agents SET enabled=true WHERE key=$1`, db.FindingRetestAgentKey)
	}
	if _, err := s.m.pg.Exec(`UPDATE agents SET enabled=false WHERE key=$1`, db.FindingRetestAgentKey); err != nil {
		t.Fatal(err)
	}
	defer restoreAgent()
	if code, err := s.validateRetestExecution(locale.En); err == nil || code != http.StatusConflict {
		t.Fatalf("disabled retester admission = (%d, %v), want 409", code, err)
	}
	w := retestRequest(s.startFindingRetest, "POST", fid, `{}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("manual start skipped shared admission: %d %s", w.Code, w.Body)
	}
	if rows, _ := s.m.pg.ListFindingRetests(fid); len(rows) != 0 {
		t.Fatalf("rejected manual start created a retest: %+v", rows)
	}
	restoreAgent()

	if _, err := s.m.pg.Exec(`UPDATE tools SET agents='[]'::jsonb WHERE key='record_finding_retest_result'`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = s.m.pg.AddAgentToToolBinding(db.FindingRetestAgentKey, []string{"record_finding_retest_result"})
	}()
	if code, err := s.validateRetestExecution(locale.En); err == nil || code != http.StatusConflict {
		t.Fatalf("unbound retest tool admission = (%d, %v), want 409", code, err)
	}
	if err := s.m.pg.AddAgentToToolBinding(db.FindingRetestAgentKey, []string{"record_finding_retest_result"}); err != nil {
		t.Fatal(err)
	}

	s.chatAgent = nil
	if code, err := s.validateRetestExecution(locale.En); err == nil || code != http.StatusServiceUnavailable {
		t.Fatalf("missing LLM admission = (%d, %v), want 503", code, err)
	}
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return textReply("ok")
	}})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.ctx = ctx
	if code, err := s.validateRetestExecution(locale.En); err == nil || code != http.StatusServiceUnavailable {
		t.Fatalf("stopping-service admission = (%d, %v), want 503", code, err)
	}
}
