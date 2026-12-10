package server

import (
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sebastianmkk/artifex/locale"
)

const (
	maxConversationSteeringQueue = 8
	maxConversationSteeringRunes = 4000

	// maxConversationSteeringHistory bounds the per-turn retention that lets a
	// failed participant call be re-queued instead of silently losing its guidance.
	maxConversationSteeringHistory = 4 * maxConversationSteeringQueue

	// steeringPersistWait bounds how long a close/stop waits for accepted items
	// whose transcript row is still being written.
	steeringPersistWait = 5 * time.Second
)

// conversationSteeringItem is one accepted steering message plus the set of
// participants that already received it. A participant cursor is the "seen" set,
// so a joint turn forwards guidance to later participants without ever handing
// the same guidance to one participant twice.
type conversationSteeringItem struct {
	id   int64
	text string
	seen map[string]bool
	// ready is false between acceptance and its transcript row being persisted:
	// tool hooks must never see guidance whose "Steering:" row is not yet ordered
	// in the transcript.
	ready bool
}

// conversationSteeringRun is one turn's steering state. armed is true only while
// a real agent run is steerable (the initiating user turn is persisted and the
// run context exists); closed latches once the run stops accepting, so a late
// request is rejected instead of accepted and silently dropped.
//
// participants is the roster whose cursors gate delivery. A single-agent turn has
// exactly one participant, so an item that participant consumed is done and no
// longer counts toward the queue depth; until the roster is known, any accepted
// item counts as pending.
//
// inflight counts accepted items whose transcript row is still being written and
// inflightDone is closed when it drops to zero, so close/stop can wait instead of
// sealing an item they cannot see yet (or reporting a phantom one).
type conversationSteeringRun struct {
	items        []*conversationSteeringItem
	history      []*conversationSteeringItem // bounded; survives pruning
	nextID       int64
	armed        bool
	closed       bool
	participants []string
	inflight     int
	inflightDone chan struct{}
}

// delivered reports whether every participant has already received the item.
func (r *conversationSteeringRun) delivered(item *conversationSteeringItem) bool {
	if !item.ready || len(r.participants) == 0 {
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

// pendingReadyLocked counts persisted messages nobody has received yet — exactly
// the guidance a stop/close would have to report as undelivered.
func (r *conversationSteeringRun) pendingReadyLocked() int {
	pending := 0
	for _, item := range r.items {
		if item.ready && len(item.seen) == 0 {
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

// takeBatch marks every visible item as delivered to the participant and returns
// the texts in acceptance order, together with their ids so a failed call can be
// re-queued precisely.
func (r *conversationSteeringRun) takeBatch(participant string) (texts []string, ids []int64) {
	for _, item := range r.items {
		if !item.ready || item.seen[participant] {
			continue
		}
		item.seen[participant] = true
		texts = append(texts, item.text)
		ids = append(ids, item.id)
	}
	r.pruneLocked()
	return texts, ids
}

// startPersistLocked registers an in-flight transcript write for one accepted item.
func (r *conversationSteeringRun) startPersistLocked() {
	if r.inflight == 0 {
		r.inflightDone = make(chan struct{})
	}
	r.inflight++
}

// finishPersistLocked releases one in-flight write and wakes any waiter when the
// last one completes.
func (r *conversationSteeringRun) finishPersistLocked() {
	if r.inflight <= 0 {
		return
	}
	r.inflight--
	if r.inflight == 0 && r.inflightDone != nil {
		close(r.inflightDone)
		r.inflightDone = nil
	}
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

func (s *Server) queueConversationSteering(busyKey, msg string) (int, int64, error) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || !run.armed || run.closed {
		return 0, 0, locale.Errorf("This conversation is not running")
	}
	if run.pendingLocked() >= maxConversationSteeringQueue {
		return 0, 0, locale.Errorf("Too many steering messages are already queued")
	}
	run.nextID++
	item := &conversationSteeringItem{id: run.nextID, text: msg, seen: map[string]bool{}}
	run.items = append(run.items, item)
	run.history = append(run.history, item)
	if len(run.history) > maxConversationSteeringHistory {
		run.history = run.history[len(run.history)-maxConversationSteeringHistory:]
	}
	run.startPersistLocked()
	return run.pendingLocked(), item.id, nil
}

// readyConversationSteering publishes an accepted item to the tool hooks once its
// transcript row is persisted, and releases its in-flight slot.
func (s *Server) readyConversationSteering(busyKey string, id int64) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil {
		return
	}
	for _, item := range run.items {
		if item.id != id || item.ready {
			continue
		}
		item.ready = true
		run.finishPersistLocked()
		return
	}
}

// dropConversationSteering removes an accepted item whose transcript row could
// not be written, so a client error never leaves phantom guidance behind.
func (s *Server) dropConversationSteering(busyKey string, id int64) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil {
		return
	}
	removed := false
	for i, item := range run.items {
		if item.id == id {
			run.items = append(run.items[:i], run.items[i+1:]...)
			removed = true
			break
		}
	}
	for i, item := range run.history {
		if item.id == id {
			run.history = append(run.history[:i], run.history[i+1:]...)
			break
		}
	}
	if removed {
		run.finishPersistLocked()
	}
}

// waitInflightLocked releases chatMu until the run's in-flight transcript writes
// finish (bounded by steeringPersistWait) and re-acquires it. Callers must hold
// chatMu on entry and on exit.
func (s *Server) waitInflightLocked(run *conversationSteeringRun) {
	if run.inflight == 0 || run.inflightDone == nil {
		return
	}
	done := run.inflightDone
	s.chatMu.Unlock()
	timer := time.NewTimer(steeringPersistWait)
	select {
	case <-done:
	case <-timer.C:
	}
	timer.Stop()
	s.chatMu.Lock()
}

// requeueConversationSteering un-delivers the exact items a participant drained on
// a call that failed before the model could act on them, so a later participant
// (or the adjudicator) still receives them. Items are matched by id, so duplicate
// texts stay distinct, and they go back into the queue in acceptance order.
func (s *Server) requeueConversationSteering(busyKey, participant string, ids []int64) {
	if len(ids) == 0 {
		return
	}
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil {
		return
	}
	wanted := make(map[int64]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	var restore []*conversationSteeringItem
	for _, item := range run.history {
		if !wanted[item.id] {
			continue
		}
		delete(item.seen, participant)
		restore = append(restore, item)
		delete(wanted, item.id)
	}
	sort.Slice(restore, func(i, j int) bool { return restore[i].id < restore[j].id })
	for _, item := range restore {
		present := false
		for _, queued := range run.items {
			if queued == item {
				present = true
				break
			}
		}
		if present {
			continue
		}
		pos := sort.Search(len(run.items), func(i int) bool { return run.items[i].id > item.id })
		run.items = append(run.items, nil)
		copy(run.items[pos+1:], run.items[pos:])
		run.items[pos] = item
	}
}

// drainConversationSteering returns, as one batch, every accepted message the
// participant has not received yet. Batch delivery is what keeps multiple queued
// messages from being dropped one call at a time.
func (s *Server) drainConversationSteering(busyKey, participant string) []string {
	texts, _ := s.drainConversationSteeringIDs(busyKey, participant)
	return texts
}

// drainConversationSteeringIDs is the drain plus the accepted item ids, so a
// caller can hand the exact guidance back to the queue if its model call fails.
func (s *Server) drainConversationSteeringIDs(busyKey, participant string) ([]string, []int64) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || participant == "" {
		return nil, nil
	}
	return run.takeBatch(participant)
}

// closeConversationSteering stops admission, waits for any accepted-but-unwritten
// item to land, and hands back the messages the final actor never saw so the
// caller can deliver them in one bounded continuation. Idempotent.
func (s *Server) closeConversationSteering(busyKey string, final ...string) []string {
	texts, _ := s.closeConversationSteeringIDs(busyKey, final...)
	return texts
}

// closeConversationSteeringIDs is the close plus the ids it handed back, so a
// caller whose delivery then fails can re-queue exactly those items.
func (s *Server) closeConversationSteeringIDs(busyKey string, final ...string) ([]string, []int64) {
	s.chatMu.Lock()
	run := s.chatSteer[busyKey]
	if run == nil || run.closed {
		s.chatMu.Unlock()
		return nil, nil
	}
	// Stop accepting first, then wait outside the lock: an item admitted before
	// the close must not be skipped just because its row is still being written.
	run.armed, run.closed = false, true
	s.waitInflightLocked(run)
	run = s.chatSteer[busyKey]
	if run == nil || len(final) == 0 {
		s.chatMu.Unlock()
		return nil, nil
	}
	var pending []string
	var ids []int64
	for _, participant := range final {
		if participant == "" {
			continue
		}
		pending, ids = run.takeBatch(participant)
		if len(pending) > 0 {
			break
		}
	}
	s.chatMu.Unlock()
	return pending, ids
}

// steeringDrainRecorder collects the ids a participant's call actually consumed,
// so a failed call can hand back exactly that guidance.
type steeringDrainRecorder struct {
	mu  sync.Mutex
	ids []int64
}

func (r *steeringDrainRecorder) add(ids []int64) {
	if len(ids) == 0 {
		return
	}
	r.mu.Lock()
	r.ids = append(r.ids, ids...)
	r.mu.Unlock()
}

func (r *steeringDrainRecorder) take() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := r.ids
	r.ids = nil
	return ids
}

// latchStopLocked marks the run closed without deleting it: the turn's defer is
// the single owner that drains it (and writes the undelivered notice), so a stop
// must leave the state in place while the run still exists. Only guidance whose
// transcript row is already persisted can be reported.
func (s *Server) latchStopLocked(busyKey string) int {
	run := s.chatSteer[busyKey]
	if run == nil {
		return 0
	}
	run.armed, run.closed = false, true
	return run.pendingReadyLocked()
}

// deleteSteeringLocked drops a run's state outright. Only used when no run exists
// to drain it; a live run is deleted by its own finalizer.
func (s *Server) deleteSteeringLocked(busyKey string) {
	delete(s.chatSteer, busyKey)
}

// stopConversationSteering is the turn finalizer's drain: it closes the run, waits
// for in-flight transcript writes, then deletes the state and reports guidance no
// participant ever received. Items whose row was never persisted are not reported.
func (s *Server) stopConversationSteering(busyKey string) []string {
	s.chatMu.Lock()
	run := s.chatSteer[busyKey]
	if run == nil {
		s.chatMu.Unlock()
		return nil
	}
	run.armed, run.closed = false, true
	s.waitInflightLocked(run)
	run = s.chatSteer[busyKey]
	if run == nil {
		s.chatMu.Unlock()
		return nil
	}
	delete(s.chatSteer, busyKey)
	var pending []string
	for _, item := range run.items {
		if item.ready && len(item.seen) == 0 {
			pending = append(pending, item.text)
		}
	}
	s.chatMu.Unlock()
	return pending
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
	busyKey := s.convBusyKey(c.ID)
	queued, id, err := s.queueConversationSteering(busyKey, msg)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	ua := userActivityWithAttachments(c.AgentKey, msg, nil)
	ua.Summary = firstLine("Steering: "+msg, 200)
	// Keep the marker in the lazy-loaded detail too, so the bubble does not lose
	// its "Steering:" label once the full text arrives.
	ua.Detail = "Steering: " + msg
	// The item stays invisible to tool hooks until its row is persisted, so a
	// blocked tool can never be ordered before the guidance it reacted to. A close
	// or stop that lands meanwhile waits for this write instead of skipping it.
	if _, err := pg.AppendConvActivity(c.ID, ua); err != nil {
		s.dropConversationSteering(busyKey, id)
		log.Printf(locale.Text(responseLanguage(w), "[conv %d] append steering failed: %v"), c.ID, err)
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	s.readyConversationSteering(busyKey, id)
	_ = pg.TouchConversation(c.ID)
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "steering", "queued": queued})
}
