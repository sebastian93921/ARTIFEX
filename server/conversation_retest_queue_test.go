package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/intercept"
	"github.com/sebastianmkk/artifex/locale"
)

// queueProvider drives child retest turns deterministically: the first model
// call per finding announces itself, optionally waits on a gate, then records a
// verdict; the second call ends the turn.
type queueProvider struct {
	mu      sync.Mutex
	calls   map[int64]int
	started map[int64]chan struct{}
	gates   map[int64]chan struct{}
	fail    map[int64]bool
	verdict map[int64]string
}

func newQueueProvider() *queueProvider {
	return &queueProvider{calls: map[int64]int{}, started: map[int64]chan struct{}{}, gates: map[int64]chan struct{}{}, fail: map[int64]bool{}, verdict: map[int64]string{}}
}

func (p *queueProvider) markStarted(id int64) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started[id] == nil {
		p.started[id] = make(chan struct{}, 4)
	}
	return p.started[id]
}

func (p *queueProvider) waitStarted(t *testing.T, id int64) {
	t.Helper()
	select {
	case <-p.markStarted(id):
	case <-time.After(10 * time.Second):
		t.Fatalf("finding %d never started", id)
	}
}

var queuedRetestPrompt = regexp.MustCompile(`Please retest finding #(\d+)`)

func queuedFindingID(msgs []llm.Message) int64 {
	for _, m := range msgs {
		if match := queuedRetestPrompt.FindStringSubmatch(m.Text()); len(match) == 2 {
			id, _ := strconv.ParseInt(match[1], 10, 64)
			return id
		}
	}
	return 0
}

// turnStart reports whether the model call opens a turn (the last message is not
// a tool result), so a re-queued finding behaves like a fresh retest.
func turnStart(msgs []llm.Message) bool {
	if len(msgs) == 0 {
		return true
	}
	for _, block := range msgs[len(msgs)-1].Content {
		if block.Type == llm.BlockToolResult {
			return false
		}
	}
	return true
}

func (p *queueProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	id := queuedFindingID(req.Messages)
	if id == 0 {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("no finding prompt")}}, "end_turn", llm.Usage{}, nil
	}
	p.mu.Lock()
	p.calls[id]++
	if p.started[id] == nil {
		p.started[id] = make(chan struct{}, 4)
	}
	started := p.started[id]
	gate := p.gates[id]
	fail := p.fail[id]
	verdict := p.verdict[id]
	p.mu.Unlock()
	if !turnStart(req.Messages) {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("retest finished")}}, "end_turn", llm.Usage{}, nil
	}
	select {
	case started <- struct{}{}:
	default:
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return llm.Message{}, "", llm.Usage{}, ctx.Err()
		}
	}
	if fail {
		return llm.Message{}, "", llm.Usage{}, errors.New("test model failed")
	}
	if verdict == "" {
		verdict = "reproduced"
	}
	input, _ := json.Marshal(map[string]string{
		"verdict":  verdict,
		"summary":  fmt.Sprintf("finding %d retest summary", id),
		"evidence": fmt.Sprintf("evidence captured while retesting finding %d", id),
	})
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{
		Type: llm.BlockToolUse, ID: fmt.Sprintf("retest-%d", id), Name: "record_finding_retest_result", Input: input,
	}}}, "tool_use", llm.Usage{}, nil
}

func (p *queueProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("test expects non-streaming"))
	}
}

type retestQueueFixture struct {
	s      *Server
	parent int64
}

func newRetestQueueServer(t *testing.T) *retestQueueFixture {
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
	parent, err := pg.CreateConversation("auto", "queue parent", nil)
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
		waitRetestQueueIdle(t, s)
		agent.ToolAugment, agent.ToolResolve, agent.PromptOverride = oldAugment, oldResolve, oldPrompt
		_, _ = pg.Exec(`DELETE FROM conversations WHERE id=$1`, parent.ID)
		_, _ = pg.Exec(`DELETE FROM findings WHERE worker='retest-queue-test'`)
		pg.Close()
	})
	return &retestQueueFixture{s: s, parent: parent.ID}
}

func (f *retestQueueFixture) addFindings(t *testing.T, n int) []int64 {
	t.Helper()
	ids := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		id, err := f.s.m.pg.AddFinding(0, 0, "queue-test", fmt.Sprintf("queued finding %d", i+1), "high", "summary", "original proof", "retest-queue-test", nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func (f *retestQueueFixture) useProvider(p *queueProvider) {
	f.s.chatAgent = agent.NewChatAgent(p, "test", f.s.m.dir, nil, 10000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })
}

func (f *retestQueueFixture) queue(t *testing.T, ids ...int64) string {
	t.Helper()
	input, _ := json.Marshal(map[string]any{"finding_ids": ids})
	res, err := f.s.findingRetestQueueTools()[0].Call(intercept.WithConvID(t.Context(), f.parent), input, nil)
	if err != nil {
		t.Fatalf("queue tool: %v", err)
	}
	return res.Flatten()
}

func (f *retestQueueFixture) collect(t *testing.T, waitSeconds int) map[string]any {
	t.Helper()
	res, err := f.s.findingRetestQueueTools()[1].Call(intercept.WithConvID(t.Context(), f.parent), json.RawMessage(fmt.Sprintf(`{"wait_seconds":%d}`, waitSeconds)), nil)
	if err != nil || res.IsError {
		t.Fatalf("collect tool: %v %s", err, res.Flatten())
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *retestQueueFixture) items(t *testing.T) []*db.ConversationRetest {
	t.Helper()
	items, err := f.s.m.pg.ListConversationRetests(context.Background(), f.parent)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func waitRetestQueueIdle(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		s.retestQueueMu.Lock()
		pumps := len(s.retestQueuePumps)
		s.retestQueueMu.Unlock()
		s.chatMu.Lock()
		busy := len(s.chatBusy)
		s.chatMu.Unlock()
		if pumps == 0 && busy == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("retest queue did not become idle")
}

func describeItems(items []*db.ConversationRetest) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		parts = append(parts, fmt.Sprintf("#%d finding=%d status=%s verdict=%q error=%q conversation=%v", item.ID, item.FindingID, item.Status, item.Verdict, item.Error, item.ConversationID))
	}
	return strings.Join(parts, " | ")
}

func statuses(items []*db.ConversationRetest) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.Status)
	}
	return out
}

func TestQueuedRetestsRunSequentiallyAndLinkChildren(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 3)
	p := newQueueProvider()
	for _, id := range ids {
		p.gates[id] = make(chan struct{})
	}
	f.useProvider(p)
	f.queue(t, ids...)

	for i, id := range ids {
		p.waitStarted(t, id)
		items := f.items(t)
		if len(items) != len(ids) {
			t.Fatalf("queue items=%d", len(items))
		}
		for j, item := range items {
			want := "pending"
			if j < i {
				want = "completed"
			} else if j == i {
				want = "running"
			}
			if item.Status != want {
				t.Fatalf("finding %d position %d: status=%s want=%s (all=%v)", id, j, item.Status, want, statuses(items))
			}
			if item.FindingID != ids[j] {
				t.Fatalf("queue order=%v want=%v", items, ids)
			}
		}
		close(p.gates[id])
	}
	waitRetestQueueIdle(t, f.s)

	items := f.items(t)
	if got := strings.Join(statuses(items), ","); got != "completed,completed,completed" {
		t.Fatalf("statuses=%s", got)
	}
	for i, item := range items {
		if item.Verdict != "reproduced" {
			t.Fatalf("item %d verdict=%q", i, item.Verdict)
		}
		if item.ConversationID == nil || item.RetestID == nil {
			t.Fatalf("item %d missing child links: %+v", i, item)
		}
		child, err := f.s.m.pg.GetConversation(*item.ConversationID)
		if err != nil || child == nil {
			t.Fatalf("child conversation %d: %v", *item.ConversationID, err)
		}
		if child.ParentConversationID == nil || *child.ParentConversationID != f.parent {
			t.Fatalf("child %d parent=%v", child.ID, child.ParentConversationID)
		}
		if child.AgentKey != db.FindingRetestAgentKey {
			t.Fatalf("child agent=%s", child.AgentKey)
		}
	}
	// The panel endpoint reports the same statuses and previews evidence.
	w := retestRequest(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", strconv.FormatInt(f.parent, 10))
		f.s.listConversationRetests(w, r)
	}, http.MethodGet, f.parent, "")
	if w.Code != http.StatusOK || strings.Count(w.Body.String(), `"status":"completed"`) != 3 {
		t.Fatalf("panel list: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"evidence_truncated":false`) {
		t.Fatalf("evidence preview missing: %s", w.Body.String())
	}
}

func TestQueuedRetestQueueBoundAndDuplicateSuppression(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 7)
	p := newQueueProvider()
	for _, id := range ids {
		p.gates[id] = make(chan struct{})
	}
	f.useProvider(p)

	// One call cannot exceed the queue bound even on an empty queue.
	out := f.queue(t, ids[:6]...)
	if !strings.Contains(out, "at most 5") {
		t.Fatalf("per-call bound not enforced: %s", out)
	}
	if got := len(f.items(t)); got != 0 {
		t.Fatalf("rejected call created rows: %d", got)
	}

	f.queue(t, ids[:5]...)
	p.waitStarted(t, ids[0])
	// A sixth pending/running retest exceeds the bound.
	out = f.queue(t, ids[5])
	if !strings.Contains(out, "queue is full") {
		t.Fatalf("bound not enforced: %s", out)
	}
	if got := len(f.items(t)); got != 5 {
		t.Fatalf("queued=%d want 5", got)
	}
	// The same finding cannot be queued twice while pending/running, and the
	// duplicate does not consume the (already full) queue.
	out = f.queue(t, ids[4])
	if !strings.Contains(out, fmt.Sprintf(`"duplicates":["%d"]`, ids[4])) {
		t.Fatalf("duplicate not reported: %s", out)
	}
	if got := len(f.items(t)); got != 5 {
		t.Fatalf("duplicate created a row: %d", got)
	}
	for _, id := range ids[:5] {
		close(p.gates[id])
	}
	waitRetestQueueIdle(t, f.s)
	// Finished items may be queued again.
	f.useProvider(newQueueProvider())
	out = f.queue(t, ids[4])
	if !strings.Contains(out, `"queued":[`) {
		t.Fatalf("re-queue after completion failed: %s", out)
	}
	waitRetestQueueIdle(t, f.s)
}

func TestQueuedRetestSkipsAlreadyActiveRetest(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	p := newQueueProvider()
	f.useProvider(p)

	// A manual retest is already active for the finding.
	manual, _, created, err := f.s.m.pg.CreateFindingRetest(t.Context(), ids[0], "manual")
	if err != nil || !created {
		t.Fatalf("manual retest: %v created=%v", err, created)
	}
	f.queue(t, ids[0])
	waitRetestQueueIdle(t, f.s)

	items := f.items(t)
	if len(items) != 1 || items[0].Status != "skipped" {
		t.Fatalf("queue: %s", describeItems(items))
	}
	if !strings.Contains(items[0].Error, "already active") {
		t.Fatalf("skip reason=%q", items[0].Error)
	}
	if items[0].RetestID == nil || *items[0].RetestID != manual.ID || items[0].ConversationID == nil || *items[0].ConversationID != *manual.ConversationID {
		t.Fatalf("skip does not link the active retest: %s", describeItems(items))
	}
	rows, err := f.s.m.pg.ListFindingRetests(ids[0])
	if err != nil || len(rows) != 1 {
		t.Fatalf("finding retests=%d err=%v", len(rows), err)
	}
}

func TestQueuedRetestFailureContinuesAndStopCancels(t *testing.T) {
	t.Run("failure", func(t *testing.T) {
		f := newRetestQueueServer(t)
		ids := f.addFindings(t, 2)
		p := newQueueProvider()
		p.fail[ids[0]] = true
		f.useProvider(p)
		f.queue(t, ids...)
		waitRetestQueueIdle(t, f.s)
		items := f.items(t)
		if got := strings.Join(statuses(items), ","); got != "failed,completed" {
			t.Fatalf("statuses=%s", got)
		}
		if !strings.Contains(items[0].Error, "test model failed") {
			t.Fatalf("failure reason=%q", items[0].Error)
		}
	})
	t.Run("stop", func(t *testing.T) {
		f := newRetestQueueServer(t)
		ids := f.addFindings(t, 3)
		p := newQueueProvider()
		p.gates[ids[0]] = make(chan struct{})
		f.useProvider(p)
		f.queue(t, ids...)
		p.waitStarted(t, ids[0])

		w := retestRequest(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("id", strconv.FormatInt(f.parent, 10))
			f.s.stopConversationRetests(w, r)
		}, http.MethodPost, f.parent, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"stopped":2`) || !strings.Contains(w.Body.String(), `"running":1`) {
			t.Fatalf("stop: %d %s", w.Code, w.Body.String())
		}
		waitRetestQueueIdle(t, f.s)
		items := f.items(t)
		if got := strings.Join(statuses(items), ","); got != "stopped,stopped,stopped" {
			t.Fatalf("statuses after stop=%s", got)
		}
		for _, id := range ids[1:] {
			select {
			case <-p.markStarted(id):
				t.Fatalf("finding %d started after the queue stopped", id)
			default:
			}
		}
		if calls := p.calls[ids[0]]; calls == 0 {
			t.Fatal("first child never ran")
		}
	})
	t.Run("parent delete", func(t *testing.T) {
		f := newRetestQueueServer(t)
		ids := f.addFindings(t, 2)
		p := newQueueProvider()
		p.gates[ids[0]] = make(chan struct{})
		f.useProvider(p)
		f.queue(t, ids...)
		p.waitStarted(t, ids[0])

		request := retestRequest(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("id", strconv.FormatInt(f.parent, 10))
			f.s.pgDeleteConversation(w, r)
		}, http.MethodDelete, f.parent, "")
		if request.Code != http.StatusOK {
			t.Fatalf("delete parent: %d %s", request.Code, request.Body.String())
		}
		waitRetestQueueIdle(t, f.s)
		if items := f.items(t); len(items) != 0 {
			t.Fatalf("queue rows survived the parent delete: %s", describeItems(items))
		}
		rows, err := f.s.m.pg.ListFindingRetests(ids[0])
		if err != nil || len(rows) != 1 || rows[0].Status != "stopped" {
			t.Fatalf("child retest after parent delete: %+v err=%v", rows, err)
		}
	})
}

func TestCollectQueuedRetestResultsEvidenceBased(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 2)
	p := newQueueProvider()
	p.verdict[ids[0]] = "fixed"
	p.verdict[ids[1]] = "inconclusive"
	f.useProvider(p)
	f.queue(t, ids...)
	out := f.collect(t, 10)
	items, _ := out["retests"].([]any)
	if len(items) != 2 || out["pending"].(float64) != 0 {
		t.Fatalf("collect=%v", out)
	}
	first, _ := items[0].(map[string]any)
	if first["verdict"] != "fixed" || !strings.Contains(first["evidence"].(string), fmt.Sprintf("finding %d", ids[0])) {
		t.Fatalf("first result=%v", first)
	}
	if _, ok := first["conversation_id"].(float64); !ok {
		t.Fatalf("child link missing: %v", first)
	}
	// Collection never changes severity. The existing retest lifecycle marks a
	// completed "fixed" verdict on the finding status; any other verdict keeps it.
	for _, id := range ids {
		finding, err := f.s.m.pg.GetFinding(id)
		if err != nil || finding == nil {
			t.Fatal(err)
		}
		if finding.Severity != "high" {
			t.Fatalf("finding %d severity changed: %s", id, finding.Severity)
		}
	}
	fixed, _ := f.s.m.pg.GetFinding(ids[0])
	if fixed.Status != db.FindingFixed {
		t.Fatalf("fixed verdict did not update the finding status: %s", fixed.Status)
	}
	inconclusive, _ := f.s.m.pg.GetFinding(ids[1])
	if inconclusive.Status != db.FindingPending {
		t.Fatalf("inconclusive verdict changed the finding status: %s", inconclusive.Status)
	}
	// No conversation context means the tool cannot resolve a queue.
	res, err := f.s.findingRetestQueueTools()[1].Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil || !res.IsError {
		t.Fatal("collect without a conversation accepted")
	}
}

func TestQueuedRetestStopBeforeChildStarts(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	p := newQueueProvider()
	f.useProvider(p)
	if _, _, _, err := f.s.m.pg.EnqueueConversationRetests(t.Context(), f.parent, ids, "", db.MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	item, err := f.s.m.pg.ClaimNextConversationRetest(t.Context(), f.parent)
	if err != nil || item == nil {
		t.Fatalf("claim: %v %v", item, err)
	}
	// The user stops the queue after the claim but before the child turn starts.
	if err := f.s.m.pg.FinishConversationRetest(item.ID, "stopped", "stopped before start"); err != nil {
		t.Fatal(err)
	}
	f.s.runQueuedRetest(context.Background(), item, locale.En)

	if len(p.calls) != 0 {
		t.Fatalf("child model ran after the stop: %v", p.calls)
	}
	items := f.items(t)
	if len(items) != 1 || items[0].Status != "stopped" {
		t.Fatalf("queue after pre-start stop: %s", describeItems(items))
	}
	rows, err := f.s.m.pg.ListFindingRetests(ids[0])
	if err != nil || len(rows) != 1 || rows[0].Status != "stopped" {
		t.Fatalf("child retest after pre-start stop: %+v err=%v", rows, err)
	}
}

func TestQueuedRetestToolsSeededForChatAgents(t *testing.T) {
	f := newRetestQueueServer(t)
	for _, key := range []string{"queue_finding_retests", "collect_finding_retest_results"} {
		var agents []byte
		if err := f.s.m.pg.QueryRow(`SELECT agents FROM tools WHERE key=$1 AND enabled`, key).Scan(&agents); err != nil {
			t.Fatalf("%s not seeded: %v", key, err)
		}
		for _, want := range []string{`"auto"`, `"pentest"`} {
			if !strings.Contains(string(agents), want) {
				t.Fatalf("%s bindings=%s missing %s", key, agents, want)
			}
		}
	}
	// Re-seeding must not duplicate or fail.
	f.s.seedFindingRetestQueueTools()
}

func TestQueuedRetestGuardrails(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	f.useProvider(newQueueProvider())

	// Unknown and malformed IDs are reported, not created.
	out := f.queue(t, ids[0], 999999999)
	if !strings.Contains(out, `"missing":["999999999"]`) {
		t.Fatalf("missing id not reported: %s", out)
	}
	waitRetestQueueIdle(t, f.s)
	input, _ := json.Marshal(map[string]any{"finding_ids": []string{"abc"}})
	res, err := f.s.findingRetestQueueTools()[0].Call(intercept.WithConvID(t.Context(), f.parent), input, nil)
	if err != nil || !res.IsError || !strings.Contains(res.Flatten(), "Invalid finding ID") {
		t.Fatalf("malformed id accepted: %v %s", err, res.Flatten())
	}
	// A child retest conversation cannot queue more retests.
	items := f.items(t)
	if len(items) != 1 || items[0].ConversationID == nil {
		t.Fatalf("queue: %s", describeItems(items))
	}
	res, _ = f.s.findingRetestQueueTools()[0].Call(intercept.WithConvID(t.Context(), *items[0].ConversationID), json.RawMessage(fmt.Sprintf(`{"finding_ids":[%d]}`, ids[0])), nil)
	if !res.IsError || !strings.Contains(res.Flatten(), "cannot queue more retests") {
		t.Fatalf("child queued retests: %s", res.Flatten())
	}
	// A retest conversation (standalone) cannot queue retests either.
	manual, _, _, err := f.s.m.pg.CreateFindingRetest(t.Context(), ids[0], "")
	if err != nil || manual.ConversationID == nil {
		t.Fatal(err)
	}
	res, _ = f.s.findingRetestQueueTools()[0].Call(intercept.WithConvID(t.Context(), *manual.ConversationID), json.RawMessage(fmt.Sprintf(`{"finding_ids":[%d]}`, ids[0])), nil)
	if !res.IsError || !strings.Contains(res.Flatten(), "cannot queue more retests") {
		t.Fatalf("retest conversation queued retests: %s", res.Flatten())
	}
}
