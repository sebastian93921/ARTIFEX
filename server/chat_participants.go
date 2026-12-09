package server

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/locale"
)

// Joint conversations are opt-in: a thread is either the ordinary single-agent
// chat (no participants) or a bounded discussion between 2–3 registered agents.
const (
	minChatParticipants   = 2
	maxChatParticipants   = 3
	maxAgentMentionRunes  = 120
	maxAgentMentionTokens = 8
)

// The ambiguity rejection is registered here because the locale catalogs are
// edited outside this feature.
func init() {
	const msg = "This display-name mention matches more than one agent; use the explicit @[agent#key] form"
	locale.Register(msg, msg)
}

// A reference is any bracketed token; it only becomes an agent mention when its
// content matches a key or the exact name in the agent registry, so ordinary
// bracketed text (and the record tokens handled by chat_mentions.go) is left
// untouched.
var (
	chatAgentMentionPattern = regexp.MustCompile(`@\[([^\[\]\r\n]{1,120})\]`)
	chatAgentKeyPattern     = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// chatAgentRef is one resolved agent mention. Key is authoritative; Name is the
// label the user wrote and is used for display only.
type chatAgentRef struct {
	Key  string
	Name string
}

// chatParticipantInputError marks a rejected participant selection, so the HTTP
// layer can answer 400 while storage failures stay 500.
type chatParticipantInputError struct{ cause error }

func invalidParticipantf(template string, args ...any) error {
	return &chatParticipantInputError{cause: locale.Errorf(template, args...)}
}

func (e *chatParticipantInputError) Error() string { return e.cause.Error() }
func (e *chatParticipantInputError) Unwrap() error { return e.cause }
func (e *chatParticipantInputError) MessageForLanguage(lang locale.Lang) string {
	return locale.ErrorMessage(lang, e.cause)
}

func agentByKey(registry []*db.Agent, key string) *db.Agent {
	for _, a := range registry {
		if a != nil && a.Key == key {
			return a
		}
	}
	return nil
}

func hasChatAgentRef(refs []chatAgentRef, key string) bool {
	for _, r := range refs {
		if r.Key == key {
			return true
		}
	}
	return false
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// resolveChatAgentMentions extracts agent references from a message and returns
// the message with only those tokens removed. Accepted forms:
//
//	@[agent#key]  @[agent#key Label]  @[key]  @[Agent Name]
//
// The bare forms must match the registry exactly (key, then name), which keeps
// unknown names and free text as message content. A bare display name shared by
// several agents is rejected so no participant is chosen silently.
func resolveChatAgentMentions(message string, registry []*db.Agent) ([]chatAgentRef, string, error) {
	matches := chatAgentMentionPattern.FindAllStringSubmatchIndex(message, -1)
	if len(matches) == 0 {
		return nil, message, nil
	}
	var refs []chatAgentRef
	var b strings.Builder
	last := 0
	for _, m := range matches {
		if len(refs) >= maxAgentMentionTokens {
			break
		}
		inner := strings.TrimSpace(message[m[2]:m[3]])
		ref, ok, err := matchChatAgentRef(inner, registry)
		if err != nil {
			return nil, message, err
		}
		if !ok {
			continue
		}
		b.WriteString(message[last:m[0]])
		end := m[1]
		// Do not leave a double space behind when the token sat between words.
		if end < len(message) && message[end] == ' ' && (m[0] == 0 || message[m[0]-1] == ' ') {
			end++
		}
		last = end
		if !hasChatAgentRef(refs, ref.Key) {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return nil, message, nil
	}
	b.WriteString(message[last:])
	return refs, strings.TrimSpace(b.String()), nil
}

// matchChatAgentRef resolves one bracketed token against the registry. An
// ambiguous bare display name is an error, never a first-match guess.
func matchChatAgentRef(inner string, registry []*db.Agent) (chatAgentRef, bool, error) {
	keyForm := false
	rest := inner
	if after, ok := strings.CutPrefix(inner, "agent#"); ok {
		keyForm = true
		rest = strings.TrimSpace(after)
	}
	key, label := rest, ""
	if i := strings.IndexAny(rest, " 	"); i >= 0 {
		key, label = rest[:i], strings.TrimSpace(rest[i+1:])
	}
	if chatAgentKeyPattern.MatchString(key) {
		if a := agentByKey(registry, key); a != nil {
			if label == "" {
				label = a.Name
			}
			return chatAgentRef{Key: a.Key, Name: label}, true, nil
		}
	}
	// Exact display name, never for the explicit key form.
	if !keyForm {
		var match *db.Agent
		for _, a := range registry {
			if a != nil && a.Name == inner {
				if match != nil {
					return chatAgentRef{}, false, invalidParticipantf("This display-name mention matches more than one agent; use the explicit @[agent#key] form")
				}
				match = a
			}
		}
		if match != nil {
			return chatAgentRef{Key: match.Key, Name: match.Name}, true, nil
		}
	}
	return chatAgentRef{}, false, nil
}

// chatParticipants validates a requested participant list and returns the
// normalized keys in discussion order. An empty list means the ordinary
// single-agent conversation and passes through unchanged.
func (s *Server) chatParticipants(pg *db.DB, keys []string, lang locale.Lang) ([]string, error) {
	normalized := make([]string, 0, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" || containsString(normalized, key) {
			continue
		}
		if utf8.RuneCountInString(key) > maxConversationAgentKeyRunes || !chatAgentKeyPattern.MatchString(key) {
			return nil, invalidParticipantf("Invalid agent key: %s", trunc(key, 40, lang))
		}
		normalized = append(normalized, key)
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	if len(normalized) < minChatParticipants {
		return nil, invalidParticipantf("A joint conversation needs at least %d agents", minChatParticipants)
	}
	if len(normalized) > maxChatParticipants {
		return nil, invalidParticipantf("A joint conversation supports at most %d agents", maxChatParticipants)
	}
	for _, key := range normalized {
		a, err := pg.GetAgentByKey(key)
		if err != nil {
			return nil, err
		}
		if a == nil {
			return nil, invalidParticipantf("Agent %s does not exist", key)
		}
		if !a.Enabled {
			return nil, invalidParticipantf("Agent %s is disabled", key)
		}
		// Built-ins with a task role (goals/planner/mainagent/worker) are not
		// conversational; Custom agents and assistant built-ins are.
		if a.Builtin && a.Role != "assistant" {
			return nil, invalidParticipantf("Agent %s cannot take part in a conversation", key)
		}
	}
	return normalized, nil
}

// chatAgentRegistry loads the agents a conversation may use as participants.
func (s *Server) chatAgentRegistry(pg *db.DB) ([]*db.Agent, error) {
	agents, err := pg.ListAgents()
	if err != nil {
		return nil, err
	}
	out := make([]*db.Agent, 0, len(agents))
	for _, a := range agents {
		if a != nil && a.Enabled && (!a.Builtin || a.Role == "assistant") {
			out = append(out, a)
		}
	}
	return out, nil
}

// stripAgentMentions removes agent tokens from an outgoing message. A joint
// thread only accepts its own participants — naming another agent is rejected
// because participants are fixed at creation. A single-agent thread strips only
// its own agent and leaves every other token as plain text, preserving the
// behaviour existing conversations already had.
func (s *Server) stripAgentMentions(pg *db.DB, message string, conversationAgentKey string, participants []string, lang locale.Lang) (string, error) {
	if !strings.Contains(message, "@[") {
		return message, nil
	}
	registry, err := s.chatAgentRegistry(pg)
	if err != nil {
		return "", err
	}
	if len(participants) < 2 {
		own := make([]*db.Agent, 0, 1)
		for _, a := range registry {
			if a.Key == conversationAgentKey {
				own = append(own, a)
			}
		}
		_, stripped, err := resolveChatAgentMentions(message, own)
		if err != nil {
			return "", err
		}
		return stripped, nil
	}
	refs, stripped, err := resolveChatAgentMentions(message, registry)
	if err != nil {
		return "", err
	}
	if len(refs) == 0 {
		return message, nil
	}
	for _, ref := range refs {
		if !containsString(participants, ref.Key) {
			return "", invalidParticipantf("Participants are fixed when a conversation starts; start a new conversation to include %s", ref.Name)
		}
	}
	return stripped, nil
}

type participantMessage struct {
	keys      []string
	text      string
	changed   bool
	mentioned []string
}

// participantsForMessage resolves agent tokens without changing the visible user
// message. New agents may join a top-level chat until it has three participants;
// retest threads and child conversations keep their original roster.
func (s *Server) participantsForMessage(pg *db.DB, c *db.Conversation, message string, lang locale.Lang) (participantMessage, error) {
	registry, err := s.chatAgentRegistry(pg)
	if err != nil {
		return participantMessage{}, err
	}
	refs, agentText, err := resolveChatAgentMentions(message, registry)
	if err != nil {
		return participantMessage{}, err
	}
	mentioned := make([]string, 0, len(refs))
	for _, ref := range refs {
		mentioned = append(mentioned, ref.Key)
	}
	if len(refs) == 0 {
		return participantMessage{keys: c.Participants, text: agentText}, nil
	}
	current := c.Participants
	if len(current) == 0 {
		current = []string{c.AgentKey}
	}
	next := append([]string(nil), current...)
	changed := false
	for _, ref := range refs {
		if containsString(next, ref.Key) {
			continue
		}
		if c.ParentConversationID != nil {
			return participantMessage{}, invalidParticipantf("Participants are fixed in a child conversation")
		}
		r, err := pg.FindingRetestForConversation(context.Background(), c.ID)
		if err != nil {
			return participantMessage{}, err
		}
		if r != nil {
			return participantMessage{}, invalidParticipantf("Participants are fixed when a retest starts; start a new retest to include %s", ref.Name)
		}
		chain, err := pg.ChainAnalysisForConversation(context.Background(), c.ID)
		if err != nil {
			return participantMessage{}, err
		}
		if chain != nil {
			return participantMessage{}, invalidParticipantf("Participants are fixed when a chain analysis starts; start a new analysis to include %s", ref.Name)
		}
		if len(next) >= maxChatParticipants {
			return participantMessage{}, invalidParticipantf("A joint conversation supports at most %d agents", maxChatParticipants)
		}
		next = append(next, ref.Key)
		changed = true
	}
	if len(next) < minChatParticipants {
		return participantMessage{keys: c.Participants, text: agentText, mentioned: mentioned}, nil
	}
	if changed {
		// Validate the complete resulting roster, incumbent included, before the
		// caller persists the expansion.
		validated, err := s.chatParticipants(pg, next, lang)
		if err != nil {
			return participantMessage{}, err
		}
		next = validated
	}
	return participantMessage{keys: next, text: agentText, changed: changed, mentioned: mentioned}, nil
}

type directAgentContextKey struct{}

func withDirectAgentKey(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, directAgentContextKey{}, key)
}

func directAgentKeyFromContext(ctx context.Context) string {
	key, _ := ctx.Value(directAgentContextKey{}).(string)
	return key
}

// writeChatParticipantsError maps participant validation failures to 400 and
// leaves unexpected storage failures as 500.
func writeChatParticipantsError(w http.ResponseWriter, err error) {
	var localizable interface{ MessageForLanguage(locale.Lang) string }
	if errors.As(err, &localizable) {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeError(w, http.StatusInternalServerError, err)
}
