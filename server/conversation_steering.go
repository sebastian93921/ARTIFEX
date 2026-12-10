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
//
// participants is the roster whose cursors gate delivery. A single-agent turn
// has exactly one participant, so an item that participant consumed is done and
// no longer counts toward the queue depth; until the roster is known, any newly
// accepted item counts as pending.
type conversationSteeringRun struct {
	items        []*conversationSteeringItem
	nextID       int64
	armed        bool
	closed       bool
	participants []string
}

// delivered reports whether every participant has already received the item.
func (r *conversationSteeringRun) delivered(item *conversationSteeringItem) bool {
	if len(r.participants) == 0 {
		return false
	}
	for _, participant := range r.participants {
		if !item.seen[participant] {
			return false
		}
	}
	return true
}

// pendingLocked counts the messages still owed to at least one participant.
func (r *conversationSteeringRun) pendingLocked() int {
	pending := 0
	for _, item := range r.items {
		if !r.delivered(item) {
			pending++
		}
	}
	return pending
}

// pruneLocked drops items every participant already received, keeping the queue
// depth a measure of outstanding guidance rather than of the turn's history.
func (r *conversationSteeringRun) pruneLocked() {
	kept := r.items[:0]
	for _, item := range r.items {
		if r.delivered(item) {
			continue
		}
		kept = append(kept, item)
	}
	for i := len(kept); i < len(r.items); i++ {
		r.items[i] = nil
	}
	r.items = kept
}

func (r *conversationSteeringRun) takeBatch(participant string) []string {
	var batch []string
	for _, item := range r.items {
		if item.seen[participant] {
			continue
		}
		item.seen[participant] = true
		batch = append(batch, item.text)
	}
	r.pruneLocked()
	return batch
}

// armConversationSteering opens the steerable window for a run. The state is
// created with the run context, so arming only flips the flag on that existing
// state: a stop or delete that latched it closed first can never be undone here.
func (s *Server) armConversationSteering(busyKey string) bool {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || run.closed {
		return false
	}
	if s.chatCancel[busyKey] == nil { // the run is already gone
		return false
	}
	run.armed = true
	return true
}

func (s *Server) queueConversationSteering(busyKey, msg string) (int, error) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || !run.armed || run.closed {
		return 0, locale.Errorf("This conversation is not running")
	}
	if run.pendingLocked() >= maxConversationSteeringQueue {
		return 0, locale.Errorf("Too many steering messages are already queued")
	}
	run.nextID++
	run.items = append(run.items, &conversationSteeringItem{id: run.nextID, text: msg, seen: map[string]bool{}})
	return run.pendingLocked(), nil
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
	return run.takeBatch(participant)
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
		pending = run.takeBatch(participant)
		if len(pending) > 0 {
			return pending
		}
	}
	return nil
}

// stopConversationSteering closes the run and clears its state atomically with
// the acceptance check, so a stop never races a request into "accepted but gone".
// It reports guidance no participant received. The caller holds chatMu, which is
// what makes "close" and "find the cancel func" one decision.
func (s *Server) stopConversationSteeringLocked(busyKey string) []string {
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

func (s *Server) stopConversationSteering(busyKey string) []string {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	return s.stopConversationSteeringLocked(busyKey)
}

// setSteeringParticipants records the roster whose cursors gate delivery, so
// queue depth counts outstanding guidance instead of the turn's whole history.
func (s *Server) setSteeringParticipants(busyKey string, participants []string) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	if run := s.chatSteer[busyKey]; run != nil {
		run.participants = participants
		run.pruneLocked()
	}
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
