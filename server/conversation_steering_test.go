package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/locale"
)

// queueReady accepts one steering message and publishes it, mirroring the handler's
// successful persist path (invisible until its transcript row exists).
func queueReady(t *testing.T, s *Server, busyKey, msg string) int {
	t.Helper()
	queued, id, err := s.queueConversationSteering(busyKey, msg)
	if err != nil {
		t.Fatalf("queue steering: %v", err)
	}
	s.readyConversationSteering(busyKey, id)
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
	if pending := s.closeConversationSteering(busyKey, "adjudicator"); strings.Join(pending, ",") != "one,two" {
		t.Fatalf("close did not hand back the adjudicator's unseen guidance: %v", pending)
	}
	if pending := s.closeConversationSteering(busyKey, "adjudicator"); len(pending) != 0 {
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
	if pending := s.closeConversationSteering(failedKey); len(pending) != 0 {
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
	_, id, err := s.queueConversationSteering(busyKey, "not yet persisted")
	if err != nil {
		t.Fatal(err)
	}
	if batch := s.drainConversationSteering(busyKey, "alpha"); len(batch) != 0 {
		t.Fatalf("unpersisted guidance reached the hooks: %v", batch)
	}
	s.readyConversationSteering(busyKey, id)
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

// TestRequeueRestoresGuidanceAfterFailedCall covers R3: guidance drained by a call
// that failed is handed back for the next participant instead of being lost.
func TestRequeueRestoresGuidanceAfterFailedCall(t *testing.T) {
	s := &Server{chatCancel: map[string]context.CancelCauseFunc{"conv-1": func(error) {}}}
	busyKey := "conv-1"
	s.chatSteer = map[string]*conversationSteeringRun{busyKey: {}}
	if !s.armConversationSteering(busyKey) {
		t.Fatal("arm refused")
	}
	s.setSteeringParticipants(busyKey, []string{"alpha"})
	queueReady(t, s, busyKey, "survive the error")
	batch := s.drainConversationSteering(busyKey, "alpha")
	if len(batch) != 1 {
		t.Fatalf("drain = %v", batch)
	}
	// The call failed: the adjudicator must still receive it in its next pass.
	s.requeueConversationSteering(busyKey, "alpha", batch)
	if again := s.drainConversationSteering(busyKey, "alpha"); strings.Join(again, ",") != "survive the error" {
		t.Fatalf("requeued guidance did not come back: %v", again)
	}
}

// TestJointRequeuesSteeringAfterPhaseError is the integration form of R3: a
// phase-2 failure on the adjudicator must not swallow guidance before phase 3.
func TestJointRequeuesSteeringAfterPhaseError(t *testing.T) {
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
	ctx := agent.WithChatSteeringDrains(t.Context(), func(participant string) func() []string {
		return func() []string { return s.drainConversationSteering(busyKey, participant) }
	})

	const marker = "STEER-THROUGH-ERROR"
	queued := false
	var adjudicationPrompt string
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		call := classifyCall(t, req)
		if call.phase == "review" && call.key == "alpha" && !queued {
			queued = true
			queueReady(t, s, busyKey, marker)
			return llm.Message{}, "", llm.Usage{}, errors.New("stream failed")
		}
		if call.phase == "adjudication" {
			adjudicationPrompt = call.prompt
		}
		return textReply("EVIDENCE-FROM-" + call.key + "-" + call.phase)
	}})
	if err := s.runMultiAgentTurn(ctx, conv, "Assess", func(db.Activity) {}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(adjudicationPrompt, marker) {
		t.Fatalf("adjudication lost guidance drained by the failed phase-2 call: %s", adjudicationPrompt)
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
	// Accepted but never published: the run cannot deliver it.
	if _, _, err := s.queueConversationSteering(busyKey, "never delivered"); err != nil {
		t.Fatal(err)
	}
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
