package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/jackc/pgx/v5/stdlib"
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
	if err != nil || len(rows) != 0 {
		t.Fatalf("stop before creation still created a child retest: %+v err=%v", rows, err)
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

// retestQueueCountingDriver counts the pump's claim/pending queries and can fail
// the post-commit enqueue readback once, like a transient DB hiccup.
type retestQueueCountingDriver struct {
	base           driver.Driver
	claims         atomic.Int64
	pending        atomic.Int64
	finishes       atomic.Int64
	links          atomic.Int64
	failClaims     atomic.Int64
	failPending    atomic.Int64
	failFinishes   atomic.Int64
	failLinks      atomic.Int64
	failReadback   atomic.Bool
	pendingEnter   chan struct{}
	pendingRelease chan struct{}
}

func (d *retestQueueCountingDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &retestQueueCountingConn{Conn: conn, driver: d}, nil
}

type retestQueueCountingConn struct {
	driver.Conn
	driver *retestQueueCountingDriver
}

func (c *retestQueueCountingConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &retestQueueCountingStmt{Stmt: stmt, query: query, driver: c.driver}, nil
}

func (c *retestQueueCountingConn) CheckNamedValue(value *driver.NamedValue) error {
	if checker, ok := c.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(value)
	}
	return driver.ErrSkip
}

type retestQueueCountingStmt struct {
	driver.Stmt
	query  string
	driver *retestQueueCountingDriver
}

func (s *retestQueueCountingStmt) count() {
	if strings.Contains(s.query, "WITH next AS (") {
		s.driver.claims.Add(1)
	}
	if strings.Contains(s.query, "SELECT EXISTS(SELECT 1 FROM conversation_retest_queue") {
		s.driver.pending.Add(1)
	}
}

func (s *retestQueueCountingStmt) claimFailure() error {
	if !strings.Contains(s.query, "WITH next AS (") {
		return nil
	}
	for {
		n := s.driver.failClaims.Load()
		if n <= 0 {
			return nil
		}
		if s.driver.failClaims.CompareAndSwap(n, n-1) {
			return errors.New("injected claim failure")
		}
	}
}

func (s *retestQueueCountingStmt) readbackFailure() error {
	if strings.Contains(s.query, "WHERE q.id = ANY($1::bigint[])") && s.driver.failReadback.Swap(false) {
		return errors.New("injected post-commit readback failure")
	}
	return nil
}

// pendingFailure injects a failed PendingConversationRetest read. The optional
// enter/release channels let a test hold the pump inside that read so work can
// be queued while the readback is in doubt.
func (s *retestQueueCountingStmt) pendingFailure() error {
	if !strings.Contains(s.query, "FROM conversation_retest_queue WHERE parent_conversation_id=$1 AND status='pending'") {
		return nil
	}
	for {
		n := s.driver.failPending.Load()
		if n <= 0 {
			return nil
		}
		if s.driver.failPending.CompareAndSwap(n, n-1) {
			if s.driver.pendingEnter != nil {
				s.driver.pendingEnter <- struct{}{}
			}
			if s.driver.pendingRelease != nil {
				<-s.driver.pendingRelease
			}
			return errors.New("injected pending readback failure")
		}
	}
}

// linkFailure injects a failed LinkConversationRetest write and counts every
// such write so the retry can be asserted.
func (s *retestQueueCountingStmt) linkFailure() error {
	if !strings.Contains(s.query, "SET retest_id=$2, conversation_id=$3") {
		return nil
	}
	s.driver.links.Add(1)
	for {
		n := s.driver.failLinks.Load()
		if n <= 0 {
			return nil
		}
		if s.driver.failLinks.CompareAndSwap(n, n-1) {
			return errors.New("injected link failure")
		}
	}
}

// finishFailure injects a failed terminal FinishConversationRetest write and
// counts every such write so a retry can be asserted.
func (s *retestQueueCountingStmt) finishFailure() error {
	if !strings.Contains(s.query, "SET status=$2, error=$3, finished_at=now()") {
		return nil
	}
	s.driver.finishes.Add(1)
	for {
		n := s.driver.failFinishes.Load()
		if n <= 0 {
			return nil
		}
		if s.driver.failFinishes.CompareAndSwap(n, n-1) {
			return errors.New("injected finish failure")
		}
	}
}

func (s *retestQueueCountingStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.count()
	if err := s.claimFailure(); err != nil {
		return nil, err
	}
	if err := s.pendingFailure(); err != nil {
		return nil, err
	}
	if err := s.readbackFailure(); err != nil {
		return nil, err
	}
	return s.Stmt.Query(args)
}

func (s *retestQueueCountingStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.count()
	if err := s.linkFailure(); err != nil {
		return nil, err
	}
	if err := s.finishFailure(); err != nil {
		return nil, err
	}
	return s.Stmt.Exec(args)
}

func (s *retestQueueCountingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.count()
	if err := s.claimFailure(); err != nil {
		return nil, err
	}
	if err := s.pendingFailure(); err != nil {
		return nil, err
	}
	if err := s.readbackFailure(); err != nil {
		return nil, err
	}
	if stmt, ok := s.Stmt.(driver.StmtQueryContext); ok {
		return stmt.QueryContext(ctx, args)
	}
	values := make([]driver.Value, len(args))
	for i, arg := range args {
		values[i] = arg.Value
	}
	return s.Stmt.Query(values)
}

func (s *retestQueueCountingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.count()
	if err := s.linkFailure(); err != nil {
		return nil, err
	}
	if err := s.finishFailure(); err != nil {
		return nil, err
	}
	if stmt, ok := s.Stmt.(driver.StmtExecContext); ok {
		return stmt.ExecContext(ctx, args)
	}
	values := make([]driver.Value, len(args))
	for i, arg := range args {
		values[i] = arg.Value
	}
	return s.Stmt.Exec(values)
}

var retestQueueCountingSeq atomic.Int64

func openCountingQueueDB(t *testing.T, counter *retestQueueCountingDriver) *db.DB {
	t.Helper()
	name := fmt.Sprintf("retest_queue_count_%d", retestQueueCountingSeq.Add(1))
	sql.Register(name, counter)
	conn, err := sql.Open(name, os.Getenv("ARTIFEX_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &db.DB{DB: conn}
}

// panicQueueProvider panics on the first model call for one finding, then lets
// the base provider serve the rest of the queue.
type panicQueueProvider struct {
	*queueProvider
	panicFinding int64
}

func (p *panicQueueProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	if queuedFindingID(req.Messages) == p.panicFinding && turnStart(req.Messages) {
		panic("queued retest provider panic")
	}
	return p.queueProvider.Complete(ctx, req)
}

// TestQueuedRetestAdmissionFailsBeforeChildCreation pins H3: a disabled retester,
// disabled or unbound lifecycle tool, or missing LLM must seal the queue item
// failed without creating a child retest or calling a model.
func TestQueuedRetestAdmissionFailsBeforeChildCreation(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, f *retestQueueFixture)
	}{
		{"disabled retester", func(t *testing.T, f *retestQueueFixture) {
			if _, err := f.s.m.pg.Exec(`UPDATE agents SET enabled=false WHERE key=$1`, db.FindingRetestAgentKey); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = f.s.m.pg.Exec(`UPDATE agents SET enabled=true WHERE key=$1`, db.FindingRetestAgentKey)
			})
		}},
		{"disabled lifecycle tool", func(t *testing.T, f *retestQueueFixture) {
			if _, err := f.s.m.pg.Exec(`UPDATE tools SET enabled=false WHERE key='get_finding_retest_context'`); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = f.s.m.pg.Exec(`UPDATE tools SET enabled=true WHERE key='get_finding_retest_context'`)
			})
		}},
		{"unbound lifecycle tool", func(t *testing.T, f *retestQueueFixture) {
			if err := f.s.m.pg.RemoveAgentFromTool(db.FindingRetestAgentKey, "record_finding_retest_result"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = f.s.m.pg.AddAgentToToolBinding(db.FindingRetestAgentKey, []string{"record_finding_retest_result"})
			})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRetestQueueServer(t)
			ids := f.addFindings(t, 1)
			p := newQueueProvider()
			f.useProvider(p)
			tc.prepare(t, f)
			f.queue(t, ids[0])
			waitRetestQueueIdle(t, f.s)

			items := f.items(t)
			if len(items) != 1 || items[0].Status != "failed" {
				t.Fatalf("queue admission: %s", describeItems(items))
			}
			if items[0].Error == "" {
				t.Fatalf("queue admission failed without a reason: %s", describeItems(items))
			}
			if items[0].ConversationID != nil || items[0].RetestID != nil {
				t.Fatalf("queue admission created a child: %s", describeItems(items))
			}
			rows, err := f.s.m.pg.ListFindingRetests(ids[0])
			if err != nil || len(rows) != 0 {
				t.Fatalf("queue admission created a retest row: %+v err=%v", rows, err)
			}
			if calls := p.calls[ids[0]]; calls != 0 {
				t.Fatalf("queue admission ran %d model calls", calls)
			}
		})
	}
	t.Run("missing llm", func(t *testing.T) {
		f := newRetestQueueServer(t)
		ids := f.addFindings(t, 1)
		p := newQueueProvider()
		f.s.chatAgent = nil
		f.queue(t, ids[0])
		waitRetestQueueIdle(t, f.s)
		items := f.items(t)
		if len(items) != 1 || items[0].Status != "failed" || items[0].ConversationID != nil {
			t.Fatalf("missing LLM queue=%s", describeItems(items))
		}
		if calls := p.calls[ids[0]]; calls != 0 {
			t.Fatalf("missing LLM ran %d model calls", calls)
		}
	})
}

// TestQueuedRetestAdmissionRefusesStoppingServer pins the stopping-service leg
// of H3: no child, no model call, sealed failed.
func TestQueuedRetestAdmissionRefusesStoppingServer(t *testing.T) {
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
	stopping, cancel := context.WithCancel(context.Background())
	cancel()
	f.s.ctx = stopping

	f.s.runQueuedRetest(context.Background(), item, locale.En)
	if calls := p.calls[ids[0]]; calls != 0 {
		t.Fatalf("stopping server ran %d model calls", calls)
	}
	items := f.items(t)
	if len(items) != 1 || items[0].Status != "failed" || items[0].ConversationID != nil {
		t.Fatalf("stopping server queue=%s", describeItems(items))
	}
	rows, err := f.s.m.pg.ListFindingRetests(ids[0])
	if err != nil || len(rows) != 0 {
		t.Fatalf("stopping server created retest rows: %+v err=%v", rows, err)
	}
}

// TestQueuedRetestStopAfterClaimCreatesNothing pins the claim→create gap of H4:
// the real stop endpoint must seal the claimed-but-unlinked row and report it,
// and the runner must not create or start a child afterwards.
func TestQueuedRetestStopAfterClaimCreatesNothing(t *testing.T) {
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
	w := retestRequest(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", strconv.FormatInt(f.parent, 10))
		f.s.stopConversationRetests(w, r)
	}, http.MethodPost, f.parent, "")
	if w.Code != http.StatusOK {
		t.Fatalf("stop: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"stopped":0`) || !strings.Contains(w.Body.String(), `"running":1`) {
		t.Fatalf("stop before child creation reported %s; want the claimed row counted", w.Body.String())
	}
	f.s.runQueuedRetest(context.Background(), item, locale.En)

	if calls := p.calls[ids[0]]; calls != 0 {
		t.Fatalf("child model ran %d times after the queue stop", calls)
	}
	items := f.items(t)
	if len(items) != 1 || items[0].Status != "stopped" || items[0].ConversationID != nil {
		t.Fatalf("queue after pre-create stop: %s", describeItems(items))
	}
	if items[0].Error != "Queue stopped by the user" {
		t.Fatalf("stop reason overwritten: %q", items[0].Error)
	}
	rows, err := f.s.m.pg.ListFindingRetests(ids[0])
	if err != nil || len(rows) != 0 {
		t.Fatalf("child retest created after stop: %+v err=%v", rows, err)
	}
}

// TestQueuedRetestStopSealsRunningChild pins the running leg of H4 on the local
// process: the queue row stays stopped and a late child finish cannot rewrite it.
func TestQueuedRetestStopSealsRunningChild(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 2)
	p := newQueueProvider()
	p.gates[ids[0]] = make(chan struct{})
	p.verdict[ids[0]] = "fixed"
	f.useProvider(p)
	f.queue(t, ids...)
	p.waitStarted(t, ids[0])

	w := retestRequest(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", strconv.FormatInt(f.parent, 10))
		f.s.stopConversationRetests(w, r)
	}, http.MethodPost, f.parent, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"stopped":1`) || !strings.Contains(w.Body.String(), `"running":1`) {
		t.Fatalf("stop running queue: %d %s", w.Code, w.Body.String())
	}
	// Let the blocked child finish after the stop; its completion must not
	// resurrect the queue row or the linked retest.
	close(p.gates[ids[0]])
	waitRetestQueueIdle(t, f.s)
	items := f.items(t)
	if got := strings.Join(statuses(items), ","); got != "stopped,stopped" {
		t.Fatalf("statuses after stop=%s", got)
	}
	rows, err := f.s.m.pg.ListFindingRetests(ids[0])
	if err != nil || len(rows) != 1 || rows[0].Status != "stopped" {
		t.Fatalf("linked retest after stop: %+v err=%v", rows, err)
	}
	for _, item := range items {
		if item.Status != "stopped" || !strings.Contains(item.Error, "Queue stopped by the user") {
			t.Fatalf("queue stop reason lost: %s", describeItems(items))
		}
	}
}

// TestQueuedRetestAdmissionFailureDoesNotRun pins the shared-admission leg:
// when cleanup holds the fresh child conversation, the item seals failed and no
// model call happens.
func TestQueuedRetestAdmissionFailureDoesNotRun(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	p := newQueueProvider()
	f.useProvider(p)
	old := admitQueuedRetestRun
	admitQueuedRetestRun = func(*Server, string) bool { return false }
	t.Cleanup(func() { admitQueuedRetestRun = old })

	f.queue(t, ids[0])
	waitRetestQueueIdle(t, f.s)
	items := f.items(t)
	if len(items) != 1 || items[0].Status != "failed" {
		t.Fatalf("admission failure queue=%s", describeItems(items))
	}
	if !strings.Contains(items[0].Error, "busy or being cleaned") {
		t.Fatalf("admission failure reason=%q", items[0].Error)
	}
	rows, err := f.s.m.pg.ListFindingRetests(ids[0])
	if err != nil || len(rows) != 1 || rows[0].Status != "failed" {
		t.Fatalf("child retest after admission failure: %+v err=%v", rows, err)
	}
	if calls := p.calls[ids[0]]; calls != 0 {
		t.Fatalf("admission failure ran %d model calls", calls)
	}
}

// TestQueuedRetestPanicSealsOnlyNonterminalAndContinues pins M7: a provider
// panic must fail the affected item and keep draining the rest of the queue.
func TestQueuedRetestPanicSealsOnlyNonterminalAndContinues(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 2)
	base := newQueueProvider()
	f.s.chatAgent = agent.NewChatAgent(&panicQueueProvider{queueProvider: base, panicFinding: ids[0]}, "test", f.s.m.dir, nil, 10000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })

	f.queue(t, ids...)
	waitRetestQueueIdle(t, f.s)
	items := f.items(t)
	if len(items) != 2 {
		t.Fatalf("queue after panic=%s", describeItems(items))
	}
	if items[0].Status != "failed" || !strings.Contains(items[0].Error, "provider panic") {
		t.Fatalf("panic item status=%s error=%q", items[0].Status, items[0].Error)
	}
	if items[1].Status != "completed" {
		t.Fatalf("queue did not continue after panic: %s", describeItems(items))
	}
	rows, err := f.s.m.pg.ListFindingRetests(ids[0])
	if err != nil || len(rows) != 1 || rows[0].Status != "failed" {
		t.Fatalf("panic child retest: %+v err=%v", rows, err)
	}
}

// TestQueuedRetestClaimFailuresRetryWithBackoff pins the claim half of M7: a
// transient claim error must be retried a bounded number of times instead of
// leaving the queue pending until another enqueue or a restart.
func TestQueuedRetestClaimFailuresRetryWithBackoff(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	p := newQueueProvider()
	f.useProvider(p)
	counter := &retestQueueCountingDriver{base: stdlib.GetDefaultDriver()}
	f.s.m.pg = openCountingQueueDB(t, counter)
	counter.failClaims.Store(2)

	f.queue(t, ids[0])
	waitRetestQueueIdle(t, f.s)
	items := f.items(t)
	if len(items) != 1 || items[0].Status != "completed" {
		t.Fatalf("claim retry did not recover the queue: %s", describeItems(items))
	}
	if calls := p.calls[ids[0]]; calls == 0 {
		t.Fatalf("child never ran after claim retries: %s", describeItems(items))
	}
	if claims := counter.claims.Load(); claims < 3 {
		t.Fatalf("claim attempts=%d; want the injected failures retried", claims)
	}
}

// waitQueuedRetestsTerminal polls until every queued item is terminal or the
// budget expires. It tolerates the deliberate restart pause between pumps, when
// the queue is briefly unregistered but work is still pending.
func waitQueuedRetestsTerminal(t *testing.T, f *retestQueueFixture) []*db.ConversationRetest {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		items := f.items(t)
		done := len(items) > 0
		for _, item := range items {
			if item.Status == "pending" || item.Status == "running" {
				done = false
			}
		}
		if done || time.Now().After(deadline) {
			return items
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestQueuedRetestClaimFailuresRecoverPastBoundedAttempts pins the remaining M7
// gap: more transient claim failures than one bounded retry window must not end
// the drain permanently while the service is live.
func TestQueuedRetestClaimFailuresRecoverPastBoundedAttempts(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	p := newQueueProvider()
	f.useProvider(p)
	counter := &retestQueueCountingDriver{base: stdlib.GetDefaultDriver()}
	f.s.m.pg = openCountingQueueDB(t, counter)
	counter.failClaims.Store(5) // more than retestQueueClaimAttempts

	f.queue(t, ids[0])
	items := waitQueuedRetestsTerminal(t, f)
	waitRetestQueueIdle(t, f.s)
	if len(items) != 1 || items[0].Status != "completed" {
		t.Fatalf("claim failures past one bounded window stranded the queue: %s", describeItems(items))
	}
	if calls := p.calls[ids[0]]; calls == 0 {
		t.Fatalf("child never ran after prolonged claim failures: %s", describeItems(items))
	}
	if claims := counter.claims.Load(); claims < 6 {
		t.Fatalf("claim attempts=%d; want the pump to keep retrying past the injected failures", claims)
	}
}

// TestQueuedRetestClaimRetryStopsOnServiceCancellation is the positive control
// for the retry path: the pump must still stop promptly when the service context
// is cancelled, rather than retrying a failing claim forever.
func TestQueuedRetestClaimRetryStopsOnServiceCancellation(t *testing.T) {
	f := newRetestQueueServer(t)
	f.addFindings(t, 1)
	f.useProvider(newQueueProvider())
	counter := &retestQueueCountingDriver{base: stdlib.GetDefaultDriver()}
	f.s.m.pg = openCountingQueueDB(t, counter)
	counter.failClaims.Store(1_000_000)
	ctx, cancel := context.WithCancel(context.Background())
	f.s.ctx = ctx
	f.s.startRetestQueuePump(f.parent, locale.En)
	time.Sleep(100 * time.Millisecond) // let the bounded attempt window start

	start := time.Now()
	cancel()
	waitRetestQueueIdle(t, f.s)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("pump took %s to stop after service cancellation", elapsed)
	}
}

// TestQueuedRetestPendingReadbackFailureRetriesWhileServiceLives pins the other
// half of the queue-restart contract: when the final pending read fails, work
// queued during that read must not be stranded while the service context lives.
func TestQueuedRetestPendingReadbackFailureRetriesWhileServiceLives(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 3)
	p := newQueueProvider()
	p.gates[ids[0]] = make(chan struct{})
	f.useProvider(p)
	counter := &retestQueueCountingDriver{base: stdlib.GetDefaultDriver()}
	f.s.m.pg = openCountingQueueDB(t, counter)
	counter.failPending.Store(1)
	counter.pendingEnter = make(chan struct{}, 1)
	counter.pendingRelease = make(chan struct{})

	if _, _, _, err := f.s.m.pg.EnqueueConversationRetests(t.Context(), f.parent, ids[:1], "", db.MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	f.s.startRetestQueuePump(f.parent, locale.En)
	p.waitStarted(t, ids[0])
	// Add a second item while the pump is registered and the first turn is gated.
	if _, _, _, err := f.s.m.pg.EnqueueConversationRetests(t.Context(), f.parent, ids[1:2], "", db.MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	close(p.gates[ids[0]])

	select {
	case <-counter.pendingEnter:
	case <-time.After(10 * time.Second):
		t.Fatal("pump never reached the final pending readback")
	}
	// The pending read is now in doubt. Enqueue directly (not through the tool,
	// which would start a second pump) so only the restart path can drain it.
	if _, _, _, err := f.s.m.pg.EnqueueConversationRetests(t.Context(), f.parent, ids[2:], "", db.MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	close(counter.pendingRelease)

	items := waitQueuedRetestsTerminal(t, f)
	waitRetestQueueIdle(t, f.s)
	if len(items) != 3 {
		t.Fatalf("queue after pending readback failure: %s", describeItems(items))
	}
	for _, item := range items {
		if item.Status != "completed" {
			t.Fatalf("pending readback failure stranded work: %s", describeItems(items))
		}
	}
}

// TestQueuedRetestFinishFailureRetriesTerminalWrite pins the remaining M7 gap:
// one transient FinishConversationRetest error must not leave the claimed row
// running. Only the write is retried; the child turn is not re-executed.
func TestQueuedRetestFinishFailureRetriesTerminalWrite(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	p := newQueueProvider()
	f.useProvider(p)
	counter := &retestQueueCountingDriver{base: stdlib.GetDefaultDriver()}
	f.s.m.pg = openCountingQueueDB(t, counter)
	counter.failFinishes.Store(1)

	f.queue(t, ids[0])
	items := waitQueuedRetestsTerminal(t, f)
	waitRetestQueueIdle(t, f.s)
	if len(items) != 1 || items[0].Status != "completed" {
		t.Fatalf("finish write failure left the queue row nonterminal: %s", describeItems(items))
	}
	// One child turn issues two model calls (the record tool, then end_turn); a
	// finish retry must not add another turn.
	if calls := p.calls[ids[0]]; calls != 2 {
		t.Fatalf("child model calls=%d; a finish retry must not re-execute the child", calls)
	}
	if finishes := counter.finishes.Load(); finishes < 2 {
		t.Fatalf("finish attempts=%d; want the failed write retried", finishes)
	}
}

// TestQueuedRetestLinkFailureRetriesAlreadyActiveLink pins the created=false
// gap: a transient LinkConversationRetest error while linking an already-active
// retest must be retried instead of returning and leaving the claimed row
// running forever. Only the link write is retried; this path runs no child turn.
func TestQueuedRetestLinkFailureRetriesAlreadyActiveLink(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	p := newQueueProvider()
	f.useProvider(p)

	// A manual retest is already active for the finding, so the queue item is
	// claimed and then linked to that run instead of creating a child.
	manual, _, created, err := f.s.m.pg.CreateFindingRetest(t.Context(), ids[0], "manual")
	if err != nil || !created {
		t.Fatalf("manual retest: %v created=%v", err, created)
	}
	counter := &retestQueueCountingDriver{base: stdlib.GetDefaultDriver()}
	f.s.m.pg = openCountingQueueDB(t, counter)
	counter.failLinks.Store(1)

	f.queue(t, ids[0])
	items := waitQueuedRetestsTerminal(t, f)
	waitRetestQueueIdle(t, f.s)
	if len(items) != 1 || items[0].Status != "skipped" {
		t.Fatalf("link write failure left the claimed row nonterminal: %s", describeItems(items))
	}
	if items[0].RetestID == nil || *items[0].RetestID != manual.ID ||
		items[0].ConversationID == nil || *items[0].ConversationID != *manual.ConversationID {
		t.Fatalf("skip does not link the active retest: %s", describeItems(items))
	}
	if links := counter.links.Load(); links < 2 {
		t.Fatalf("link attempts=%d; want the failed write retried", links)
	}
	if len(p.calls) != 0 {
		t.Fatalf("link retry executed a child turn: %v", p.calls)
	}
}

// TestQueuedRetestLinkFailureRetriesChildLink pins the created=true gap: one
// transient child-link error must retry the write instead of sealing the freshly
// created child stopped, and the child turn must still run exactly once.
func TestQueuedRetestLinkFailureRetriesChildLink(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	p := newQueueProvider()
	f.useProvider(p)
	counter := &retestQueueCountingDriver{base: stdlib.GetDefaultDriver()}
	f.s.m.pg = openCountingQueueDB(t, counter)
	counter.failLinks.Store(1)

	f.queue(t, ids[0])
	items := waitQueuedRetestsTerminal(t, f)
	waitRetestQueueIdle(t, f.s)
	if len(items) != 1 || items[0].Status != "completed" {
		t.Fatalf("child link write failure sealed the retest: %s", describeItems(items))
	}
	if items[0].RetestID == nil || items[0].ConversationID == nil {
		t.Fatalf("child link missing after the retry: %s", describeItems(items))
	}
	if links := counter.links.Load(); links < 2 {
		t.Fatalf("link attempts=%d; want the failed write retried", links)
	}
	// One child turn issues two model calls (the record tool, then end_turn); a
	// link retry must not add another turn.
	if calls := p.calls[ids[0]]; calls != 2 {
		t.Fatalf("child model calls=%d; a link retry must not re-execute the child", calls)
	}
}

// TestQueuedRetestPumpStartsAfterAmbiguousEnqueue pins M8: the enqueue can commit
// and then fail its readback. The pump must start anyway, so the committed row is
// not stranded and a duplicate retry is not the only recovery.
func TestQueuedRetestPumpStartsAfterAmbiguousEnqueue(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	p := newQueueProvider()
	f.useProvider(p)

	counter := &retestQueueCountingDriver{base: stdlib.GetDefaultDriver()}
	// Keep the counted handle for the whole test: the pump's deferred pending
	// check can run after the idle wait, so swapping the handle back would race.
	f.s.m.pg = openCountingQueueDB(t, counter)
	counter.failReadback.Store(true)
	out := f.queue(t, ids[0])
	if !strings.Contains(out, "readback") && !strings.Contains(out, "error") {
		t.Fatalf("expected the enqueue readback failure to surface, got %s", out)
	}
	waitRetestQueueIdle(t, f.s)
	items := f.items(t)
	if len(items) != 1 || (items[0].Status != "completed" && items[0].Status != "failed") {
		t.Fatalf("committed row stranded after ambiguous enqueue: %s", describeItems(items))
	}
	if calls := p.calls[ids[0]]; calls == 0 {
		t.Fatalf("committed row never ran: %s", describeItems(items))
	}
}

// TestCollectQueuedRetestsIncludesLinkedActiveWork pins M9: a skipped queue item
// whose linked retest is still pending is active work for collect and wait, and
// the linked status is exposed to the panel/collect payloads.
func TestCollectQueuedRetestsIncludesLinkedActiveWork(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 1)
	f.useProvider(newQueueProvider())
	manual, _, created, err := f.s.m.pg.CreateFindingRetest(t.Context(), ids[0], "manual still active")
	if err != nil || !created {
		t.Fatalf("manual retest: %v created=%v", err, created)
	}
	f.queue(t, ids[0])
	waitRetestQueueIdle(t, f.s)

	out := f.collect(t, 0)
	items, _ := out["retests"].([]any)
	if len(items) != 1 {
		t.Fatalf("collect=%v", out)
	}
	first, _ := items[0].(map[string]any)
	if first["status"] != "skipped" || first["retest_status"] != "pending" {
		t.Fatalf("collect item=%v; want skipped + linked pending", first)
	}
	if out["pending"] != float64(1) {
		t.Fatalf("collect pending=%v while the linked retest is still active", out["pending"])
	}

	// Waiting must include the linked retest: it cannot return immediately while
	// the manual retest is pending.
	start := time.Now()
	waited := f.collect(t, 1)
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("collect returned after %s without waiting for the linked retest", elapsed)
	}
	if waited["pending"] != float64(1) {
		t.Fatalf("wait pending=%v", waited["pending"])
	}

	// Once the linked retest is terminal, the queue is idle again.
	if err := f.s.m.pg.FinishFindingRetest(manual.ID, "stopped", "manual stopped"); err != nil {
		t.Fatal(err)
	}
	out = f.collect(t, 0)
	if out["pending"] != float64(0) {
		t.Fatalf("collect pending=%v after the linked retest ended", out["pending"])
	}
}

// TestQueuedRetestPumpBacksOffWhileAnotherWorkerOwnsTheSlot pins C1: when a
// second process cannot claim because the running slot is held, it must not
// re-enter the claim/restart loop immediately.
func TestQueuedRetestPumpBacksOffWhileAnotherWorkerOwnsTheSlot(t *testing.T) {
	f := newRetestQueueServer(t)
	ids := f.addFindings(t, 2)
	if _, _, _, err := f.s.m.pg.EnqueueConversationRetests(t.Context(), f.parent, ids, "", db.MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	if first, err := f.s.m.pg.ClaimNextConversationRetest(t.Context(), f.parent); err != nil || first == nil {
		t.Fatalf("first claim: %v %v", first, err)
	}
	counter := &retestQueueCountingDriver{base: stdlib.GetDefaultDriver()}
	second := &Server{ctx: context.Background(), m: &Manager{pg: openCountingQueueDB(t, counter)}, retestQueuePumps: map[int64]bool{}}
	secondCtx, stopSecond := context.WithCancel(context.Background())
	second.ctx = secondCtx
	defer stopSecond()
	second.startRetestQueuePump(f.parent, locale.En)
	time.Sleep(700 * time.Millisecond)
	stopSecond()
	waitRetestQueueIdle(t, second)
	claims := counter.claims.Load()
	if claims == 0 || claims > 3 {
		t.Fatalf("second pump made %d claims in 700ms while the running slot was held; want a bounded retry, not a spin", claims)
	}
	if counter.pending.Load() == 0 {
		t.Fatal("expected the second pump to check for pending work")
	}
}

// retestQueueToolStore mirrors the DB subset used by the one-time queue-tool
// binding repair so a failing bind can be injected in tests.
type retestQueueToolStoreFake struct {
	seedErr string
	bindErr string
	flag    string
	seeds   int
}

func (s *retestQueueToolStoreFake) SeedTool(key, desc string, schema, agents json.RawMessage) error {
	if s.seedErr == key {
		return errors.New("injected seed failure")
	}
	s.seeds++
	return nil
}

func (s *retestQueueToolStoreFake) GetSetting(key string) (string, bool, error) {
	return s.flag, s.flag != "", nil
}

func (s *retestQueueToolStoreFake) AddAgentToToolBinding(agentKey string, keys []string) error {
	if s.bindErr == agentKey {
		return errors.New("injected bind failure")
	}
	return nil
}

func (s *retestQueueToolStoreFake) SetSetting(key, value string) error {
	s.flag = value
	return nil
}

// TestQueuedRetestSeedFlagOnlyAfterAllBindsSucceed pins L3: a failed seed or bind
// must leave the one-time flag unset so the next startup retries instead of
// silently keeping tools unbound forever.
func TestQueuedRetestSeedFlagOnlyAfterAllBindsSucceed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store *retestQueueToolStoreFake
		want  string
	}{
		{"bind failure", &retestQueueToolStoreFake{bindErr: "pentest"}, ""},
		{"seed failure", &retestQueueToolStoreFake{seedErr: "queue_finding_retests"}, ""},
		{"success", &retestQueueToolStoreFake{}, "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			(&Server{}).seedFindingRetestQueueToolsIn(tc.store)
			if tc.store.flag != tc.want {
				t.Fatalf("flag=%q want %q after %s", tc.store.flag, tc.want, tc.name)
			}
		})
	}
}

// TestParentDeleteKeepsExternalRetestsAndCleansOwnedWorkspaces is the M2
// regression: deleting a parent aborts only the child threads it owns. A skipped
// queue row may link a retest another conversation (or an operator) started, and
// that run must survive; the owned child's workspace must still be removed.
func TestParentDeleteKeepsExternalRetestsAndCleansOwnedWorkspaces(t *testing.T) {
	s, _ := newRetestServer(t)
	parent, err := s.m.pg.CreateConversation("auto", "parent delete", nil)
	if err != nil {
		t.Fatal(err)
	}
	child, err := s.m.pg.CreateConversation("auto", "owned child", nil)
	if err != nil {
		t.Fatal(err)
	}
	external, err := s.m.pg.CreateConversation("auto", "external retest", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM conversations WHERE id=ANY($1::bigint[])`, []int64{parent.ID, child.ID, external.ID})
	})
	if _, err := s.m.pg.Exec(`UPDATE conversations SET parent_conversation_id=$1 WHERE id=$2`, parent.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	finding, err := s.m.pg.AddFinding(0, 0, "parent-delete-test", "queued finding", "high", "s", "e", "parent-delete-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM findings WHERE worker='parent-delete-test'`) })
	if _, err := s.m.pg.Exec(`INSERT INTO conversation_retest_queue(parent_conversation_id,finding_id,position,status,conversation_id,finished_at)
		VALUES ($1,$2,1,'skipped',$3,now())`, parent.ID, finding, external.ID); err != nil {
		t.Fatal(err)
	}

	workspace := func(convID int64) string {
		dir := filepath.Join(s.m.dir, "sessions", s.convBusyKey(convID))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "artifact.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	childDir := workspace(child.ID)
	externalDir := workspace(external.ID)
	if err := os.MkdirAll(filepath.Join(s.m.dir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	var childCancels, externalCancels int
	s.chatMu.Lock()
	s.chatCancel[s.convBusyKey(child.ID)] = func(error) { childCancels++ }
	s.chatCancel[s.convBusyKey(external.ID)] = func(error) { externalCancels++ }
	s.chatMu.Unlock()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/api/conversations/"+strconv.FormatInt(parent.ID, 10), nil)
	req.SetPathValue("id", strconv.FormatInt(parent.ID, 10))
	s.pgDeleteConversation(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if childCancels != 1 {
		t.Fatalf("owned child cancellations = %d, want 1", childCancels)
	}
	if externalCancels != 0 {
		t.Fatalf("external retest was cancelled %d times", externalCancels)
	}
	if kept, err := s.m.pg.GetConversation(external.ID); err != nil || kept == nil {
		t.Fatalf("external conversation removed: %+v %v", kept, err)
	}
	if _, err := os.Stat(childDir); !os.IsNotExist(err) {
		t.Fatalf("owned child workspace still on disk: %v", err)
	}
	if _, err := os.Stat(externalDir); err != nil {
		t.Fatalf("external workspace removed: %v", err)
	}
	s.chatMu.Lock()
	delete(s.chatCancel, s.convBusyKey(child.ID))
	delete(s.chatCancel, s.convBusyKey(external.ID))
	s.chatMu.Unlock()
}
