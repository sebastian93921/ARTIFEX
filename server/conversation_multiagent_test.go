package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
)

var callIdentity = regexp.MustCompile(`You are [^\n]*\(([a-z][a-z0-9_]*)\)`)

type multiAgentCall struct {
	phase  string
	key    string
	prompt string
}

// classifyCall reads the phase marker and the addressed participant from the
// last user message, which is exactly what the coordinator sent.
func classifyCall(t *testing.T, req llm.CompletionRequest) multiAgentCall {
	t.Helper()
	text := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role != llm.RoleUser {
			continue
		}
		var b strings.Builder
		for _, block := range req.Messages[i].Content {
			if block.Type == llm.BlockText {
				b.WriteString(block.Text)
			}
		}
		text = b.String()
		break
	}
	call := multiAgentCall{prompt: text}
	switch {
	case strings.Contains(text, "[Joint conversation · evidence pass]"):
		call.phase = "evidence"
	case strings.Contains(text, "[Joint conversation · review pass]"):
		call.phase = "review"
	case strings.Contains(text, "[Joint conversation · adjudication]"):
		call.phase = "adjudication"
	default:
		call.phase = "other"
	}
	if m := callIdentity.FindStringSubmatch(text); m != nil {
		call.key = m[1]
	}
	return call
}

func textReply(s string) (llm.Message, string, llm.Usage, error) {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(s)}}, "end_turn", llm.Usage{}, nil
}

func newJointConversation(t *testing.T, s *Server, keys ...string) *db.Conversation {
	t.Helper()
	c, err := s.m.pg.CreateConversationWithParticipants(keys[0], "joint test", nil, keys)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(c.ID) })
	return c
}

func phaseSequence(calls []multiAgentCall) string {
	parts := make([]string, 0, len(calls))
	for _, c := range calls {
		parts = append(parts, c.phase+":"+c.key)
	}
	return strings.Join(parts, " ")
}

func TestMultiAgentTurnOrderPhasesAndForwarding(t *testing.T) {
	s, _ := newRetestServer(t)
	for _, key := range []string{"alpha", "beta", "gamma"} {
		mustTestAgent(t, s, key, strings.ToUpper(key[:1])+key[1:]+" Agent")
	}
	conv := newJointConversation(t, s, "alpha", "beta", "gamma")
	var calls []multiAgentCall
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		calls = append(calls, call)
		return textReply("EVIDENCE-FROM-" + call.key + "-" + call.phase)
	}})

	var acts []db.Activity
	if err := s.runMultiAgentTurn(t.Context(), conv, "Assess finding 12", func(a db.Activity) {
		acts = append(acts, a)
	}); err != nil {
		t.Fatal(err)
	}

	want := "evidence:alpha evidence:beta evidence:gamma review:alpha review:beta review:gamma adjudication:alpha"
	if got := phaseSequence(calls); got != want {
		t.Fatalf("sequence=%q want=%q", got, want)
	}

	review := calls[3]
	if !strings.Contains(review.prompt, "EVIDENCE-FROM-beta-evidence") || !strings.Contains(review.prompt, "EVIDENCE-FROM-gamma-evidence") {
		t.Fatal("review pass does not forward the other participants' evidence")
	}
	if strings.Contains(review.prompt, "EVIDENCE-FROM-alpha-evidence") {
		t.Fatal("review pass forwards the participant's own evidence")
	}
	for _, call := range calls[:6] {
		if !strings.Contains(call.prompt, "Do not write files") {
			t.Fatalf("%s pass does not reserve the deliverable for the adjudicator", call.phase)
		}
	}
	adj := calls[6]
	if strings.Contains(adj.prompt, "Do not write files") {
		t.Fatal("adjudication prompt tells the author not to write the deliverable")
	}
	for _, want := range []string{
		"EVIDENCE-FROM-alpha-evidence", "EVIDENCE-FROM-beta-evidence", "EVIDENCE-FROM-gamma-evidence",
		"EVIDENCE-FROM-alpha-review", "EVIDENCE-FROM-beta-review", "EVIDENCE-FROM-gamma-review",
	} {
		if !strings.Contains(adj.prompt, want) {
			t.Fatalf("adjudication prompt misses %s", want)
		}
	}
	if !strings.Contains(adj.prompt, "[Joint conversation · adjudication]") {
		t.Fatal("adjudication prompt lost its phase marker")
	}

	workers := map[string]bool{}
	for _, a := range acts {
		if a.Worker != "" {
			workers[a.Worker] = true
		}
	}
	for _, key := range []string{"alpha", "beta", "gamma"} {
		if !workers[key] {
			t.Fatalf("no activity attributed to %s: %+v", key, acts)
		}
	}
}

func TestMultiAgentTurnForwardingIsBounded(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "alpha", "Alpha Agent")
	mustTestAgent(t, s, "beta", "Beta Agent")
	conv := newJointConversation(t, s, "alpha", "beta")
	var calls []multiAgentCall
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		calls = append(calls, call)
		if call.phase == "evidence" && call.key == "alpha" {
			return textReply(strings.Repeat("A", maxForwardedEvidenceRunes+2000) + "TAILMARK")
		}
		return textReply("short")
	}})
	if err := s.runMultiAgentTurn(t.Context(), conv, "Assess", func(db.Activity) {}); err != nil {
		t.Fatal(err)
	}
	var review multiAgentCall
	for _, c := range calls {
		if c.phase == "review" && c.key == "beta" {
			review = c
		}
	}
	if !strings.Contains(review.prompt, "…(truncated for forwarding") {
		t.Fatal("long evidence was not truncated before forwarding")
	}
	if strings.Contains(review.prompt, "TAILMARK") {
		t.Fatal("truncation kept the evidence tail")
	}
	if len([]rune(review.prompt)) > maxForwardedEvidenceRunes+2000 {
		t.Fatalf("review prompt not bounded: %d runes", len([]rune(review.prompt)))
	}
}

func TestMultiAgentTurnIsolatesParticipantFailure(t *testing.T) {
	s, _ := newRetestServer(t)
	for _, key := range []string{"alpha", "beta", "gamma"} {
		mustTestAgent(t, s, key, strings.ToUpper(key[:1])+key[1:]+" Agent")
	}
	conv := newJointConversation(t, s, "alpha", "beta", "gamma")
	var calls []multiAgentCall
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		calls = append(calls, call)
		if call.phase == "evidence" && call.key == "beta" {
			return llm.Message{}, "", llm.Usage{}, errors.New("model exploded")
		}
		return textReply("EVIDENCE-FROM-" + call.key)
	}})
	var acts []db.Activity
	if err := s.runMultiAgentTurn(t.Context(), conv, "Assess", func(a db.Activity) { acts = append(acts, a) }); err != nil {
		t.Fatalf("one failed participant must not fail the turn: %v", err)
	}
	want := "evidence:alpha evidence:beta evidence:gamma review:alpha review:gamma adjudication:alpha"
	if got := phaseSequence(calls); got != want {
		t.Fatalf("sequence=%q want=%q", got, want)
	}
	reported := false
	for _, a := range acts {
		if a.Worker == "beta" && a.IsError && strings.Contains(a.Summary, "evidence pass") {
			reported = true
		}
	}
	if !reported {
		t.Fatalf("failed participant not reported: %+v", acts)
	}
}

func TestMultiAgentTurnHonoursCancellation(t *testing.T) {
	s, _ := newRetestServer(t)
	for _, key := range []string{"alpha", "beta"} {
		mustTestAgent(t, s, key, strings.ToUpper(key[:1])+key[1:]+" Agent")
	}
	conv := newJointConversation(t, s, "alpha", "beta")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		calls.Add(1)
		cancel() // the user stops the run during the first evidence pass
		return textReply("partial")
	}})
	err := s.runMultiAgentTurn(ctx, conv, "Assess", func(db.Activity) {})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v want context.Canceled", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("provider called %d times after cancellation", calls.Load())
	}
}

func TestMultiAgentTurnUsesPerParticipantSessions(t *testing.T) {
	s, _ := newRetestServer(t)
	for _, key := range []string{"alpha", "beta"} {
		mustTestAgent(t, s, key, strings.ToUpper(key[:1])+key[1:]+" Agent")
	}
	conv := newJointConversation(t, s, "alpha", "beta")
	txDir := t.TempDir()
	s.chatAgent = agent.NewChatAgent(retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		return textReply("EVIDENCE-FROM-" + call.key + "-" + call.phase)
	}}, "test", s.m.dir, transcript.NewStore(txDir), 10000)
	s.chatAgent.SetNonStreaming(func() bool { return true })
	if err := s.runMultiAgentTurn(t.Context(), conv, "Assess", func(db.Activity) {}); err != nil {
		t.Fatal(err)
	}
	store := transcript.NewStore(txDir)
	for _, key := range []string{"alpha", "beta"} {
		blob, err := os.ReadFile(store.MainPath(multiAgentSessionID(conv.ID, key)))
		if err != nil {
			t.Fatalf("%s transcript missing: %v", key, err)
		}
		if !strings.Contains(string(blob), "EVIDENCE-FROM-"+key+"-evidence") {
			t.Fatalf("%s transcript lacks its own evidence pass", key)
		}
	}
	if _, err := os.Stat(store.MainPath(s.convBusyKey(conv.ID))); !os.IsNotExist(err) {
		t.Fatal("joint turn wrote a shared single-agent transcript")
	}
}

func TestJointRetestRecordsVerdictThroughLifecycle(t *testing.T) {
	s, fid := newRetestServer(t)
	mustTestAgent(t, s, "analyst", "Evidence Analyst")
	var recorded atomic.Int32
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		if call.phase == "adjudication" && call.key == db.FindingRetestAgentKey && recorded.Add(1) == 1 {
			input := `{"verdict":"reproduced","summary":"still exploitable","evidence":"joint evidence: request replayed, marker observed"}`
			return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{
				Type: llm.BlockToolUse, ID: "joint-result", Name: "record_finding_retest_result", Input: json.RawMessage(input),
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
	if rows[0].Status != "completed" || rows[0].Verdict != "reproduced" || !strings.Contains(rows[0].Evidence, "joint evidence") {
		t.Fatalf("retest=%+v", rows[0])
	}
	conv, err := s.m.pg.GetConversation(*rows[0].ConversationID)
	if err != nil || conv == nil {
		t.Fatalf("conversation: %v", err)
	}
	if conv.AgentKey != db.FindingRetestAgentKey || strings.Join(conv.Participants, ",") != "retester,analyst" {
		t.Fatalf("agent=%q participants=%v", conv.AgentKey, conv.Participants)
	}
	// Severity is evidence discussion output, never an automatic side effect.
	f, err := s.m.pg.GetFinding(fid)
	if err != nil || f.Severity != "high" || f.Evidence != "original proof" {
		t.Fatalf("finding changed: %+v err=%v", f, err)
	}

	// The ordinary single-agent retest still starts and keeps its own semantics.
	w = retestRequest(s.startFindingRetest, "POST", fid, `{}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("single retest: %d %s", w.Code, w.Body)
	}
	var last struct {
		Created      bool             `json:"created"`
		Retest       db.FindingRetest `json:"retest"`
		Conversation *db.Conversation `json:"-"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &last)
	waitRetestIdle(t, s)
	single, err := s.m.pg.GetConversation(*last.Retest.ConversationID)
	if err != nil || len(single.Participants) != 0 {
		t.Fatalf("single retest participants=%v err=%v", single, err)
	}
}

func TestJointRetestRequiresRetesterParticipant(t *testing.T) {
	s, fid := newRetestServer(t)
	mustTestAgent(t, s, "analyst", "Evidence Analyst")
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	w := retestRequest(s.startFindingRetest, "POST", fid, `{"participants":["analyst","pentester"]}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "retest agent") {
		t.Fatalf("code=%d body=%s", w.Code, w.Body)
	}
}

// A thread that already has a single-agent transcript continues that history
// when it becomes joint: the primary participant resumes the legacy conv-<id>
// session instead of forking a per-participant one. Other participants stay
// isolated in their own sessions.
func TestJointPrimaryResumesLegacyTranscript(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "alpha", "Alpha Agent")
	mustTestAgent(t, s, "beta", "Beta Agent")
	txDir := filepath.Join(s.m.dir, "transcripts")
	s.chatAgent = agent.NewChatAgent(retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		if call.phase == "other" {
			return textReply("FIRST-TURN")
		}
		return textReply("EVIDENCE-FROM-" + call.key + "-" + call.phase)
	}}, "test", s.m.dir, transcript.NewStore(txDir), 10000)
	s.chatAgent.SetNonStreaming(func() bool { return true })

	conv, err := s.m.pg.CreateConversation("alpha", "legacy history", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	s.runConversationSync(conv, "first question", s.convBusyKey(conv.ID))
	store := transcript.NewStore(txDir)
	if _, err := os.Stat(store.MainPath(s.convBusyKey(conv.ID))); err != nil {
		t.Fatalf("legacy transcript missing before expansion: %v", err)
	}

	if err := s.m.pg.UpdateConversationParticipants(conv.ID, []string{"alpha", "beta"}); err != nil {
		t.Fatal(err)
	}
	joint, err := s.m.pg.GetConversation(conv.ID)
	if err != nil || joint == nil {
		t.Fatalf("reload: %+v err=%v", joint, err)
	}
	if err := s.runMultiAgentTurn(t.Context(), joint, "Assess", func(db.Activity) {}); err != nil {
		t.Fatal(err)
	}

	legacy, err := os.ReadFile(store.MainPath(s.convBusyKey(conv.ID)))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"FIRST-TURN", "EVIDENCE-FROM-alpha-evidence"} {
		if !strings.Contains(string(legacy), want) {
			t.Fatalf("primary joint turn did not resume the legacy transcript (missing %q): %s", want, legacy)
		}
	}
	if _, err := os.Stat(store.MainPath(multiAgentSessionID(conv.ID, "alpha"))); !os.IsNotExist(err) {
		t.Fatal("primary participant forked a new session instead of resuming the legacy transcript")
	}
	beta, err := os.ReadFile(store.MainPath(multiAgentSessionID(conv.ID, "beta")))
	if err != nil || !strings.Contains(string(beta), "EVIDENCE-FROM-beta-evidence") {
		t.Fatalf("other participant lost its isolated session: err=%v", err)
	}
}
