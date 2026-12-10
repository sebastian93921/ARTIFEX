package server

import (
	"log"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/sebastianmkk/artifex/locale"
)

const (
	maxConversationSteeringQueue = 8
	maxConversationSteeringRunes = 4000
)

// conversationSteeringItem is one accepted steering message plus the set of
// participants that already received it. A participant cursor is the "seen" set,
// so a joint turn forwards guidance to later participants without ever handing
// the same guidance to one participant twice.
type conversationSteeringItem struct {
	id   int64
	text string
	seen map[string]bool
}

// conversationSteeringRun is one turn's steering state. armed is true only while
// a real agent run is steerable (the initiating user turn is persisted and the
// run context exists); closed latches once the run stops accepting, so a late
// request is rejected instead of accepted and silently dropped.
type conversationSteeringRun struct {
	items  []*conversationSteeringItem
	nextID int64
	armed  bool
	closed bool
}

func (r *conversationSteeringRun) unseenBy(participant string) []string {
	var batch []string
	for _, item := range r.items {
		if item.seen[participant] {
			continue
		}
		item.seen[participant] = true
		batch = append(batch, item.text)
	}
	return batch
}

// armConversationSteering opens the steerable window for a run. It is called once
// the initiating user turn is persisted and the run context is registered, so an
// accepted steering row can never precede that turn in the transcript.
func (s *Server) armConversationSteering(busyKey string) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	if s.chatSteer == nil {
		s.chatSteer = map[string]*conversationSteeringRun{}
	}
	s.chatSteer[busyKey] = &conversationSteeringRun{armed: true}
}

func (s *Server) queueConversationSteering(busyKey, msg string) (int, error) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || !run.armed || run.closed {
		return 0, locale.Errorf("This conversation is not running")
	}
	if len(run.items) >= maxConversationSteeringQueue {
		return 0, locale.Errorf("Too many steering messages are already queued")
	}
	run.nextID++
	run.items = append(run.items, &conversationSteeringItem{id: run.nextID, text: msg, seen: map[string]bool{}})
	return len(run.items), nil
}

// drainConversationSteering returns, as one batch, every accepted message the
// participant has not received yet. Batch delivery is what keeps multiple queued
// messages from being dropped one call at a time.
func (s *Server) drainConversationSteering(busyKey, participant string) []string {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || participant == "" {
		return nil
	}
	return run.unseenBy(participant)
}

// closeConversationSteering latches the run closed and hands back the messages
// the final actor never saw, so the caller can deliver them in one bounded
// continuation instead of dropping accepted guidance. Idempotent: a second close
// returns nothing, so no participant is handed the same guidance twice.
func (s *Server) closeConversationSteering(busyKey string, final ...string) []string {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || run.closed {
		return nil
	}
	run.armed, run.closed = false, true
	if len(final) == 0 {
		return nil
	}
	var pending []string
	for _, participant := range final {
		if participant == "" {
			continue
		}
		pending = run.unseenBy(participant)
		if len(pending) > 0 {
			return pending
		}
	}
	return nil
}

// stopConversationSteering closes the run and drops its state atomically with the
// acceptance check, so a stop never races a request into "accepted but gone". It
// reports guidance no participant received.
func (s *Server) stopConversationSteering(busyKey string) []string {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil {
		return nil
	}
	run.armed, run.closed = false, true
	delete(s.chatSteer, busyKey)
	var pending []string
	for _, item := range run.items {
		if len(item.seen) == 0 {
			pending = append(pending, item.text)
		}
	}
	return pending
}

// releaseConversationSteering drops a finished run's state. Callers that already
// hold chatMu must delete the map entry directly.
func (s *Server) releaseConversationSteering(busyKey string) {
	s.chatMu.Lock()
	delete(s.chatSteer, busyKey)
	s.chatMu.Unlock()
}

func (s *Server) pgSteerConversation(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	var req struct {
		Message string `json:"message"`
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		writeErr(w, http.StatusBadRequest, locale.Text(responseLanguage(w), "Message is required"))
		return
	}
	if utf8.RuneCountInString(msg) > maxConversationSteeringRunes {
		writeErr(w, http.StatusBadRequest, locale.Text(responseLanguage(w), "Steering message is too long"))
		return
	}
	// A rejected request must not touch the transcript: the queue admits it (or
	// not) before anything is persisted.
	queued, err := s.queueConversationSteering(s.convBusyKey(c.ID), msg)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	ua := userActivityWithAttachments(c.AgentKey, msg, nil)
	ua.Summary = firstLine("Steering: "+msg, 200)
	// Keep the marker in the lazy-loaded detail too, so the bubble does not lose
	// its "Steering:" label once the full text arrives.
	ua.Detail = "Steering: " + msg
	if _, err := pg.AppendConvActivity(c.ID, ua); err != nil {
		log.Printf(locale.Text(responseLanguage(w), "[conv %d] append steering failed: %v"), c.ID, err)
	}
	_ = pg.TouchConversation(c.ID)
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "steering", "queued": queued})
}
