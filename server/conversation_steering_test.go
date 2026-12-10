package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/locale"
)

// queueReady accepts one steering message and publishes it, mirroring the handler's
// successful persist path (invisible until its transcript row exists).
func queueReady(t *testing.T, s *Server, busyKey, msg string) int {
	t.Helper()
	queued, ticket, err := s.queueConversationSteering(busyKey, msg)
	if err != nil {
		t.Fatalf("queue steering: %v", err)
	}
	if !s.readyConversationSteering(busyKey, ticket) {
		t.Fatalf("ready steering refused for %s", busyKey)
	}
	return queued
}

func stopConversation(s *Server, id int64) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.SetPathValue("id", strconv.FormatInt(id, 10))
	w := httptest.NewRecorder()
	s.pgStopConversation(w, r)
	return w
}

func steerRequest(s *Server, id int64, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.SetPathValue("id", fmt.Sprintf("%d", id))
	w := httptest.NewRecorder()
	s.pgSteerConversation(w, r)
	return w
}

// lastUserText is the newest user message, i.e. what the coordinator or a
// steering injection just added to that participant's session.
func lastUserText(req llm.CompletionRequest) string {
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
		return b.String()
	}
	return ""
}

// userTexts concatenates every user message in a request.
func userTexts(req llm.CompletionRequest) []string {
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

// requestIdentity attributes a continuation call to the participant whose
// session is being resumed, when the newest message is no longer a phase prompt.
func requestIdentity(req llm.CompletionRequest) string {
	for _, msg := range req.Messages {
		for _, block := range msg.Content {
			if block.Type != llm.BlockText {
				continue
			}
			if m := callIdentity.FindStringSubmatch(block.Text); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

func steeringActivities(t *testing.T, s *Server, convID int64) []db.Activity {
	t.Helper()
	rows, _, err := s.m.pg.ConvActivityList(convID, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestConversationSteeringRejectedDuringAdmissionWindow covers H1: a request that
// arrives between admission and the moment the run is steerable is refused, so
// nothing can be queued, persisted, or reordered before the initiating message.
func TestConversationSteeringRejectedDuringAdmissionWindow(t *testing.T) {
	s := &Server{ctx: context.Background(), chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	if !s.admitConversationRun("conv-1") {
		t.Fatal("admission not granted")
	}
	if _, _, err := s.queueConversationSteering("conv-1", "too early"); err == nil {
		t.Fatal("steering was accepted during the admission window")
	}
	if pending := s.drainConversationSteering("conv-1", "auto"); len(pending) != 0 {
		t.Fatalf("admission window left steering queued: %v", pending)
	}
	s.releaseConversationRun("conv-1")
	// Arming without a run context (no cancel func, no state) must not invent one.
	if s.armConversationSteering("conv-1") {
		t.Fatal("armed a run that has no run context")
	}
	if _, _, err := s.queueConversationSteering("conv-1", "now allowed"); err == nil {
		t.Fatal("steering accepted without a run context")
	}
	// A real run context creates the state the turn will arm.
	_, cancel := s.conversationRunContext(1, "conv-1")
	defer cancel(agent.AbortChatTurnFinished)
	if !s.armConversationSteering("conv-1") {
		t.Fatal("arm refused on a live run")
	}
	queueReady(t, s, "conv-1", "now allowed")
	// A stop that beats the goroutine latches the state closed; arming must fail.
	s.stopConversationSteering("conv-1")
	if s.armConversationSteering("conv-1") {
		t.Fatal("re-armed an already stopped run")
	}
	if _, _, err := s.queueConversationSteering("conv-1", "too late"); err == nil {
		t.Fatal("stopped run accepted steering")
	}
}

// TestConversationSteeringRejectedSendLeavesNoState proves a refused send (503,
// no usable LLM) starts no run, writes no transcript rows, and cannot hand
// guidance to the next turn.
func TestConversationSteeringRejectedSendLeavesNoState(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "steering admission", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)

	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"message":"hello"}`))
	r.SetPathValue("id", fmt.Sprintf("%d", conv.ID))
	w := httptest.NewRecorder()
	s.pgSendConversationMessage(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("send status = %d body=%s, want 503", w.Code, w.Body)
	}
	if rows := steeringActivities(t, s, conv.ID); len(rows) != 0 {
		t.Fatalf("rejected send mutated the transcript: %+v", rows)
	}
	s.chatMu.Lock()
	busy, steer := s.chatBusy[busyKey], s.chatSteer[busyKey]
	s.chatMu.Unlock()
	if busy || steer != nil {
		t.Fatalf("rejected send leaked run state: busy=%v steering=%v", busy, steer)
	}
	if _, _, err := s.queueConversationSteering(busyKey, "late"); err == nil {
		t.Fatal("idle conversation accepted steering")
	}
}

// TestConversationSteeringStopClosesBeforeTeardown covers M2: stop closes the
// steerable window before cancellation, a late request gets 409 and writes no
// transcript row, and accepted-but-undelivered guidance is reported rather than
// silently discarded.
func TestConversationSteeringStopClosesBeforeTeardown(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "steering stop", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("admission not granted")
	}
	_, cancel := s.conversationRunContext(conv.ID, busyKey)
	s.armConversationSteering(busyKey)

	if w := steerRequest(s, conv.ID, `{"message":"keep going"}`); w.Code != http.StatusAccepted {
		t.Fatalf("steer status = %d body=%s", w.Code, w.Body)
	}
	rows := steeringActivities(t, s, conv.ID)
	if len(rows) != 1 {
		t.Fatalf("accepted steering was not persisted: %+v", rows)
	}
	detail, err := s.m.pg.ConvActivityDetail(conv.ID, rows[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].Summary != "Steering: keep going" || detail != "Steering: keep going" {
		t.Fatalf("steering row lost its marker: summary=%q detail=%q", rows[0].Summary, detail)
	}

	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.SetPathValue("id", fmt.Sprintf("%d", conv.ID))
	w := httptest.NewRecorder()
	s.pgStopConversation(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("stop status = %d body=%s", w.Code, w.Body)
	}

	if late := steerRequest(s, conv.ID, `{"message":"too late"}`); late.Code != http.StatusConflict {
		t.Fatalf("late steer status = %d body=%s, want 409", late.Code, late.Body)
	}
	if rows := steeringActivities(t, s, conv.ID); len(rows) != 1 {
		t.Fatalf("a rejected steering request wrote a transcript row: %+v", rows)
	}
	if _, _, err := s.queueConversationSteering(busyKey, "after stop"); err == nil {
		t.Fatal("steering was still accepted after the stop closed the run")
	}
	cancel(agent.AbortChatTurnFinished)
	s.releaseConversationRun(busyKey)
}

// TestConversationSteeringCloseHandsBackLeftovers documents the atomic
// close-and-drain contract the finalizer relies on: closing returns only what the
// final actor never saw, exactly once.
func TestConversationSteeringCloseHandsBackLeftovers(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-9": func(error) {}}}
	busyKey := "conv-9"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused on a live run")
	}
	queueReady(t, s, busyKey, "one")
	queueReady(t, s, busyKey, "two")
	if batch := s.drainConversationSteering(busyKey, "alpha"); strings.Join(batch, ",") != "one,two" {
		t.Fatalf("batch drain = %v, want both messages in one batch", batch)
	}
	if batch := s.drainConversationSteering(busyKey, "alpha"); len(batch) != 0 {
		t.Fatalf("a participant received old guidance twice: %v", batch)
	}
	if batch := s.drainConversationSteering(busyKey, "beta"); strings.Join(batch, ",") != "one,two" {
		t.Fatalf("a later participant missed guidance: %v", batch)
	}
	if pending := s.closeConversationSteering(context.Background(), busyKey, "adjudicator"); strings.Join(pending, ",") != "one,two" {
		t.Fatalf("close did not hand back the adjudicator's unseen guidance: %v", pending)
	}
	if pending := s.closeConversationSteering(context.Background(), busyKey, "adjudicator"); len(pending) != 0 {
		t.Fatalf("close is not idempotent: %v", pending)
	}
	if _, _, err := s.queueConversationSteering(busyKey, "after close"); err == nil {
		t.Fatal("a closed run accepted steering")
	}

	// A run that cannot deliver closes WITHOUT a participant: the items stay
	// unmarked so the finalizer reports them instead of claiming delivery.
	failedKey := "conv-failed"
	s.chatCancel[failedKey] = func(error) {}
	s.chatSteer[failedKey] = &conversationSteeringRun{}
	if !s.armConversationSteering(failedKey) {
		t.Fatal("arm refused")
	}
	queueReady(t, s, failedKey, "undelivered")
	if pending := s.closeConversationSteering(context.Background(), failedKey); len(pending) != 0 {
		t.Fatalf("close without a participant must not claim delivery: %v", pending)
	}
	if reported := s.stopConversationSteering(failedKey); strings.Join(reported, ",") != "undelivered" {
		t.Fatalf("undelivered guidance was not reportable after a failed close: %v", reported)
	}
}

// TestJointTurnForwardsSteeringToAdjudicator covers H3: guidance accepted while a
// non-primary participant is running reaches the specialist AND the adjudicator,
// and no participant is handed the same guidance twice.
func TestJointTurnForwardsSteeringToAdjudicator(t *testing.T) {
	s, _ := newRetestServer(t)
	for _, key := range []string{"alpha", "beta"} {
		mustTestAgent(t, s, key, strings.ToUpper(key[:1])+key[1:]+" Agent")
	}
	conv := newJointConversation(t, s, "alpha", "beta")
	busyKey := s.convBusyKey(conv.ID)
	_, cancel := s.conversationRunContext(conv.ID, busyKey)
	t.Cleanup(func() {
		cancel(agent.AbortChatTurnFinished)
		s.chatMu.Lock()
		delete(s.chatCancel, busyKey)
		delete(s.chatSteer, busyKey)
		s.chatMu.Unlock()
	})
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused on a live joint run")
	}
	drains := agent.WithChatSteeringDrains(t.Context(), func(participant string) func() []string {
		return func() []string { return s.drainConversationSteering(busyKey, participant) }
	})

	const marker = "STEER-MID-TURN"
	var mu sync.Mutex
	deliveredTo := map[string]int{}
	var calls []multiAgentCall
	queued := false
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, call)
		// A delivery shows up as the newest user message being the injected block.
		// Delivered either live (hook block) or ahead of the participant's first
		// call (phase prompt section).
		newest := lastUserText(req)
		if strings.Contains(newest, marker) && (strings.Contains(newest, "[Live user steering]") || strings.Contains(newest, "── Live user steering ──")) {
			deliveredTo[requestIdentity(req)]++
		}
		// Steer while the specialist is mid-review: the old code consumed this in
		// beta and the adjudicator never saw it.
		if call.phase == "review" && call.key == "beta" && !queued {
			queued = true
			queueReady(t, s, busyKey, marker)
		}
		return textReply("EVIDENCE-FROM-" + call.key + "-" + call.phase)
	}})

	if err := s.runMultiAgentTurn(drains, conv, "Assess", func(db.Activity) {}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if deliveredTo["beta"] != 1 {
		t.Fatalf("specialist received steering %d times, want once: %v", deliveredTo["beta"], deliveredTo)
	}
	if deliveredTo["alpha"] != 1 {
		t.Fatalf("adjudicator received steering %d times, want once: %v", deliveredTo["alpha"], deliveredTo)
	}
	adjudications := 0
	for _, c := range calls {
		if c.phase == "adjudication" {
			adjudications++
		}
	}
	if adjudications != 1 {
		t.Fatalf("adjudication ran %d times, want exactly 1 (no extra finalization turn)", adjudications)
	}
	if _, _, err := s.queueConversationSteering(busyKey, "after the turn"); err == nil {
		t.Fatal("the joint turn left its steerable window open")
	}
}

// TestSteerRouteRejectsUnauthenticatedAndAPIKeyCallers keeps the route behind the
// same auth as every other conversation endpoint.
func TestSteerRouteRejectsUnauthenticatedAndAPIKeyCallers(t *testing.T) {
	s := keyTestServer(t)
	h := s.Handler()
	conv, err := s.m.pg.CreateConversation("auto", "steer auth", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	path := fmt.Sprintf("/api/conversations/%d/steer", conv.ID)
	if w := keyRequest(t, h, http.MethodPost, path, "", `{"message":"hi"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated steer = %d %s, want 401", w.Code, w.Body)
	}
	jwtToken, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	keyResponse := keyRequest(t, h, http.MethodPost, "/api/api-keys", jwtToken, `{"scopes":["tasks:read","tasks:write"]}`)
	var key struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(keyResponse.Body.Bytes(), &key); err != nil || key.Key == "" {
		t.Fatalf("api key: %s", keyResponse.Body.String())
	}
	if w := keyRequest(t, h, http.MethodPost, path, key.Key, `{"message":"hi"}`); w.Code != http.StatusForbidden {
		t.Fatalf("API-key steer = %d %s, want 403", w.Code, w.Body)
	}
	if w := keyRequest(t, h, http.MethodPost, path, jwtToken, `{"message":"hi"}`); w.Code != http.StatusConflict {
		t.Fatalf("idle steer as operator = %d %s, want 409", w.Code, w.Body)
	}
}

// TestJointPromptsCarryAcceptedSteering covers the blind-first-call gap: guidance
// accepted before a later participant starts must already be in its phase prompt,
// so that participant does not answer blind and then answer again steered.
func TestJointPromptsCarryAcceptedSteering(t *testing.T) {
	s, _ := newRetestServer(t)
	for _, key := range []string{"alpha", "beta"} {
		mustTestAgent(t, s, key, strings.ToUpper(key[:1])+key[1:]+" Agent")
	}
	conv := newJointConversation(t, s, "alpha", "beta")
	busyKey := s.convBusyKey(conv.ID)
	_, cancel := s.conversationRunContext(conv.ID, busyKey)
	t.Cleanup(func() {
		cancel(agent.AbortChatTurnFinished)
		s.chatMu.Lock()
		delete(s.chatCancel, busyKey)
		delete(s.chatSteer, busyKey)
		s.chatMu.Unlock()
	})
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused on a live joint run")
	}
	ctx := agent.WithChatSteeringDrains(t.Context(), func(participant string) func() []string {
		return func() []string { return s.drainConversationSteering(busyKey, participant) }
	})

	const marker = "STEER-BEFORE-BETA"
	queued := false
	type call struct {
		key    string
		phase  string
		prompt string
	}
	var calls []call
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		c := classifyCall(t, req)
		calls = append(calls, call{key: c.key, phase: c.phase, prompt: c.prompt})
		if c.phase == "evidence" && c.key == "alpha" && !queued {
			queued = true
			queueReady(t, s, busyKey, marker)
		}
		return textReply("EVIDENCE-FROM-" + c.key + "-" + c.phase)
	}})

	if err := s.runMultiAgentTurn(ctx, conv, "Assess", func(db.Activity) {}); err != nil {
		t.Fatal(err)
	}
	betaEvidence := 0
	for _, c := range calls {
		if c.phase == "evidence" && c.key == "beta" {
			betaEvidence++
			if !strings.Contains(c.prompt, marker) {
				t.Fatalf("beta's first evidence call ran blind to accepted steering: %s", c.prompt)
			}
			if !strings.Contains(c.prompt, "── Live user steering ──") {
				t.Fatalf("steering section missing from beta's evidence prompt: %s", c.prompt)
			}
		}
	}
	if betaEvidence != 1 {
		t.Fatalf("beta evidence calls = %d, want 1 (no blind call followed by a steered retry)", betaEvidence)
	}
	for _, c := range calls {
		if c.key == "alpha" && c.phase != "evidence" && strings.Contains(c.prompt, marker) {
			t.Fatalf("alpha received already-delivered guidance again in %s: %s", c.phase, c.prompt)
		}
	}
}

// TestEarlyStopLatchesBeforeTurnStarts covers the early-stop race: the state is
// created with the run context, so a stop that beats the goroutine leaves a
// closed latch the turn cannot re-arm, and no model call or ghost row follows.
func TestEarlyStopLatchesBeforeTurnStarts(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "early stop", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("admission not granted")
	}
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)

	calls := 0
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		calls++
		return textReply("should not run")
	}})

	// Stop lands before the turn goroutine arms anything.
	if w := stopConversation(s, conv.ID); w.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", w.Code, w.Body)
	}
	s.runConversationTurn(runCtx, cancel, conv, "hello", busyKey)

	if calls != 0 {
		t.Fatalf("a stopped run still called the model %d time(s)", calls)
	}
	if _, _, err := s.queueConversationSteering(busyKey, "too late"); err == nil {
		t.Fatal("steering accepted on an already stopped run")
	}
	if rows := steeringActivities(t, s, conv.ID); len(rows) != 0 {
		t.Fatalf("stopped run wrote transcript rows: %+v", rows)
	}
	s.chatMu.Lock()
	busy, steer, cancelFn := s.chatBusy[busyKey], s.chatSteer[busyKey], s.chatCancel[busyKey]
	s.chatMu.Unlock()
	if busy || steer != nil || cancelFn != nil {
		t.Fatalf("stopped run left state behind: busy=%v steer=%v cancel=%v", busy, steer != nil, cancelFn != nil)
	}
}

// TestSteeringBoundedByPendingDepth covers the queue semantics: the bound is the
// guidance still owed, not every message the turn has ever accepted.
func TestSteeringBoundedByPendingDepth(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	for i := 0; i < maxConversationSteeringQueue; i++ {
		queueReady(t, s, busyKey, "msg")
	}
	if _, _, err := s.queueConversationSteering(busyKey, "overflow"); err == nil {
		t.Fatal("9th pending message was accepted")
	}
	if batch := s.drainConversationSteering(busyKey, "alpha"); len(batch) != maxConversationSteeringQueue {
		t.Fatalf("batch = %d, want %d", len(batch), maxConversationSteeringQueue)
	}
	queued := queueReady(t, s, busyKey, "after delivery")
	if queued != 1 {
		t.Fatalf("queued = %d, want 1 (pending), not the turn's history", queued)
	}
	// With a joint roster, guidance the other participant still owes counts.
	s.drainConversationSteering(busyKey, "alpha") // clear the single-agent item
	s.setSteeringParticipants(busyKey, []string{"alpha", "beta"})
	for i := 0; i < 3; i++ {
		queueReady(t, s, busyKey, "joint")
	}
	s.drainConversationSteering(busyKey, "alpha")
	if queued := queueReady(t, s, busyKey, "one more"); queued != 4 {
		t.Fatalf("queued = %d, want 4 (3 still owed to beta + the new one)", queued)
	}
}

// TestReleaseQueuedRunClearsSteering keeps the retest queue's abort cleanup honest.
func TestReleaseQueuedRunClearsSteering(t *testing.T) {
	s := &Server{
		chatBusy:   map[string]bool{"conv-7": true},
		chatCancel: map[string]context.CancelCauseFunc{"conv-7": func(error) {}},
		chatSteer:  map[string]*conversationSteeringRun{"conv-7": {armed: true}},
	}
	s.releaseQueuedRun("conv-7")
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	if s.chatBusy["conv-7"] || s.chatCancel["conv-7"] != nil || s.chatSteer["conv-7"] != nil {
		t.Fatal("releaseQueuedRun left run state behind")
	}
}

// TestSteerPayloadValidation covers the handler's bounds and not-found behaviour.
func TestSteerPayloadValidation(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "steer validation", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })

	if w := steerRequest(s, conv.ID, `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("empty message = %d, want 400", w.Code)
	}
	long := strings.Repeat("x", maxConversationSteeringRunes+1)
	if w := steerRequest(s, conv.ID, fmt.Sprintf(`{"message":%q}`, long)); w.Code != http.StatusBadRequest {
		t.Fatalf("over-long message = %d, want 400", w.Code)
	}
	huge := fmt.Sprintf(`{"message":%q}`, strings.Repeat("y", 70<<10))
	if w := steerRequest(s, conv.ID, huge); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413", w.Code)
	}
	if w := steerRequest(s, 1<<40, `{"message":"hi"}`); w.Code != http.StatusNotFound {
		t.Fatalf("missing conversation = %d, want 404", w.Code)
	}
	// The rejection reason is localized for a zh client, not a bare English string.
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"message":"hi"}`))
	r.SetPathValue("id", strconv.FormatInt(conv.ID, 10))
	zh := langRecorder{ResponseRecorder: httptest.NewRecorder(), lang: locale.Zh}
	s.pgSteerConversation(zh, r)
	if zh.Code != http.StatusConflict {
		t.Fatalf("idle zh steer = %d, want 409", zh.Code)
	}
	if !strings.Contains(zh.Body.String(), "此對話目前沒有在執行") {
		t.Fatalf("zh rejection is not localized: %s", zh.Body.String())
	}
}

// langRecorder lets a handler test answer in a chosen locale.
type langRecorder struct {
	*httptest.ResponseRecorder
	lang locale.Lang
}

func (l langRecorder) Language() locale.Lang { return l.lang }

// TestRunDeliversSteeringAndNeverLeaksItIntoTheNextTurn is the end-to-end H1/H2
// regression: a steerable run delivers the accepted guidance, the steering row
// lands after the initiating user turn, and a later turn on the same conversation
// never receives stale guidance.
func TestRunDeliversSteeringAndNeverLeaksItIntoTheNextTurn(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "steering e2e", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)

	started := make(chan struct{})
	gate := make(chan struct{})
	var mu sync.Mutex
	var delivered, laterTurn []string
	calls := 0
	s.chatAgent = agent.NewChatAgent(retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		mu.Lock()
		calls++
		call := calls
		mu.Unlock()
		if call == 1 {
			close(started)
			<-gate
			return textReply("first answer")
		}
		newest := lastUserText(req)
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(strings.Join(userTexts(req), "\n"), "second turn") {
			laterTurn = append(laterTurn, newest)
			return textReply("second answer")
		}
		delivered = append(delivered, newest)
		return textReply("first follow-up")
	}}, "test", s.m.dir, nil, 10000)
	s.chatAgent.SetNonStreaming(func() bool { return true })

	if rec := sendConversation(t, s, conv.ID, "first turn"); rec.Code != http.StatusAccepted {
		t.Fatalf("send = %d %s", rec.Code, rec.Body.String())
	}
	<-started
	if w := steerRequest(s, conv.ID, `{"message":"STEER-ONE"}`); w.Code != http.StatusAccepted {
		t.Fatalf("steer = %d %s", w.Code, w.Body.String())
	}
	close(gate)
	waitRetestIdle(t, s)

	mu.Lock()
	got := strings.Join(delivered, "\n")
	mu.Unlock()
	if !strings.Contains(got, "STEER-ONE") {
		t.Fatalf("accepted guidance was never delivered: %q", got)
	}
	rows := steeringActivities(t, s, conv.ID)
	var userIdx, steerIdx int64
	for _, row := range rows {
		if row.Kind == "user" && strings.HasPrefix(row.Summary, "first turn") {
			userIdx = row.ID
		}
		if row.Kind == "user" && strings.HasPrefix(row.Summary, "Steering: ") {
			steerIdx = row.ID
		}
	}
	if userIdx == 0 || steerIdx == 0 || steerIdx < userIdx {
		t.Fatalf("steering row was not persisted after the initiating message: %+v", rows)
	}
	if _, _, err := s.queueConversationSteering(busyKey, "after the turn"); err == nil {
		t.Fatal("the finished run stayed steerable")
	}

	if rec := sendConversation(t, s, conv.ID, "second turn"); rec.Code != http.StatusAccepted {
		t.Fatalf("second send = %d %s", rec.Code, rec.Body.String())
	}
	waitRetestIdle(t, s)
	mu.Lock()
	defer mu.Unlock()
	for _, text := range laterTurn {
		if strings.Contains(text, "STEER-ONE") {
			t.Fatalf("guidance leaked into a later turn: %q", text)
		}
	}
}

// TestJointRosterNarrowingPrunesQueueDepth covers R2: once a specialist has
// finished, guidance accepted afterwards is owed only to the active participants,
// so phase-3 queue depth cannot fill up with messages nobody is waiting for.
func TestJointRosterNarrowingPrunesQueueDepth(t *testing.T) {
	s := &Server{ctx: context.Background(), chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha", "beta"})
	for i := 0; i < maxConversationSteeringQueue; i++ {
		queueReady(t, s, busyKey, "msg")
	}
	if batch := s.drainConversationSteering(busyKey, "alpha"); len(batch) != maxConversationSteeringQueue {
		t.Fatalf("alpha batch = %d", len(batch))
	}
	// Beta never ran again: with the old fixed roster these stayed pending forever.
	if _, _, err := s.queueConversationSteering(busyKey, "overflow"); err == nil {
		t.Fatal("full fixed roster should still block before narrowing")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	queued, _, err := s.queueConversationSteering(busyKey, "after phase 2")
	if err != nil {
		t.Fatalf("narrowed roster still rejected guidance: %v", err)
	}
	if queued != 1 {
		t.Fatalf("queued = %d, want 1 pending for the active adjudicator", queued)
	}
}

// TestSteeringInvisibleUntilPersisted covers R7: guidance must not reach a tool
// hook before its transcript row exists.
func TestSteeringInvisibleUntilPersisted(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	_, ticket, err := s.queueConversationSteering(busyKey, "not yet persisted")
	if err != nil {
		t.Fatal(err)
	}
	if batch := s.drainConversationSteering(busyKey, "alpha"); len(batch) != 0 {
		t.Fatalf("unpersisted guidance reached the hooks: %v", batch)
	}
	if !s.readyConversationSteering(busyKey, ticket) {
		t.Fatal("ready refused")
	}
	if batch := s.drainConversationSteering(busyKey, "alpha"); strings.Join(batch, ",") != "not yet persisted" {
		t.Fatalf("published guidance was not delivered: %v", batch)
	}
	// A failed persist drops the item instead of leaving phantom guidance.
	_, dropped, err := s.queueConversationSteering(busyKey, "persist failed")
	if err != nil {
		t.Fatal(err)
	}
	s.dropConversationSteering(busyKey, dropped)
	s.readyConversationSteering(busyKey, dropped)
	if batch := s.drainConversationSteering(busyKey, "alpha"); len(batch) != 0 {
		t.Fatalf("dropped guidance was still delivered: %v", batch)
	}
}

// TestRequeueRestoresGuidanceAfterFailedCall covers F2: requeue is id-based, keeps
// duplicate texts, restores acceptance order, and leaves the items reportable as
// undelivered because no participant ever acted on them.
func TestRequeueRestoresGuidanceAfterFailedCall(t *testing.T) {
	s := &Server{ctx: context.Background(), chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	queueReady(t, s, busyKey, "dup")
	queueReady(t, s, busyKey, "dup")
	queueReady(t, s, busyKey, "third")
	texts, ids := s.drainConversationSteeringIDs(busyKey, "alpha")
	if strings.Join(texts, ",") != "dup,dup,third" || len(ids) != 3 {
		t.Fatalf("drain = %v ids=%v", texts, ids)
	}
	// The call failed with the items out of order: they must come back sorted.
	s.requeueConversationSteering(busyKey, "alpha", []int64{ids[2], ids[0], ids[1]})
	again, againIDs := s.drainConversationSteeringIDs(busyKey, "alpha")
	if strings.Join(again, ",") != "dup,dup,third" {
		t.Fatalf("requeued guidance lost duplicates or order: %v", again)
	}
	if len(againIDs) != 3 || againIDs[0] != ids[0] || againIDs[2] != ids[2] {
		t.Fatalf("requeued ids = %v, want %v", againIDs, ids)
	}
	// Requeued but never delivered: the finalizer must report all three.
	s.requeueConversationSteering(busyKey, "alpha", againIDs)
	if reported := s.stopConversationSteering(busyKey); len(reported) != 3 {
		t.Fatalf("undelivered reporting lost requeued guidance: %v", reported)
	}
}

// streamingTurnProvider drives the streaming path; stream renders one request.
type streamingTurnProvider struct {
	stream func(req llm.CompletionRequest, yield func(llm.StreamEvent, error) bool)
}

func (p *streamingTurnProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) { p.stream(req, yield) }
}

func (p *streamingTurnProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("this test streams")
}

func streamedText(yield func(llm.StreamEvent, error) bool, text string) {
	yield(llm.StreamEvent{Type: llm.SETextDelta, Text: text}, nil)
	yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
	yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
}

// TestJointRequeuesSteeringAfterStreamingToolError is the real F2/R3 integration
// case: a streaming phase-2 call drains accepted guidance through PreToolUse (not
// through the pre-call prompt) and then fails, so the adjudicator must still get
// it through the re-queue path.
func TestJointRequeuesSteeringAfterStreamingToolError(t *testing.T) {
	s, _ := newRetestServer(t)
	for _, key := range []string{"alpha", "beta"} {
		mustTestAgent(t, s, key, strings.ToUpper(key[:1])+key[1:]+" Agent")
	}
	conv := newJointConversation(t, s, "alpha", "beta")
	busyKey := s.convBusyKey(conv.ID)
	_, cancel := s.conversationRunContext(conv.ID, busyKey)
	t.Cleanup(func() {
		cancel(agent.AbortChatTurnFinished)
		s.chatMu.Lock()
		delete(s.chatCancel, busyKey)
		delete(s.chatSteer, busyKey)
		s.chatMu.Unlock()
	})
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}

	const marker = "STEER-MID-STREAM"
	drainedByHook := func() bool {
		s.chatMu.Lock()
		defer s.chatMu.Unlock()
		run := s.chatSteer[busyKey]
		if run == nil {
			return false
		}
		for _, item := range run.history {
			if item.text == marker && item.seen["alpha"] {
				return true
			}
		}
		return false
	}
	queued := false
	var adjudicationPrompt string
	s.chatAgent = agent.NewChatAgent(&streamingTurnProvider{stream: func(req llm.CompletionRequest, yield func(llm.StreamEvent, error) bool) {
		call := classifyCall(t, req)
		if call.phase == "review" && call.key == "alpha" && !queued {
			queued = true
			// Queued AFTER the pre-call prompt drain, so only the live PreToolUse
			// drain can consume it before the stream dies.
			queueReady(t, s, busyKey, marker)
			yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s1", ToolName: "Bash"}, nil)
			yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo blocked"}`}, nil)
			// Starting a second tool finalizes s1 and dispatches it.
			yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s2", ToolName: "Bash"}, nil)
			yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo also blocked"}`}, nil)
			// Tools run in their own goroutines: wait until the hook actually drained
			// the steering, then die — exactly the streaming failure the review names.
			deadline := time.Now().Add(2 * time.Second)
			for !drainedByHook() && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if !drainedByHook() {
				t.Error("PreToolUse never drained the steering")
			}
			yield(llm.StreamEvent{}, errors.New("stream failed"))
			return
		}
		if call.phase == "adjudication" {
			adjudicationPrompt = call.prompt
		}
		streamedText(yield, "EVIDENCE-FROM-"+call.key+"-"+call.phase)
	}}, "test", s.m.dir, nil, 10000)

	if err := s.runMultiAgentTurn(t.Context(), conv, "Assess", func(db.Activity) {}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(adjudicationPrompt, marker) {
		t.Fatalf("adjudication lost guidance drained mid-stream by a failed call: %s", adjudicationPrompt)
	}
}

// TestStoppedWindowMarksRetestStopped covers R5: a stop that lands between the
// steering latch and the cancel call must seal the retest as stopped, not failed.
func TestStoppedWindowMarksRetestStopped(t *testing.T) {
	s, fid := newRetestServer(t)
	retest, conv, created, err := s.m.pg.CreateFindingRetest(t.Context(), fid, "r5")
	if err != nil || !created {
		t.Fatalf("create retest: err=%v created=%v", err, created)
	}
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return textReply("should not run")
	}})
	busyKey := s.convBusyKey(conv.ID)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("admission not granted")
	}
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)
	// Simulate the stop window: steering is latched closed while ctx is still live.
	s.stopConversationSteering(busyKey)
	s.runConversationTurn(runCtx, cancel, conv, "initial", busyKey)

	done, err := s.m.pg.FindingRetestByID(retest.ID)
	if err != nil || done == nil {
		t.Fatalf("retest read: %v", err)
	}
	if done.Status != "stopped" {
		t.Fatalf("retest status = %q (reason %q), want stopped (not failed)", done.Status, done.Error)
	}
}

// TestUndeliveredSteeringNotice covers R7's UI surfacing: guidance accepted but
// never delivered leaves a localized transcript notice, not just a log line.
func TestUndeliveredSteeringNotice(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "undelivered notice", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("admission not granted")
	}
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	// Persisted and accepted, but this run cannot deliver it (no usable LLM).
	queueReady(t, s, busyKey, "never delivered")
	s.runConversationTurn(runCtx, cancel, conv, "hello", busyKey)

	rows := steeringActivities(t, s, conv.ID)
	notice := ""
	for _, row := range rows {
		if strings.Contains(row.Summary, "could not be delivered") {
			notice = row.Summary
		}
	}
	if notice != "1 steering message(s) could not be delivered because the run ended first." {
		t.Fatalf("undelivered guidance was not surfaced in the transcript: %+v", rows)
	}
}

// TestStopKeepsStateForDeferNotice covers F1: a manual stop with a live run must
// not delete the steering state — the turn's own defer drains it, reports the
// undelivered guidance in the transcript, and cleans up.
func TestStopKeepsStateForDeferNotice(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "stop notice", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("admission not granted")
	}
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	if w := steerRequest(s, conv.ID, `{"message":"never delivered"}`); w.Code != http.StatusAccepted {
		t.Fatalf("steer = %d %s", w.Code, w.Body)
	}
	w := stopConversation(s, conv.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", w.Code, w.Body)
	}
	var stop struct {
		Status      string `json:"status"`
		Undelivered int    `json:"undelivered"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &stop); err != nil || stop.Undelivered != 1 {
		t.Fatalf("stop response = %s (err=%v), want undelivered=1", w.Body, err)
	}
	s.chatMu.Lock()
	run := s.chatSteer[busyKey]
	s.chatMu.Unlock()
	if run == nil || !run.closed {
		t.Fatalf("a live stop dropped the steering state instead of latching it: %+v", run)
	}

	s.runConversationTurn(runCtx, cancel, conv, "hello", busyKey)

	rows := steeringActivities(t, s, conv.ID)
	var steeringID, noticeID int64
	for _, row := range rows {
		if strings.HasPrefix(row.Summary, "Steering: ") {
			steeringID = row.ID
		}
		if strings.Contains(row.Summary, "could not be delivered") {
			noticeID = row.ID
		}
	}
	if noticeID == 0 {
		t.Fatalf("no undelivered notice in the transcript: %+v", rows)
	}
	if steeringID == 0 || steeringID > noticeID {
		t.Fatalf("notice must follow its steering row: steering=%d notice=%d", steeringID, noticeID)
	}
	s.chatMu.Lock()
	_, still := s.chatSteer[busyKey]
	s.chatMu.Unlock()
	if still {
		t.Fatal("the run's defer did not clean up the steering state")
	}
}

// TestCloseWaitsForInflightPersist covers F3: an item admitted before the close
// must be sealed and delivered even though its transcript row was still in flight.
func TestCloseWaitsForInflightPersist(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	_, ticket, err := s.queueConversationSteering(busyKey, "in flight")
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan []string, 1)
	go func() { closed <- s.closeConversationSteering(context.Background(), busyKey, "alpha") }()
	select {
	case got := <-closed:
		t.Fatalf("close returned before the row was persisted: %v", got)
	case <-time.After(50 * time.Millisecond):
	}
	if !s.readyConversationSteering(busyKey, ticket) {
		t.Fatal("ready refused")
	}
	select {
	case got := <-closed:
		if strings.Join(got, ",") != "in flight" {
			t.Fatalf("close lost the admitted item: %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("close did not resume after the persist finished")
	}
}

// TestStopDropsUnpersistedWithoutPhantomNotice covers F3: a row that fails to
// persist is not reported as undelivered guidance.
func TestStopDropsUnpersistedWithoutPhantomNotice(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	_, ticket, err := s.queueConversationSteering(busyKey, "persist failed")
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan []string, 1)
	go func() { stopped <- s.stopConversationSteering(busyKey) }()
	select {
	case got := <-stopped:
		t.Fatalf("stop returned before the persist resolved: %v", got)
	case <-time.After(50 * time.Millisecond):
	}
	s.dropConversationSteering(busyKey, ticket)
	select {
	case got := <-stopped:
		if len(got) != 0 {
			t.Fatalf("a failed persist produced a phantom undelivered notice: %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not resume after the persist failed")
	}
}

// TestStopWaitsForInflightPersistThenReports covers the stop half of F3.
func TestStopWaitsForInflightPersistThenReports(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	_, ticket, err := s.queueConversationSteering(busyKey, "late row")
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan []string, 1)
	go func() { stopped <- s.stopConversationSteering(busyKey) }()
	select {
	case got := <-stopped:
		t.Fatalf("stop returned before the row was persisted: %v", got)
	case <-time.After(50 * time.Millisecond):
	}
	if !s.readyConversationSteering(busyKey, ticket) {
		t.Fatal("ready refused")
	}
	select {
	case got := <-stopped:
		if strings.Join(got, ",") != "late row" {
			t.Fatalf("stop did not report the late-persisted guidance: %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stop did not resume after the persist finished")
	}
}

// TestSingleAgentStreamingFailureReportsUndelivered covers the single-agent half of
// F2: guidance drained mid-stream by a failing call is handed back and reported as
// undelivered instead of disappearing.
func TestSingleAgentStreamingFailureReportsUndelivered(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "single agent failure", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("admission not granted")
	}
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	const marker = "STEER-SINGLE-STREAM"
	drainedByHook := func() bool {
		s.chatMu.Lock()
		defer s.chatMu.Unlock()
		run := s.chatSteer[busyKey]
		if run == nil {
			return false
		}
		for _, item := range run.history {
			if item.text == marker && item.seen["auto"] {
				return true
			}
		}
		return false
	}
	s.chatAgent = agent.NewChatAgent(&streamingTurnProvider{stream: func(_ llm.CompletionRequest, yield func(llm.StreamEvent, error) bool) {
		queueReady(t, s, busyKey, marker)
		yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s1", ToolName: "Bash"}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo blocked"}`}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s2", ToolName: "Bash"}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo also blocked"}`}, nil)
		waitForDrain(t, drainedByHook)
		yield(llm.StreamEvent{}, errors.New("stream failed"))
	}}, "test", s.m.dir, nil, 10000)

	s.runConversationTurn(runCtx, cancel, conv, "hello", busyKey)

	rows := steeringActivities(t, s, conv.ID)
	found := false
	for _, row := range rows {
		if strings.Contains(row.Summary, "could not be delivered") {
			found = true
		}
	}
	if !found {
		t.Fatalf("failed single-agent call lost its drained guidance without a notice: %+v", rows)
	}
}

// TestClosedRunDrainReturnsNothing covers M1: once the window is latched, a drain
// must consume nothing so the finalizer still reports the guidance.
func TestClosedRunDrainReturnsNothing(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	queueReady(t, s, busyKey, "report me")
	s.chatMu.Lock()
	undelivered := s.latchStopLocked(busyKey)
	s.chatMu.Unlock()
	if undelivered != 1 {
		t.Fatalf("latch reported %d undelivered, want 1", undelivered)
	}
	if batch := s.drainConversationSteering(busyKey, "alpha"); len(batch) != 0 {
		t.Fatalf("a closed run handed out guidance: %v", batch)
	}
	if reported := s.stopConversationSteering(busyKey); strings.Join(reported, ",") != "report me" {
		t.Fatalf("finalizer lost the undelivered guidance: %v", reported)
	}
}

// TestStopDuringInflightWaitLeavesItemReportable covers M1: a Stop that lands while
// a seal is waiting for an in-flight persist must not let that seal consume the item.
func TestStopDuringInflightWaitLeavesItemReportable(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	_, ticket, err := s.queueConversationSteering(busyKey, "late row")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sealed := make(chan []string, 1)
	go func() { sealed <- s.closeConversationSteering(ctx, busyKey, "alpha") }()
	select {
	case got := <-sealed:
		t.Fatalf("seal returned before the row was persisted: %v", got)
	case <-time.After(50 * time.Millisecond):
	}
	// The user clicks Stop while the persist is still in flight.
	s.chatMu.Lock()
	s.latchStopLocked(busyKey)
	s.chatMu.Unlock()
	cancel()
	if !s.readyConversationSteering(busyKey, ticket) {
		t.Fatal("ready refused while the run was still latched")
	}
	select {
	case got := <-sealed:
		if len(got) != 0 {
			t.Fatalf("a stopped seal consumed guidance: %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("seal did not resume after the persist finished")
	}
	if reported := s.stopConversationSteering(busyKey); strings.Join(reported, ",") != "late row" {
		t.Fatalf("stopped-in-wait guidance was not reportable: %v", reported)
	}
}

// TestOrphanedDrainRefusedAfterCall covers M2: once a call is fenced, a late drain
// (an orphaned streaming tool goroutine) must not consume guidance.
func TestOrphanedDrainRefusedAfterCall(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	queueReady(t, s, busyKey, "survive the fence")
	tracker := &steeringTurnTracker{}
	tracker.begin()
	if uncommitted := tracker.closeAndTake(); len(uncommitted) != 0 {
		t.Fatalf("nothing was drained, yet ids were handed back: %v", uncommitted)
	}
	if batch := s.trackedDrain(busyKey, "alpha", tracker); len(batch) != 0 {
		t.Fatalf("a fenced tracker drained guidance: %v", batch)
	}
	if reported := s.stopConversationSteering(busyKey); strings.Join(reported, ",") != "survive the fence" {
		t.Fatalf("fenced guidance was not left for the finalizer: %v", reported)
	}
}

// TestPersistTimeoutThenNewTurnIsolated covers M3: a late persist from a finalized
// turn must not adopt, drop or decrement the next turn's item with the same id.
func TestPersistTimeoutThenNewTurnIsolated(t *testing.T) {
	oldWait := steeringPersistWait
	steeringPersistWait = 20 * time.Millisecond
	t.Cleanup(func() { steeringPersistWait = oldWait })

	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	_, stale, err := s.queueConversationSteering(busyKey, "turn one row")
	if err != nil {
		t.Fatal(err)
	}
	if reported := s.stopConversationSteering(busyKey); len(reported) != 0 {
		t.Fatalf("an unpersisted row must not be reported: %v", reported)
	}
	if s.readyConversationSteering(busyKey, stale) {
		t.Fatal("a stale ticket was accepted after its run finalized")
	}

	// Turn two reuses the key and gets id 1 of its own.
	s.chatSteer[busyKey] = &conversationSteeringRun{}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused for turn two")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	_, current, err := s.queueConversationSteering(busyKey, "turn two row")
	if err != nil {
		t.Fatal(err)
	}
	// The late callbacks of turn one must not touch turn two's item 1.
	s.dropConversationSteering(busyKey, stale)
	s.readyConversationSteering(busyKey, stale)
	if !s.readyConversationSteering(busyKey, current) {
		t.Fatal("turn two's own ticket was refused")
	}
	if batch := s.drainConversationSteering(busyKey, "alpha"); strings.Join(batch, ",") != "turn two row" {
		t.Fatalf("turn two's guidance was corrupted by turn one: %v", batch)
	}
	s.chatMu.Lock()
	inflight := s.chatSteer[busyKey].inflight
	s.chatMu.Unlock()
	if inflight != 0 {
		t.Fatalf("in-flight counter = %d after ready+stale callbacks, want 0", inflight)
	}
}

// undeliveredNotice returns the transcript's undelivered-notice summary, if any.
func undeliveredNotice(rows []db.Activity) string {
	for _, row := range rows {
		if strings.Contains(row.Summary, "could not be delivered") {
			return row.Summary
		}
	}
	return ""
}

// steeringSeenBy reports whether the hook already delivered text to participant.
func steeringSeenBy(s *Server, busyKey, text, participant string) bool {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil {
		return false
	}
	for _, item := range run.history {
		if item.text == text && item.seen[participant] {
			return true
		}
	}
	return false
}

// waitForDrain blocks until the hook drain has happened (bounded).
func waitForDrain(t *testing.T, seen func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !seen() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !seen() {
		t.Error("steering was never drained by the hook")
	}
}

// TestDirectMentionFailureReportsUndelivered covers M2: a failing direct-mention
// call must hand back the guidance it drained, exactly like a plain single agent.
func TestDirectMentionFailureReportsUndelivered(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "direct mention failure", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("admission not granted")
	}
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)
	runCtx = withDirectAgentKey(runCtx, "auto")
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	const marker = "STEER-DIRECT"
	drainedByHook := func() bool { return steeringSeenBy(s, busyKey, marker, "auto") }
	provider := &streamingTurnProvider{stream: func(_ llm.CompletionRequest, yield func(llm.StreamEvent, error) bool) {
		queueReady(t, s, busyKey, marker)
		yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "d1", ToolName: "Bash"}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo blocked"}`}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "d2", ToolName: "Bash"}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo also blocked"}`}, nil)
		waitForDrain(t, drainedByHook)
		yield(llm.StreamEvent{}, errors.New("stream failed"))
	}}
	s.chatAgent = agent.NewChatAgent(provider, "test", s.m.dir, nil, 10000)

	s.runConversationTurn(runCtx, cancel, conv, "hello", busyKey)

	if undeliveredNotice(steeringActivities(t, s, conv.ID)) == "" {
		t.Fatal("a failed direct-mention call lost its drained guidance")
	}
}

// TestManualStopAfterDrainReportsUndelivered covers M2: guidance drained and then
// cut short by a manual stop is handed back and reported once.
func TestManualStopAfterDrainReportsUndelivered(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "manual stop after drain", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("admission not granted")
	}
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	const marker = "STEER-STOPPED"
	drainedByHook := func() bool { return steeringSeenBy(s, busyKey, marker, "auto") }
	provider := &streamingTurnProvider{stream: func(_ llm.CompletionRequest, yield func(llm.StreamEvent, error) bool) {
		queueReady(t, s, busyKey, marker)
		yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s1", ToolName: "Bash"}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo blocked"}`}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s2", ToolName: "Bash"}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo also blocked"}`}, nil)
		waitForDrain(t, drainedByHook)
		cancel(agent.AbortChatStoppedByUser) // the operator clicks Stop now
		yield(llm.StreamEvent{}, context.Canceled)
	}}
	s.chatAgent = agent.NewChatAgent(provider, "test", s.m.dir, nil, 10000)

	s.runConversationTurn(runCtx, cancel, conv, "hello", busyKey)

	notice := undeliveredNotice(steeringActivities(t, s, conv.ID))
	if notice != "1 steering message(s) could not be delivered because the run ended first." {
		t.Fatalf("stopped guidance was not reported exactly once: %q", notice)
	}
}

// TestAnsweredGuidanceNotFalselyReported covers M2's commit rule: guidance answered
// by one model turn must not be re-delivered or reported when a later turn fails.
func TestAnsweredGuidanceNotFalselyReported(t *testing.T) {
	s, _ := newRetestServer(t)
	conv, err := s.m.pg.CreateConversation("auto", "answered then failed", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("admission not granted")
	}
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	const marker = "STEER-ANSWERED"
	var call int
	provider := &streamingTurnProvider{stream: func(_ llm.CompletionRequest, yield func(llm.StreamEvent, error) bool) {
		call++
		switch call {
		case 1:
			queueReady(t, s, busyKey, marker)
			yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s1", ToolName: "Bash"}, nil)
			yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo blocked"}`}, nil)
			yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s2", ToolName: "Bash"}, nil)
			yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo also blocked"}`}, nil)
			waitForDrain(t, func() bool { return steeringSeenBy(s, busyKey, marker, "auto") })
			yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "tool_use"}, nil)
			yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
		case 2:
			// The injected steering is part of this turn's context: answer it, then
			// keep the turn alive with one more tool call.
			yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "acting on the guidance"}, nil)
			yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "s3", ToolName: "Bash"}, nil)
			yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{"command":"echo ran"}`}, nil)
			yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "tool_use"}, nil)
			yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
		default:
			yield(llm.StreamEvent{}, errors.New("later turn failed"))
		}
	}}
	s.chatAgent = agent.NewChatAgent(provider, "test", s.m.dir, nil, 10000)

	s.runConversationTurn(runCtx, cancel, conv, "hello", busyKey)

	rows := steeringActivities(t, s, conv.ID)
	if notice := undeliveredNotice(rows); notice != "" {
		t.Fatalf("answered guidance was falsely reported undelivered: %q", notice)
	}
	if batch := s.drainConversationSteering(busyKey, "auto"); len(batch) != 0 {
		t.Fatalf("answered guidance stayed queued: %v", batch)
	}
}

// TestJointPrePromptSurvivesFirstCallFailure covers M1: guidance drained into a
// participant's pre-call prompt must survive that call failing and reach the next
// participant instead of being wiped by the first model-call boundary.
func TestJointPrePromptSurvivesFirstCallFailure(t *testing.T) {
	s, _ := newRetestServer(t)
	for _, key := range []string{"alpha", "beta", "gamma"} {
		mustTestAgent(t, s, key, strings.ToUpper(key[:1])+key[1:]+" Agent")
	}
	conv := newJointConversation(t, s, "alpha", "beta", "gamma")
	busyKey := s.convBusyKey(conv.ID)
	_, cancel := s.conversationRunContext(conv.ID, busyKey)
	t.Cleanup(func() {
		cancel(agent.AbortChatTurnFinished)
		s.chatMu.Lock()
		delete(s.chatCancel, busyKey)
		delete(s.chatSteer, busyKey)
		s.chatMu.Unlock()
	})
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	const marker = "STEER-PRE-BETA-FAIL"
	queued := false
	gammaPrompt := ""
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		if call.phase == "evidence" && call.key == "alpha" && !queued {
			queued = true
			queueReady(t, s, busyKey, marker)
			return textReply("EVIDENCE-FROM-alpha-evidence")
		}
		if call.phase == "evidence" && call.key == "beta" {
			// Beta's first model call dies before answering its pre-call prompt, so
			// the guidance it received must be handed back for gamma.
			return llm.Message{}, "", llm.Usage{}, errors.New("first call failed")
		}
		if call.phase == "evidence" && call.key == "gamma" {
			gammaPrompt = call.prompt
		}
		return textReply("EVIDENCE-FROM-" + call.key + "-" + call.phase)
	}})
	if err := s.runMultiAgentTurn(t.Context(), conv, "Assess", func(db.Activity) {}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gammaPrompt, marker) {
		t.Fatalf("pre-call guidance was wiped by beta's failed first model call: %s", gammaPrompt)
	}
}

// TestJointPrePromptReportedAfterStop covers M1 for a manual stop: guidance in the
// participant's pre-call prompt is not answered, so it must stay reportable.
func TestJointPrePromptReportedAfterStop(t *testing.T) {
	s, _ := newRetestServer(t)
	for _, key := range []string{"alpha", "beta"} {
		mustTestAgent(t, s, key, strings.ToUpper(key[:1])+key[1:]+" Agent")
	}
	conv := newJointConversation(t, s, "alpha", "beta")
	busyKey := s.convBusyKey(conv.ID)
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)
	t.Cleanup(func() {
		s.chatMu.Lock()
		delete(s.chatCancel, busyKey)
		delete(s.chatSteer, busyKey)
		s.chatMu.Unlock()
	})
	runCtx, cancelRun := context.WithCancel(runCtx)
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	const marker = "STEER-PRE-BETA-STOP"
	queued := false
	provider := &streamingTurnProvider{stream: func(req llm.CompletionRequest, yield func(llm.StreamEvent, error) bool) {
		call := classifyCall(t, req)
		if call.phase == "evidence" && call.key == "beta" && !queued {
			queued = true
			cancelRun() // the operator stops while beta's first call runs
			yield(llm.StreamEvent{}, context.Canceled)
			return
		}
		if call.phase == "evidence" && call.key == "alpha" && !queued {
			queueReady(t, s, busyKey, marker)
		}
		streamedText(yield, "EVIDENCE-FROM-"+call.key+"-"+call.phase)
	}}
	s.chatAgent = agent.NewChatAgent(provider, "test", s.m.dir, nil, 10000)
	if err := s.runMultiAgentTurn(runCtx, conv, "Assess", func(db.Activity) {}); err == nil {
		t.Fatal("expected the stopped turn to surface an error")
	}
	// Beta received the marker in its pre-call prompt but never answered it: it must
	// still be owed to beta (not silently consumed).
	if steeringSeenBy(s, busyKey, marker, "beta") {
		t.Fatal("pre-call guidance was consumed by a stopped call")
	}
	cancel(agent.AbortChatStoppedByUser)
}

// TestConcurrentDrainAndCloseIsAtomic covers M2: a tracked drain racing closeAndTake
// either completes (and its ids are handed back) or is rejected — never both
// consumed and unrecorded.
func TestConcurrentDrainAndCloseIsAtomic(t *testing.T) {
	for i := 0; i < 200; i++ {
		s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
		busyKey := "conv-1"
		s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
		if !s.armConversationSteering(busyKey) {
			t.Fatal("arm refused")
		}
		s.setSteeringParticipants(busyKey, []string{"alpha"})
		queueReady(t, s, busyKey, "race me")
		tracker := &steeringTurnTracker{}
		start := make(chan struct{})
		var drained []string
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			drained = s.trackedDrain(busyKey, "alpha", tracker)
		}()
		close(start)
		taken := tracker.closeAndTake()
		wg.Wait()
		reported := s.stopConversationSteering(busyKey)
		if len(taken) > 0 {
			// The drain completed first: its id must be in the take, and the store
			// must not report it as undelivered.
			if len(drained) != 1 || len(reported) != 0 {
				t.Fatalf("iter %d: taken=%v drained=%v reported=%v", i, taken, drained, reported)
			}
			continue
		}
		// The fence won: the drain must not have consumed anything, and the item
		// must still be reportable.
		if len(drained) != 0 || strings.Join(reported, ",") != "race me" {
			t.Fatalf("iter %d: guidance consumed without being recorded (drained=%v reported=%v)", i, drained, reported)
		}
	}
}

// TestTrackerCommitsOnlyAnsweredCalls covers M3: only a clean model call commits.
// An aborted turn after a steered, answered model call must not hand the id back.
func TestTrackerCommitsOnlyAnsweredCalls(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	queueReady(t, s, busyKey, "answered")
	tracker := &steeringTurnTracker{}
	tracker.begin()
	if batch := s.trackedDrain(busyKey, "alpha", tracker); len(batch) != 1 {
		t.Fatalf("drain = %v", batch)
	}
	tracker.begin()  // next model call receives the drained guidance
	tracker.commit() // that call answered it
	tracker.end()    // the run then aborts during tool execution
	if taken := tracker.closeAndTake(); len(taken) != 0 {
		t.Fatalf("an answered id was handed back after an abort: %v", taken)
	}
	if reported := s.stopConversationSteering(busyKey); len(reported) != 0 {
		t.Fatalf("answered guidance was falsely reported undelivered: %v", reported)
	}
}
