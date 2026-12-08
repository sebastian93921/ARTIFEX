package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/intercept"
)

func sendConversation(t *testing.T, s *Server, id int64, message string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"message": message})
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/conversations/%d/messages", id), strings.NewReader(string(body)))
	req.SetPathValue("id", fmt.Sprintf("%d", id))
	rec := httptest.NewRecorder()
	s.pgSendConversationMessage(rec, req)
	return rec
}

// TestConversationAdmissionIsAtomic proves a run and a workspace cleanup can
// never both win the same conversation: whichever transition runs first blocks
// the other until it explicitly ends.
func TestConversationAdmissionIsAtomic(t *testing.T) {
	s := &Server{chatBusy: map[string]bool{}}
	const busyKey = "conv-1"
	for round := 0; round < 20; round++ {
		var winners atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if s.admitConversationRun(busyKey) {
				winners.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if s.beginConversationCleaning(busyKey) {
				winners.Add(1)
			}
		}()
		close(start)
		wg.Wait()
		if got := winners.Load(); got != 1 {
			t.Fatalf("round %d: %d admissions won; run and cleaning must be mutually exclusive", round, got)
		}
		// Release whichever side won and start the next round clean.
		s.chatMu.Lock()
		delete(s.chatBusy, busyKey)
		s.chatMu.Unlock()
		s.endConversationCleaning(busyKey)
	}

	if !s.beginConversationCleaning(busyKey) {
		t.Fatal("cleanup admission refused on an idle conversation")
	}
	for i := 0; i < 16; i++ {
		if s.admitConversationRun(busyKey) {
			t.Fatal("a run was admitted while cleanup held the conversation")
		}
	}
	s.endConversationCleaning(busyKey)
	if !s.admitConversationRun(busyKey) {
		t.Fatal("run admission refused after cleanup ended")
	}
	s.chatMu.Lock()
	delete(s.chatBusy, busyKey)
	s.chatMu.Unlock()
}

// TestWorkspaceCleanupAdmissionBlocksSend covers the reported race: a cleanup
// that has been admitted must stop a later message from starting (and writing
// new output) instead of deleting what that message produced.
func TestWorkspaceCleanupAdmissionBlocksSend(t *testing.T) {
	s, _ := newRetestServer(t)
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return textReply("ok")
	}})
	conv, err := s.m.pg.CreateConversation("retester", "cleanup admission", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	busyKey := s.convBusyKey(conv.ID)
	if err := os.MkdirAll(s.conversationWorkspaceDir(conv.ID), 0o755); err != nil {
		t.Fatal(err)
	}

	if !s.beginConversationCleaning(busyKey) {
		t.Fatal("cleanup admission failed on an idle conversation")
	}
	rec := sendConversation(t, s, conv.ID, "write after cleanup started")
	if rec.Code != http.StatusConflict {
		t.Fatalf("send during cleanup = %d %s; want 409", rec.Code, rec.Body.String())
	}
	rec = conversationRequest(s.cleanConversationWorkspace, http.MethodPost, conv.ID, "/workspace/clean", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("second cleanup = %d %s; want 409", rec.Code, rec.Body.String())
	}
	if items, _, err := s.m.pg.ConvActivityList(conv.ID, 0, 10); err != nil {
		t.Fatal(err)
	} else if len(items) != 0 {
		t.Fatalf("rejected send persisted %d activities: %+v", len(items), items)
	}
	s.endConversationCleaning(busyKey)

	rec = sendConversation(t, s, conv.ID, "after cleanup")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("send after cleanup = %d %s", rec.Code, rec.Body.String())
	}
	waitRetestIdle(t, s)

	// An in-flight turn still blocks cleanup, and a successful cleanup releases
	// its own admission so later turns work again.
	if !s.admitConversationRun(busyKey) {
		t.Fatal("run admission failed after cleanup ended")
	}
	rec = conversationRequest(s.cleanConversationWorkspace, http.MethodPost, conv.ID, "/workspace/clean", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("cleanup while running = %d %s; want 409", rec.Code, rec.Body.String())
	}
	s.chatMu.Lock()
	delete(s.chatBusy, busyKey)
	s.chatMu.Unlock()

	rec = conversationRequest(s.cleanConversationWorkspace, http.MethodPost, conv.ID, "/workspace/clean", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cleanup after idle = %d %s", rec.Code, rec.Body.String())
	}
	if !s.beginConversationCleaning(busyKey) {
		t.Fatal("successful cleanup did not release the cleaning admission")
	}
	s.endConversationCleaning(busyKey)
}

// TestDirectSelfMentionKeepsLegacySession is the M3 regression: mentioning the
// conversation's own primary agent in an ordinary single-agent thread must reuse
// the legacy conv-<id> transcript instead of forking a per-participant session.
func TestDirectSelfMentionKeepsLegacySession(t *testing.T) {
	s, _ := newRetestServer(t)
	txDir := t.TempDir()
	s.chatAgent = agent.NewChatAgent(retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return textReply("kept history")
	}}, "test", s.m.dir, transcript.NewStore(txDir), 10000)
	s.chatAgent.SetNonStreaming(func() bool { return true })
	conv, err := s.m.pg.CreateConversation("retester", "self mention", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })

	rec := sendConversation(t, s, conv.ID, "@[agent#retester] keep using this thread")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("self mention = %d %s", rec.Code, rec.Body.String())
	}
	waitRetestIdle(t, s)

	store := transcript.NewStore(txDir)
	if _, err := os.Stat(store.MainPath(s.convBusyKey(conv.ID))); err != nil {
		t.Fatalf("legacy transcript missing after self mention: %v", err)
	}
	if _, err := os.Stat(store.MainPath(multiAgentSessionID(conv.ID, "retester"))); !os.IsNotExist(err) {
		t.Fatalf("self mention forked a participant transcript: %v", err)
	}
}

// TestDirectSelfMentionAfterExpansionResumesLegacyTranscript is the combined M3
// regression: a single-agent thread that already owns the legacy conv-<id>
// transcript and later becomes joint must keep that history when its primary
// agent is directly mentioned again. The direct turn must resume the legacy
// session instead of forking conv-<id>-p-<primary>.
func TestDirectSelfMentionAfterExpansionResumesLegacyTranscript(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "alpha", "Alpha Agent")
	mustTestAgent(t, s, "beta", "Beta Agent")
	txDir := filepath.Join(s.m.dir, "transcripts")
	s.chatAgent = agent.NewChatAgent(retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		for _, m := range req.Messages {
			if strings.Contains(m.Text(), "keep the same history") {
				return textReply("DIRECT-REPLY")
			}
		}
		return textReply("FIRST-TURN")
	}}, "test", s.m.dir, transcript.NewStore(txDir), 10000)
	s.chatAgent.SetNonStreaming(func() bool { return true })

	conv, err := s.m.pg.CreateConversation("alpha", "legacy then joint", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })
	// Write the legacy single-agent transcript before the thread expands.
	s.runConversationSync(conv, "first single-agent question", s.convBusyKey(conv.ID))
	store := transcript.NewStore(txDir)
	if _, err := os.Stat(store.MainPath(s.convBusyKey(conv.ID))); err != nil {
		t.Fatalf("legacy transcript missing before expansion: %v", err)
	}
	if err := s.m.pg.UpdateConversationParticipants(conv.ID, []string{"alpha", "beta"}); err != nil {
		t.Fatal(err)
	}

	rec := sendConversation(t, s, conv.ID, "@[agent#alpha] keep the same history")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("direct self-mention after expansion = %d %s", rec.Code, rec.Body.String())
	}
	waitRetestIdle(t, s)

	legacy, err := os.ReadFile(store.MainPath(s.convBusyKey(conv.ID)))
	if err != nil {
		t.Fatalf("legacy transcript missing after direct turn: %v", err)
	}
	for _, want := range []string{"FIRST-TURN", "DIRECT-REPLY"} {
		if !strings.Contains(string(legacy), want) {
			t.Fatalf("direct turn did not resume the legacy transcript (missing %q): %s", want, legacy)
		}
	}
	if _, err := os.Stat(store.MainPath(multiAgentSessionID(conv.ID, "alpha"))); !os.IsNotExist(err) {
		t.Fatalf("direct self-mention after expansion forked a participant transcript: %v", err)
	}
}

// TestDirectSendPrefightsSelectedAgent is the M4 regression: preflight must
// resolve the agent named by the direct mention with the conversation's profile,
// not the primary agent, and report a visible error when that agent cannot run.
func TestDirectSendPrefightsSelectedAgent(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	validID, err := s.m.pg.SaveProfile(&db.LLMProfile{Name: "m4-valid", Format: "anthropic", Model: "claude-x", APIKey: "sk-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteProfile(validID) })
	badID, err := s.m.pg.SaveProfile(&db.LLMProfile{Name: "m4-bad", Format: "anthropic", Model: "claude-x"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteProfile(badID) })
	if err := s.m.pg.SetAgentLLMProfile("retester", &badID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.SetAgentLLMProfile("retester", nil) })

	conv, err := s.m.pg.CreateConversation("pentester", "selected preflight", &validID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })

	rec := sendConversation(t, s, conv.ID, "@[agent#retester] verify this finding")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("selected-agent preflight = %d %s; want 503", rec.Code, rec.Body.String())
	}
	items, _, err := s.m.pg.ConvActivityList(conv.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) == 0 {
		t.Fatal("selected-agent failure left no activity")
	}
	last := items[len(items)-1]
	if last.Worker != "retester" || !last.IsError || !strings.Contains(last.Summary, "retester") {
		t.Fatalf("selected-agent error activity = %+v", last)
	}
}

// TestDirectRunReportsSelectedAgentResolutionFailure covers a resolution failure
// that happens after preflight: the background turn must still surface the
// selected agent's error instead of returning silently.
func TestDirectRunReportsSelectedAgentResolutionFailure(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	validID, err := s.m.pg.SaveProfile(&db.LLMProfile{Name: "m4-run-valid", Format: "anthropic", Model: "claude-x", APIKey: "sk-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteProfile(validID) })
	badID, err := s.m.pg.SaveProfile(&db.LLMProfile{Name: "m4-run-bad", Format: "anthropic", Model: "claude-x"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteProfile(badID) })
	if err := s.m.pg.SetAgentLLMProfile("retester", &badID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.SetAgentLLMProfile("retester", nil) })
	conv, err := s.m.pg.CreateConversation("pentester", "runtime preflight", &validID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(conv.ID) })

	ctx, cancel := context.WithCancelCause(intercept.WithConvID(context.Background(), conv.ID))
	s.runConversationTurn(withDirectAgentKey(ctx, "retester"), cancel, conv, "go", s.convBusyKey(conv.ID))
	items, _, err := s.m.pg.ConvActivityList(conv.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range items {
		if it.Worker == "retester" && it.IsError && strings.Contains(it.Summary, "retester") {
			found = true
		}
	}
	if !found {
		t.Fatalf("runtime selected-agent failure left no error activity: %+v", items)
	}
}
