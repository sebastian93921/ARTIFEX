package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/locale"
)

func participantRegistry() []*db.Agent {
	return []*db.Agent{
		{Key: "pentester", Name: "Penetration Tester", Role: "assistant", Enabled: true},
		{Key: "retester", Name: "Finding retest", Role: "assistant", Enabled: true},
		{Key: "planner", Name: "Planner", Role: "planner", Builtin: true, Enabled: true},
	}
}

func TestResolveChatAgentMentionsMatchesRegistryOnly(t *testing.T) {
	registry := participantRegistry()
	for _, tc := range []struct {
		name string
		in   string
		keys []string
		out  string
	}{
		{"key form", "@[agent#pentester] review this", []string{"pentester"}, "review this"},
		{"key with label", "@[agent#pentester PT] review this", []string{"pentester"}, "review this"},
		{"bare key", "@[retester] and @[pentester] discuss", []string{"retester", "pentester"}, "and discuss"},
		{"exact display name", "@[Finding retest] check the fix", []string{"retester"}, "check the fix"},
		{"unknown name stays text", "@[Some Other Agent] hello", nil, "@[Some Other Agent] hello"},
		{"record token untouched", "@[漏洞#12 SQL injection] check", nil, "@[漏洞#12 SQL injection] check"},
		{"plain bracket text stays", "@[see notes] later", nil, "@[see notes] later"},
		{"duplicates collapse", "@[agent#pentester] @[agent#pentester] go", []string{"pentester"}, "go"},
		{"key is case sensitive", "@[agent#Pentester] go", nil, "@[agent#Pentester] go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs, out := resolveChatAgentMentions(tc.in, registry)
			var keys []string
			for _, r := range refs {
				keys = append(keys, r.Key)
			}
			if strings.Join(keys, ",") != strings.Join(tc.keys, ",") {
				t.Fatalf("keys=%v want=%v", keys, tc.keys)
			}
			if out != tc.out {
				t.Fatalf("out=%q want=%q", out, tc.out)
			}
		})
	}
}

func TestResolveChatAgentMentionsBounds(t *testing.T) {
	registry := participantRegistry()
	many := strings.Repeat("@[agent#pentester] ", maxAgentMentionTokens+4)
	if refs, _ := resolveChatAgentMentions(many, registry); len(refs) > maxAgentMentionTokens {
		t.Fatalf("refs=%d exceeds the per-message bound", len(refs))
	}
	// The pattern caps the bracketed content, so an oversized token is plain text.
	long := "@[" + strings.Repeat("a", maxAgentMentionRunes+1) + "]"
	if refs, out := resolveChatAgentMentions(long, registry); len(refs) != 0 || out != long {
		t.Fatalf("oversized token resolved: %v %q", refs, out)
	}
}

func mustTestAgent(t *testing.T, s *Server, key, name string) {
	t.Helper()
	if _, err := s.m.pg.CreateAgent(key, name, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteAgent(key) })
}

func createConversationRequest(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.pgCreateConversation(rec, httptest.NewRequest(http.MethodPost, "/api/conversations", strings.NewReader(body)))
	return rec
}

func TestCreateConversationValidatesAndPersistsParticipants(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	mustTestAgent(t, s, "analyst", "Evidence Analyst")

	// Two participants: the first one is the primary agent, whatever agent_key says.
	rec := createConversationRequest(t, s, `{"agent_key":"retester","participants":["pentester","retester"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created db.Conversation
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(created.ID) })
	if created.AgentKey != "pentester" || strings.Join(created.Participants, ",") != "pentester,retester" {
		t.Fatalf("agent=%q participants=%v", created.AgentKey, created.Participants)
	}
	// Persisted across reloads.
	reloaded, err := s.m.pg.GetConversation(created.ID)
	if err != nil || reloaded == nil {
		t.Fatalf("reload: %v %v", reloaded, err)
	}
	if strings.Join(reloaded.Participants, ",") != "pentester,retester" {
		t.Fatalf("reloaded participants=%v", reloaded.Participants)
	}
	listRec := httptest.NewRecorder()
	s.pgListConversations(listRec, httptest.NewRequest(http.MethodGet, "/api/conversations", nil))
	if !strings.Contains(listRec.Body.String(), `"participants":["pentester","retester"]`) {
		t.Fatalf("list omits participants: %s", listRec.Body)
	}

	// Three participants are allowed; duplicates collapse before the bound.
	rec = createConversationRequest(t, s, `{"participants":["pentester","pentester","retester","analyst"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("three: %d %s", rec.Code, rec.Body)
	}
	var three db.Conversation
	_ = json.Unmarshal(rec.Body.Bytes(), &three)
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(three.ID) })
	if len(three.Participants) != 3 {
		t.Fatalf("participants=%v", three.Participants)
	}

	// Single-agent conversations keep working exactly as before.
	rec = createConversationRequest(t, s, `{"agent_key":"retester"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("single: %d %s", rec.Code, rec.Body)
	}
	var single db.Conversation
	_ = json.Unmarshal(rec.Body.Bytes(), &single)
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(single.ID) })
	if len(single.Participants) != 0 || single.AgentKey != "retester" {
		t.Fatalf("single=%+v", single)
	}
}

func TestCreateConversationRejectsInvalidParticipants(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	mustTestAgent(t, s, "analyst", "Evidence Analyst")
	mustTestAgent(t, s, "sleepy", "Disabled Agent")
	if _, err := s.m.pg.Exec(`UPDATE agents SET enabled=false WHERE key='sleepy'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.pg.Exec(`INSERT INTO agents(key,name,role,builtin,enabled) VALUES ('planner_test','Planner Test','planner',true,true) ON CONFLICT (key) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.Exec(`DELETE FROM agents WHERE key='planner_test'`) })

	for _, tc := range []struct{ name, body string }{
		{"one participant", `{"participants":["pentester"]}`},
		{"too many", `{"participants":["pentester","analyst","retester","sleepy"]}`},
		{"unknown key", `{"participants":["pentester","ghost"]}`},
		{"disabled", `{"participants":["pentester","sleepy"]}`},
		{"task-role builtin", `{"participants":["pentester","planner_test"]}`},
		{"bad key shape", `{"participants":["pentester","Agent Key"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := createConversationRequest(t, s, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("code=%d want 400: %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestJointConversationAddsParticipantAndPreservesTags(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	mustTestAgent(t, s, "analyst", "Evidence Analyst")
	mustTestAgent(t, s, "fourth", "Fourth Agent")
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("ok")}}, "end_turn", llm.Usage{}, nil
	}})
	c, err := s.m.pg.CreateConversationWithParticipants("pentester", "joint", nil, []string{"pentester", "retester"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(c.ID) })

	send := func(message string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"message": message})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/conversations/"+strconv.FormatInt(c.ID, 10)+"/messages", strings.NewReader(string(body)))
		req.SetPathValue("id", strconv.FormatInt(c.ID, 10))
		s.pgSendConversationMessage(rec, req)
		return rec
	}

	if rec := send("@[agent#analyst] check this"); rec.Code != http.StatusAccepted {
		t.Fatalf("new participant rejected: %d %s", rec.Code, rec.Body)
	}
	waitRetestIdle(t, s)
	reloaded, err := s.m.pg.GetConversation(c.ID)
	if err != nil || strings.Join(reloaded.Participants, ",") != "pentester,retester,analyst" {
		t.Fatalf("participants=%v err=%v", reloaded.Participants, err)
	}
	items, _, err := s.m.pg.ConvActivityList(c.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) == 0 || items[0].Summary != "@[agent#analyst] check this" {
		t.Fatalf("stored user turn must preserve visible agent tags: %+v", items)
	}
	if rec := send("@[agent#fourth] too many"); rec.Code != http.StatusBadRequest {
		t.Fatalf("fourth participant accepted: %d %s", rec.Code, rec.Body)
	}
}

func TestSingleMentionRunsOnlySelectedAgent(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	var calls int
	var resolvedKeys []string
	oldPrompt := agent.PromptOverride
	agent.PromptOverride = func(key string) (string, bool) {
		resolvedKeys = append(resolvedKeys, key)
		return "direct test prompt", true
	}
	t.Cleanup(func() { agent.PromptOverride = oldPrompt })
	setRetestProvider(s, retestProvider{complete: func(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		calls++
		return textReply("retester only")
	}})
	c, err := s.m.pg.CreateConversationWithParticipants("pentester", "direct assignment", nil, []string{"pentester", "retester"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(c.ID) })
	body, _ := json.Marshal(map[string]string{"message": "@[agent#retester] verify only this finding"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/"+strconv.FormatInt(c.ID, 10)+"/messages", strings.NewReader(string(body)))
	req.SetPathValue("id", strconv.FormatInt(c.ID, 10))
	s.pgSendConversationMessage(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("direct assignment rejected: %d %s", rec.Code, rec.Body)
	}
	waitRetestIdle(t, s)
	if calls != 1 {
		t.Fatalf("calls=%d; a single mention must run only the selected agent", calls)
	}
	if len(resolvedKeys) != 1 || resolvedKeys[0] != "retester" {
		t.Fatalf("resolved agents=%v; want only retester", resolvedKeys)
	}
}

func TestDirectAgentFailureKeepsSelectedIdentity(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return llm.Message{}, "", llm.Usage{}, errors.New("selected agent failed")
	}})
	c, err := s.m.pg.CreateConversationWithParticipants("pentester", "direct failure", nil, []string{"pentester", "retester"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(c.ID) })
	body, _ := json.Marshal(map[string]string{"message": "@[agent#retester] fail here"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/"+strconv.FormatInt(c.ID, 10)+"/messages", strings.NewReader(string(body)))
	req.SetPathValue("id", strconv.FormatInt(c.ID, 10))
	s.pgSendConversationMessage(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("direct failure rejected: %d %s", rec.Code, rec.Body)
	}
	waitRetestIdle(t, s)
	items, _, err := s.m.pg.ConvActivityList(c.ID, 0, 1000)
	if err != nil || len(items) == 0 {
		t.Fatalf("activities=%v err=%v", items, err)
	}
	last := items[len(items)-1]
	if last.Worker != "retester" || !last.IsError {
		t.Fatalf("error attributed to wrong agent: %+v", last)
	}
}

func TestSingleAgentConversationCanAddSecondParticipant(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("ok")}}, "end_turn", llm.Usage{}, nil
	}})
	c, err := s.m.pg.CreateConversation("retester", "single", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteConversation(c.ID) })
	body, _ := json.Marshal(map[string]string{"message": "@[agent#pentester] join this review"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/conversations/"+strconv.FormatInt(c.ID, 10)+"/messages", strings.NewReader(string(body)))
	req.SetPathValue("id", strconv.FormatInt(c.ID, 10))
	s.pgSendConversationMessage(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("second participant rejected: %d %s", rec.Code, rec.Body)
	}
	waitRetestIdle(t, s)
	reloaded, err := s.m.pg.GetConversation(c.ID)
	if err != nil || strings.Join(reloaded.Participants, ",") != "retester,pentester" {
		t.Fatalf("participants=%v err=%v", reloaded.Participants, err)
	}
}

func TestSingleAgentConversationKeepsForeignAgentTokens(t *testing.T) {
	s, _ := newRetestServer(t)
	mustTestAgent(t, s, "pentester", "Penetration Tester")
	got, err := s.stripAgentMentions(s.m.pg, "@[agent#pentester] hi @[agent#retester]", "retester", nil, locale.En)
	if err != nil || got != "@[agent#pentester] hi" {
		t.Fatalf("got=%q err=%v", got, err)
	}
}
