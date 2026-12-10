package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/guard"
)

// steeringQueue is the test stand-in for the server-side per-participant cursor:
// drain hands back everything queued as ONE batch.
type steeringQueue struct {
	mu   sync.Mutex
	msgs []string
}

func (q *steeringQueue) add(msg string) {
	q.mu.Lock()
	q.msgs = append(q.msgs, msg)
	q.mu.Unlock()
}

func (q *steeringQueue) drain() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.msgs) == 0 {
		return nil
	}
	batch := q.msgs
	q.msgs = nil
	return batch
}

func steeringCtx(t *testing.T, q *steeringQueue) context.Context {
	t.Helper()
	return WithChatSteeringDrains(t.Context(), func(string) func() []string { return q.drain })
}

// recordedProvider records every request it receives and answers through reply.
type recordedProvider struct {
	mu      sync.Mutex
	reports []llm.CompletionRequest
	reply   func(call int, report llm.CompletionRequest) (llm.Message, string, llm.Usage, error)
}

func (p *recordedProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.mu.Lock()
	p.reports = append(p.reports, req)
	call := len(p.reports)
	p.mu.Unlock()
	return p.reply(call, req)
}

func (p *recordedProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("steering tests expect non-streaming"))
	}
}

func (p *recordedProvider) request(call int) llm.CompletionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reports[call-1]
}

func (p *recordedProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reports)
}

func textReply(s string) (llm.Message, string, llm.Usage, error) {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(s)}}, "end_turn", llm.Usage{}, nil
}

func bashReply(id, command string) llm.ContentBlock {
	input, _ := json.Marshal(map[string]string{"command": command})
	return llm.ContentBlock{Type: llm.BlockToolUse, ID: id, Name: "Bash", Input: input}
}

func requestUserTexts(req llm.CompletionRequest) []string {
	var out []string
	for _, msg := range req.Messages {
		if msg.Role != llm.RoleUser {
			continue
		}
		var b strings.Builder
		for _, block := range msg.Content {
			if block.Type == llm.BlockText {
				b.WriteString(block.Text)
			}
		}
		out = append(out, b.String())
	}
	return out
}

func requestContains(req llm.CompletionRequest, want string) bool {
	for _, text := range requestUserTexts(req) {
		if strings.Contains(text, want) {
			return true
		}
	}
	// Hook-blocked tool calls reach the model as tool results, not user messages.
	for _, msg := range req.Messages {
		for _, block := range msg.Content {
			if block.Type != llm.BlockToolResult {
				continue
			}
			var b strings.Builder
			for _, inner := range block.Content {
				if inner.Type == llm.BlockText {
					b.WriteString(inner.Text)
				}
			}
			if strings.Contains(b.String(), want) {
				return true
			}
		}
	}
	return false
}

// TestChatDeliversBatchedSteeringAndLateGuidance proves the two delivery paths
// that used to lose messages: several messages queued before a text-only Stop are
// delivered as ONE batch, and guidance accepted while the model writes the
// Stop-triggered continuation (when the harness suppresses further Stop hooks) is
// delivered by a bounded same-session continuation.
func TestChatDeliversBatchedSteeringAndLateGuidance(t *testing.T) {
	q := &steeringQueue{}
	q.add("first guidance")
	q.add("second guidance")
	provider := &recordedProvider{reply: func(call int, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		switch call {
		case 1:
			return textReply("answer one")
		case 2:
			// Arrives while the model answers the Stop-triggered continuation.
			q.add("late guidance")
			return textReply("answer two")
		default:
			return textReply("answer three")
		}
	}}
	chat := NewChatAgent(provider, "fixture", t.TempDir(), nil, 100000)
	chat.SetNonStreaming(func() bool { return true })

	text, err := chat.Chat(steeringCtx(t, q), "alpha", "conv-1", "start", 8, time.Minute, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if text != "answer three" {
		t.Fatalf("final text = %q, want the last continuation answer", text)
	}
	if got := provider.calls(); got != 3 {
		t.Fatalf("model calls = %d, want 3 (initial + stop continuation + steering continuation)", got)
	}
	second := provider.request(2)
	if !requestContains(second, "first guidance") || !requestContains(second, "second guidance") {
		t.Fatalf("Stop continuation dropped queued guidance: %v", requestUserTexts(second))
	}
	if n := strings.Count(strings.Join(requestUserTexts(second), "\n"), "[Live user steering]"); n != 1 {
		t.Fatalf("queued steering was delivered in %d messages, want 1 batch", n)
	}
	third := provider.request(3)
	if !requestContains(third, "late guidance") {
		t.Fatalf("guidance accepted during the Stop continuation was dropped: %v", requestUserTexts(third))
	}
	if q.drain() != nil {
		t.Fatal("delivery left guidance queued")
	}
}

// TestChatSkipsSiblingToolCallsAfterSteering covers the multi-tool turn: once
// steering interrupts one tool call, the rest of that model turn's tools are
// skipped, and the next model call runs tools normally again.
func TestChatSkipsSiblingToolCallsAfterSteering(t *testing.T) {
	const sessionID = "conv-siblings"
	q := &steeringQueue{}
	q.add("stop probing and summarise")
	provider := &recordedProvider{reply: func(call int, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		switch call {
		case 1:
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				bashReply("tool-1", "echo one >> hits.txt"),
				bashReply("tool-2", "echo two >> hits.txt"),
			}}, "tool_use", llm.Usage{}, nil
		case 2:
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				bashReply("tool-3", "echo three > next.txt"),
			}}, "tool_use", llm.Usage{}, nil
		default:
			return textReply("done")
		}
	}}
	dir := t.TempDir()
	chat := NewChatAgent(provider, "fixture", dir, nil, 100000)
	chat.SetNonStreaming(func() bool { return true })

	var results []db.Activity
	if _, err := chat.Chat(steeringCtx(t, q), "alpha", sessionID, "probe it", 8, time.Minute, false, func(a db.Activity) {
		if a.Kind == "tool_result" {
			results = append(results, a)
		}
	}); err != nil {
		t.Fatal(err)
	}

	sessionDir := filepath.Join(dir, "sessions", sessionID)
	if _, err := os.Stat(filepath.Join(sessionDir, "hits.txt")); !os.IsNotExist(err) {
		t.Fatalf("a sibling tool ran after steering interrupted the turn (err=%v)", err)
	}
	next, err := os.ReadFile(filepath.Join(sessionDir, "next.txt"))
	if err != nil || strings.TrimSpace(string(next)) != "three" {
		t.Fatalf("tools of the next model turn were wrongly suppressed: %q err=%v", next, err)
	}
	interrupted, skipped := false, false
	for _, a := range results {
		if strings.Contains(a.Detail, "not executed") {
			interrupted = true
		}
		if strings.Contains(a.Detail, "Skipped") {
			skipped = true
		}
	}
	if !interrupted || !skipped {
		t.Fatalf("tool results do not show interrupted+skipped siblings: %+v", results)
	}
	second := provider.request(2)
	if !requestContains(second, "stop probing and summarise") {
		t.Fatal("the model never saw the steering it was interrupted for")
	}
	if !requestContains(second, "Skipped: live user steering") {
		t.Fatal("the model never saw why the sibling tool was skipped")
	}
}

// TestChatSkipsSiblingsAtomically guards the concurrent path: parallel sibling
// tools must never both run because two PreToolUse calls raced past the state.
func TestChatSkipsSiblingsAtomically(t *testing.T) {
	q := &steeringQueue{}
	q.add("only once")
	state := &chatSteeringState{}
	h := chatSteeringHooks{drain: q.drain, state: state}
	const tools = 8
	var delivered, skipped, allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < tools; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			block, msg, _ := h.PreToolUse(context.Background(), "Bash", nil)
			switch {
			case !block:
				allowed.Add(1)
			case strings.Contains(msg, "Skipped"):
				skipped.Add(1)
			default:
				delivered.Add(1)
			}
		}()
	}
	wg.Wait()
	if delivered.Load() != 1 || skipped.Load() != tools-1 || allowed.Load() != 0 {
		t.Fatalf("delivered=%d skipped=%d allowed=%d", delivered.Load(), skipped.Load(), allowed.Load())
	}
	// The next model call clears the suppression.
	state.reset()
	if block, _, _ := h.PreToolUse(context.Background(), "Bash", nil); block {
		t.Fatal("suppression survived the next model call")
	}
}

type vetoHooks struct {
	prevent bool
	used    atomic.Int32
}

func (v *vetoHooks) PreToolUse(context.Context, string, []byte) (bool, string, []byte) {
	v.used.Add(1)
	return false, "", nil
}

func (v *vetoHooks) PostToolUse(context.Context, string, []byte, []byte, bool) {}

func (v *vetoHooks) Stop(context.Context, []llm.Message) (bool, []string, string) {
	v.used.Add(1)
	return v.prevent, nil, "inner veto"
}

// TestChatSteeringPreservesInnerHooks keeps the two guarantees L4 named: an
// inner Stop veto wins over delivery, and a cancelled run consumes nothing.
func TestChatSteeringPreservesInnerHooks(t *testing.T) {
	q := &steeringQueue{}
	q.add("guidance")
	inner := &vetoHooks{prevent: true}
	h := chatSteeringHooks{inner: inner, drain: q.drain, state: &chatSteeringState{}}
	prevent, blocking, message := h.Stop(context.Background(), nil)
	if !prevent || len(blocking) != 0 || message != "inner veto" {
		t.Fatalf("inner veto was overridden: prevent=%v blocking=%v message=%q", prevent, blocking, message)
	}
	if len(q.msgs) != 1 {
		t.Fatal("a prevented continuation still consumed steering")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	h = chatSteeringHooks{drain: q.drain, state: &chatSteeringState{}}
	if block, _, _ := h.PreToolUse(cancelled, "Bash", nil); block {
		t.Fatal("PreToolUse consumed steering on a cancelled run")
	}
	if _, blocking, _ := h.Stop(cancelled, nil); len(blocking) != 0 {
		t.Fatal("Stop consumed steering on a cancelled run")
	}
	if len(q.msgs) != 1 {
		t.Fatal("cancelled hooks drained the queue")
	}
}

// streamProvider drives the streaming path; script returns one turn's events.
type streamProvider struct {
	mu     sync.Mutex
	call   int
	script func(call int, yield func(llm.StreamEvent, error) bool) bool
}

func (p *streamProvider) Next(yield func(llm.StreamEvent, error) bool) bool {
	p.mu.Lock()
	p.call++
	call := p.call
	p.mu.Unlock()
	return p.script(call, yield)
}

func (p *streamProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.call
}

func (p *streamProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		p.Next(yield)
	}
}

func (p *streamProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("streaming test expects Stream")
}

// TestChatSealDeliversLateGuidanceWithinBudget is the positive control for the
// in-Chat final drain: on a clean completion the seal runs once and its guidance
// is delivered as one more same-session continuation.
func TestChatSealDeliversLateGuidanceWithinBudget(t *testing.T) {
	seals := 0
	provider := &recordedProvider{reply: func(call int, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return textReply(fmt.Sprintf("answer %d", call))
	}}
	ctx := WithChatSteeringDrains(t.Context(), func(string) func() []string {
		return func() []string { return nil }
	})
	ctx = WithChatSteeringSeal(ctx, func(string) []string {
		seals++
		return []string{"sealed guidance"}
	})
	chat := NewChatAgent(provider, "fixture", t.TempDir(), nil, 100000)
	chat.SetNonStreaming(func() bool { return true })

	text, err := chat.Chat(ctx, "alpha", "conv-seal", "start", 8, time.Minute, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if seals != 1 {
		t.Fatalf("seal calls = %d, want 1", seals)
	}
	if provider.calls() != 2 {
		t.Fatalf("model calls = %d, want 2 (initial + sealed continuation)", provider.calls())
	}
	if !strings.Contains(text, "answer 2") {
		t.Fatalf("final text = %q, want the continuation answer", text)
	}
	if !requestContains(provider.request(2), "sealed guidance") {
		t.Fatal("sealed guidance never reached the model")
	}
}

// TestChatSealSkippedWhenBudgetStopsTheRun proves the final drain cannot extend a
// turn that already stopped on MaxTurns.
func TestChatSealSkippedWhenBudgetStopsTheRun(t *testing.T) {
	dir := t.TempDir()
	seals := 0
	provider := &recordedProvider{reply: func(call int, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		if call == 1 {
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				bashReply("budget-tool", "echo ran > budget.txt"),
			}}, "tool_use", llm.Usage{}, nil
		}
		return textReply("should not happen")
	}}
	ctx := WithChatSteeringDrains(t.Context(), func(string) func() []string {
		return func() []string { return nil }
	})
	ctx = WithChatSteeringSeal(ctx, func(string) []string {
		seals++
		return []string{"must not be delivered"}
	})
	chat := NewChatAgent(provider, "fixture", dir, nil, 100000)
	chat.SetNonStreaming(func() bool { return true })

	if _, err := chat.Chat(ctx, "alpha", "conv-budget", "start", 1, time.Minute, false, nil); err != nil {
		t.Fatal(err)
	}
	if seals != 0 {
		t.Fatalf("seal ran %d time(s) after a budget stop", seals)
	}
	if requestContains(provider.request(provider.calls()), "must not be delivered") {
		t.Fatal("a post-budget continuation delivered sealed guidance")
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions", "conv-budget", "budget.txt")); err != nil {
		t.Fatalf("the budgeted tool turn did not run: %v", err)
	}
}

// TestChatSealSkippedWhenTheRunFails proves a failed run never runs the final
// drain: guidance it could not deliver stays reportable.
func TestChatSealSkippedWhenTheRunFails(t *testing.T) {
	seals := 0
	provider := &recordedProvider{reply: func(int, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return llm.Message{}, "", llm.Usage{}, errors.New("model exploded")
	}}
	ctx := WithChatSteeringDrains(t.Context(), func(string) func() []string {
		return func() []string { return nil }
	})
	ctx = WithChatSteeringSeal(ctx, func(string) []string {
		seals++
		return []string{"must not be delivered"}
	})
	chat := NewChatAgent(provider, "fixture", t.TempDir(), nil, 100000)
	chat.SetNonStreaming(func() bool { return true })
	chat.SetGuard(guard.New())

	if _, err := chat.Chat(ctx, "alpha", "conv-veto", "start", 8, time.Minute, false, nil); err == nil {
		t.Fatal("expected the model error to surface")
	}
	if seals != 0 {
		t.Fatalf("seal ran %d time(s) on a failed run", seals)
	}
}

// TestChatSteeringWithGuardAndStreaming covers the streaming path with a real
// guard attached: steering still blocks the first tool, and the guard wrapper
// keeps working when no steering is pending.
func TestChatSteeringWithGuardAndStreaming(t *testing.T) {
	const sessionID = "conv-stream"
	q := &steeringQueue{}
	q.add("stop and report")
	dir := t.TempDir()
	provider := &streamProvider{script: func(call int, yield func(llm.StreamEvent, error) bool) bool {
		switch call {
		case 1:
			if !yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s1", ToolName: "Bash"}, nil) {
				return false
			}
			if !yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo streamed > stream.txt"}`}, nil) {
				return false
			}
			yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "tool_use"}, nil)
			yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
			return true
		default:
			if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "done"}, nil) {
				return false
			}
			yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
			yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
			return true
		}
	}}
	chat := NewChatAgent(provider, "fixture", dir, nil, 100000)
	chat.SetGuard(guard.New())

	var results []db.Activity
	if _, err := chat.Chat(steeringCtx(t, q), "alpha", sessionID, "probe", 8, time.Minute, false, func(a db.Activity) {
		if a.Kind == "tool_result" {
			results = append(results, a)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions", sessionID, "stream.txt")); !os.IsNotExist(err) {
		t.Fatalf("streamed tool ran despite live steering (err=%v)", err)
	}
	blocked := false
	for _, a := range results {
		if strings.Contains(a.Detail, "not executed") {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("streamed tool was not blocked by steering: %+v", results)
	}
	if provider.calls() < 2 {
		t.Fatalf("model calls = %d, want the steering continuation to run", provider.calls())
	}
}

// activityLog records emitted activities for exact assertions.
type activityLog struct {
	mu    sync.Mutex
	items []db.Activity
}

func (l *activityLog) emit(a db.Activity) {
	l.mu.Lock()
	l.items = append(l.items, a)
	l.mu.Unlock()
}

func (l *activityLog) snapshot() []db.Activity {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]db.Activity(nil), l.items...)
}

func usageReply(text string, in, out int) (llm.Message, string, llm.Usage, error) {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(text)}}, "end_turn",
		llm.Usage{InputTokens: in, OutputTokens: out}, nil
}

// TestStopContinuationFlushesAnswerOneExactly is the R1 regression: after a Stop
// continuation, the pre-steering answer is one text row and the continuation's
// answer is one result row — never glued, never duplicated — even with live usage.
func TestStopContinuationFlushesAnswerOneExactly(t *testing.T) {
	for _, tc := range []struct {
		name     string
		thinking bool
	}{
		{name: "plain text"},
		{name: "thinking then text", thinking: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &steeringQueue{}
			q.add("stop and summarise")
			var call int
			provider := &recordedProvider{reply: func(_ int, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
				call++
				if call == 1 {
					return usageReply("answer one", 10, 5)
				}
				if tc.thinking {
					return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
						{Type: llm.BlockThinking, Thinking: "considering guidance"},
						llm.TextBlock("answer two"),
					}}, "end_turn", llm.Usage{InputTokens: 20, OutputTokens: 7}, nil
				}
				return usageReply("answer two", 20, 7)
			}}
			chat := NewChatAgent(provider, "fixture", t.TempDir(), nil, 100000)
			chat.SetNonStreaming(func() bool { return true })
			log := &activityLog{}
			if _, err := chat.Chat(steeringCtx(t, q), "alpha", "conv-1", "start", 8, time.Minute, false, log.emit); err != nil {
				t.Fatal(err)
			}
			var texts, results, usages []db.Activity
			for _, a := range log.snapshot() {
				switch a.Kind {
				case "text":
					texts = append(texts, a)
				case "result":
					results = append(results, a)
				case "usage":
					usages = append(usages, a)
				}
			}
			if len(texts) != 1 || texts[0].Summary != "answer one" {
				t.Fatalf("text rows = %+v, want exactly one 'answer one'", texts)
			}
			if len(results) != 1 || results[0].Summary != "answer two" {
				t.Fatalf("result rows = %+v, want exactly one 'answer two'", results)
			}
			if len(usages) == 0 {
				t.Fatal("no usage activity recorded")
			}
			for _, u := range usages {
				if u.InputTokens == nil || *u.InputTokens == 0 {
					t.Fatalf("usage row lost its token counts: %+v", u)
				}
			}
			// The continuation's answer must not also appear as a text bubble.
			for _, text := range texts {
				if strings.Contains(text.Summary, "answer two") {
					t.Fatalf("continuation answer duplicated as a text row: %+v", texts)
				}
			}
		})
	}
}

type vetoRunner struct {
	used atomic.Int32
}

func (v *vetoRunner) PreToolUse(context.Context, string, []byte) (bool, string, []byte) {
	return false, "", nil
}
func (v *vetoRunner) PostToolUse(context.Context, string, []byte, []byte, bool) {}
func (v *vetoRunner) Stop(context.Context, []llm.Message) (bool, []string, string) {
	v.used.Add(1)
	return true, nil, "inner veto"
}

// TestChatSealSkippedAfterStopHookVeto drives a REAL inner Stop veto through the
// harness: the run ends prevented, so the seal never runs and no continuation is
// launched on top of the veto.
func TestChatSealSkippedAfterStopHookVeto(t *testing.T) {
	seals := 0
	provider := &recordedProvider{reply: func(int, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return usageReply("answer", 5, 5)
	}}
	veto := &vetoRunner{}
	chat := NewChatAgent(provider, "fixture", t.TempDir(), nil, 100000)
	chat.SetNonStreaming(func() bool { return true })
	chat.extraHooks = veto
	ctx := WithChatSteeringDrains(t.Context(), func(string) func() []string {
		return func() []string { return nil }
	})
	ctx = WithChatSteeringSeal(ctx, func(string) []string {
		seals++
		return []string{"must not run"}
	})
	if _, err := chat.Chat(ctx, "alpha", "conv-veto", "start", 8, time.Minute, false, nil); err != nil {
		t.Fatal(err)
	}
	if veto.used.Load() == 0 {
		t.Fatal("inner Stop hook never ran")
	}
	if seals != 0 {
		t.Fatalf("seal ran %d time(s) after a Stop veto", seals)
	}
	if provider.calls() != 1 {
		t.Fatalf("model calls = %d, want 1 (no continuation over a veto)", provider.calls())
	}
}

// TestChatContinuationsRespectMaxTurns proves turns accumulate across
// continuations: a spent budget blocks the late-steering continuation.
func TestChatContinuationsRespectMaxTurns(t *testing.T) {
	seals := 0
	provider := &recordedProvider{reply: func(int, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return usageReply("answer", 5, 5)
	}}
	chat := NewChatAgent(provider, "fixture", t.TempDir(), nil, 100000)
	chat.SetNonStreaming(func() bool { return true })
	ctx := WithChatSteeringDrains(t.Context(), func(string) func() []string {
		return func() []string { return nil }
	})
	ctx = WithChatSteeringSeal(ctx, func(string) []string {
		seals++
		return []string{"late guidance"}
	})
	if _, err := chat.Chat(ctx, "alpha", "conv-budget", "start", 1, time.Minute, false, nil); err != nil {
		t.Fatal(err)
	}
	if seals != 0 {
		t.Fatalf("seal ran %d time(s) after the turn budget was spent", seals)
	}
	if provider.calls() != 1 {
		t.Fatalf("model calls = %d, want 1", provider.calls())
	}
}

// TestChatContinuationsRespectMaxDuration proves the elapsed-turn check blocks a
// continuation once the wall-clock budget is spent.
func TestChatContinuationsRespectMaxDuration(t *testing.T) {
	seals := 0
	provider := &recordedProvider{reply: func(int, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		time.Sleep(25 * time.Millisecond)
		return usageReply("answer", 5, 5)
	}}
	chat := NewChatAgent(provider, "fixture", t.TempDir(), nil, 100000)
	chat.SetNonStreaming(func() bool { return true })
	ctx := WithChatSteeringDrains(t.Context(), func(string) func() []string {
		return func() []string { return nil }
	})
	ctx = WithChatSteeringSeal(ctx, func(string) []string {
		seals++
		return []string{"late guidance"}
	})
	if _, err := chat.Chat(ctx, "alpha", "conv-duration", "start", 8, 10*time.Millisecond, false, nil); err != nil {
		t.Fatal(err)
	}
	if seals != 0 {
		t.Fatalf("seal ran %d time(s) after the wall-clock budget was spent", seals)
	}
	if provider.calls() != 1 {
		t.Fatalf("model calls = %d, want 1", provider.calls())
	}
}

// TestSteeringHooksOnlyFireForMainLoopCalls covers M3: the provider stays raw, so a
// call made directly against it (what compaction's summarizer does) never starts or
// commits a steering turn.
func TestSteeringHooksOnlyFireForMainLoopCalls(t *testing.T) {
	var begins, commits, ends atomic.Int32
	provider := &recordedProvider{reply: func(int, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return usageReply("answer", 5, 5)
	}}
	chat := NewChatAgent(provider, "fixture", t.TempDir(), nil, 100000)
	chat.SetNonStreaming(func() bool { return true })
	ctx := WithChatSteeringDrains(t.Context(), func(string) func() []string {
		return func() []string { return nil }
	})
	ctx = WithChatSteeringTurnHooks(ctx, func() { begins.Add(1) }, func() { commits.Add(1) }, func() { ends.Add(1) })

	if _, err := chat.Chat(ctx, "alpha", "conv-hooks", "start", 8, time.Minute, false, nil); err != nil {
		t.Fatal(err)
	}
	if begins.Load() != 1 || commits.Load() != 1 || ends.Load() != 1 {
		t.Fatalf("hooks = begin %d commit %d end %d, want 1/1/1", begins.Load(), commits.Load(), ends.Load())
	}
	// A summarizer-style call against the raw provider must not touch the hooks.
	for range chat.prov.Stream(t.Context(), llm.CompletionRequest{}) {
	}
	if begins.Load() != 1 || commits.Load() != 1 {
		t.Fatalf("an auxiliary provider call fired steering hooks: begin %d commit %d", begins.Load(), commits.Load())
	}
}

// TestSteeringCallModelCommitBoundaries covers M3's commit rule directly: only a
// fully consumed, error-free call with a live context commits.
func TestSteeringCallModelCommitBoundaries(t *testing.T) {
	events := func(n int, err error) iter.Seq2[llm.StreamEvent, error] {
		return func(yield func(llm.StreamEvent, error) bool) {
			for i := 0; i < n; i++ {
				if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "x"}, nil) {
					return
				}
			}
			if err != nil {
				yield(llm.StreamEvent{}, err)
			}
		}
	}
	provider := &recordedProvider{reply: func(int, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return usageReply("answer", 1, 1)
	}}
	for _, tc := range []struct {
		name       string
		stream     iter.Seq2[llm.StreamEvent, error]
		limit      int // 0 = consume everything; >0 = stop after limit events
		cancelCtx  bool
		wantCommit int32
	}{
		{name: "clean", stream: events(2, nil), wantCommit: 1},
		{name: "yielded error", stream: events(1, errors.New("boom")), wantCommit: 0},
		{name: "consumer stopped early", stream: events(5, nil), limit: 1, wantCommit: 0},
		{name: "cancelled context", stream: events(2, nil), cancelCtx: true, wantCommit: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var begins, commits atomic.Int32
			hooks := chatSteeringTurnHooks{begin: func() { begins.Add(1) }, commit: func() { commits.Add(1) }, end: func() {}}
			wrapped, _ := wrapSteeringModelCalls(provider, func(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
				return tc.stream
			}, nil, hooks)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelCtx {
				cancel()
			}
			consumed := 0
			for _, err := range wrapped(ctx, llm.CompletionRequest{}) {
				if err != nil {
					break
				}
				consumed++
				if tc.limit > 0 && consumed >= tc.limit {
					break
				}
			}
			if begins.Load() != 1 {
				t.Fatalf("begin = %d, want 1", begins.Load())
			}
			if commits.Load() != tc.wantCommit {
				t.Fatalf("commit = %d, want %d", commits.Load(), tc.wantCommit)
			}
		})
	}
}
