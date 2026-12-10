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
