package server

import (
	"context"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/locale"
)

const (
	maxConversationSteeringQueue = 8
	maxConversationSteeringRunes = 4000

	// maxConversationSteeringHistory bounds the per-turn retention that lets a
	// failed participant call be re-queued instead of silently losing its guidance.
	maxConversationSteeringHistory = 4 * maxConversationSteeringQueue
)

// steeringPersistWait bounds how long a close/stop waits for accepted items whose
// transcript row is still being written. A variable so tests can shrink it.
var steeringPersistWait = 5 * time.Second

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
// run context exists); closed latches once the run stops accepting, and stopped
// additionally means the run was aborted, so nothing may be consumed from it any
// more — only reported.
//
// participants is the roster whose cursors gate delivery.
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
	stopped      bool
	participants []string
	inflight     int
	inflightDone chan struct{}
}

// steeringTicket identifies one accepted item together with the run that owns it,
// so a late persist callback can never mutate a later turn's item with the same id.
type steeringTicket struct {
	run *conversationSteeringRun
	id  int64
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
// the texts in acceptance order with their ids.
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

// queueConversationSteering accepts one message for the run and returns the
// pending depth plus the ticket the caller must present once its transcript row
// is written (or has failed to write).
func (s *Server) queueConversationSteering(busyKey, msg string) (int, steeringTicket, error) {
	empty := steeringTicket{}
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || !run.armed || run.closed {
		return 0, empty, locale.Errorf("This conversation is not running")
	}
	if run.pendingLocked() >= maxConversationSteeringQueue {
		return 0, empty, locale.Errorf("Too many steering messages are already queued")
	}
	run.nextID++
	item := &conversationSteeringItem{id: run.nextID, text: msg, seen: map[string]bool{}}
	run.items = append(run.items, item)
	run.history = append(run.history, item)
	if len(run.history) > maxConversationSteeringHistory {
		run.history = run.history[len(run.history)-maxConversationSteeringHistory:]
	}
	run.startPersistLocked()
	return run.pendingLocked(), steeringTicket{run: run, id: item.id}, nil
}

// readyConversationSteering publishes an accepted item once its transcript row is
// persisted. It reports false when the owning run is gone (the turn finalized, or
// a later turn took the slot), so a persisted row is never silently orphaned.
func (s *Server) readyConversationSteering(busyKey string, ticket steeringTicket) bool {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || run != ticket.run {
		return false
	}
	for _, item := range run.items {
		if item.id != ticket.id || item.ready {
			continue
		}
		item.ready = true
		run.finishPersistLocked()
		return true
	}
	return false
}

// dropConversationSteering removes an accepted item whose transcript row could not
// be written. Only a previously unready item releases an in-flight slot.
func (s *Server) dropConversationSteering(busyKey string, ticket steeringTicket) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || run != ticket.run {
		return
	}
	wasUnready := false
	for i, item := range run.items {
		if item.id != ticket.id {
			continue
		}
		wasUnready = !item.ready
		run.items = append(run.items[:i], run.items[i+1:]...)
		break
	}
	for i, item := range run.history {
		if item.id == ticket.id {
			run.history = append(run.history[:i], run.history[i+1:]...)
			break
		}
	}
	if wasUnready {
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
// a call that did not answer them, so a later participant (or the finalizer's
// undelivered report) still accounts for them. Items are matched by id.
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
// participant has not received yet.
func (s *Server) drainConversationSteering(busyKey, participant string) []string {
	texts, _ := s.drainConversationSteeringIDs(busyKey, participant)
	return texts
}

// drainConversationSteeringIDs is the drain plus the accepted item ids. A closed
// (or stopped) run yields nothing: once the window is latched, guidance can only
// be reported, never consumed.
func (s *Server) drainConversationSteeringIDs(busyKey, participant string) ([]string, []int64) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	run := s.chatSteer[busyKey]
	if run == nil || run.closed || participant == "" {
		return nil, nil
	}
	return run.takeBatch(participant)
}

// closeConversationSteering is the texts-only form of closeConversationSteeringIDs.
func (s *Server) closeConversationSteering(ctx context.Context, busyKey string, final ...string) []string {
	texts, _ := s.closeConversationSteeringIDs(ctx, busyKey, final...)
	return texts
}

// closeConversationSteeringIDs seals the turn's steerable window. A barrier call
// (no participant) always waits for in-flight transcript writes, even when a stop
// already latched the run closed. A seal call for a participant refuses to consume
// anything from a run that was closed or stopped — by entry, or by a Stop that
// lands while it waits — leaving those items for the finalizer to report.
func (s *Server) closeConversationSteeringIDs(ctx context.Context, busyKey string, final ...string) ([]string, []int64) {
	s.chatMu.Lock()
	run := s.chatSteer[busyKey]
	if run == nil {
		s.chatMu.Unlock()
		return nil, nil
	}
	if len(final) == 0 {
		// Barrier: an accepted row may still be landing; wait for it regardless of
		// whether this run was already latched closed by a stop.
		run.armed, run.closed = false, true
		s.waitInflightLocked(run)
		s.chatMu.Unlock()
		return nil, nil
	}
	if run.closed || run.stopped {
		s.chatMu.Unlock()
		return nil, nil
	}
	run.armed, run.closed = false, true
	s.waitInflightLocked(run)
	if s.chatSteer[busyKey] != run || run.stopped || ctx.Err() != nil {
		// A stop (or the finalizer) won while we waited: consume nothing, so the
		// defer reports it instead of it vanishing into a cancelled continuation.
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

// steeringTurnTracker fences the guidance a single ca.Chat call consumed. It keeps
// the ids fed into the model call in progress ("active") apart from the ids drained
// mid-call by hooks for the next call ("pending"), commits a turn's active ids when
// that turn completes, and hands back only the uncommitted ones when the call ends.
type steeringTurnTracker struct {
	mu      sync.Mutex
	active  []int64
	pending []int64
	inCall  bool
	fenced  bool
}

func (t *steeringTurnTracker) begin() {
	t.mu.Lock()
	defer t.mu.Unlock()
	// A model call is starting: ids drained mid-call before it (Stop injection,
	// blocked tools) are what it receives. Everything still active stays active —
	// it has not been answered yet, so it must survive a failure here.
	t.active = append(t.active, t.pending...)
	t.pending = nil
	t.inCall = true
}

// commit marks the ids fed into the model call that just finished as answered. It
// is called only for a clean model completion, so an aborted turn keeps them.
func (t *steeringTurnTracker) commit() {
	t.mu.Lock()
	t.active = nil
	t.mu.Unlock()
}

// end closes one run (clean or not): ids drained after this point, e.g. by the
// continuation/seal drains, belong to the next call's active set.
func (t *steeringTurnTracker) end() {
	t.mu.Lock()
	t.inCall = false
	t.mu.Unlock()
}

// noteLocked records drained ids in the set that matches the current phase; the
// caller holds t.mu.
func (t *steeringTurnTracker) noteLocked(ids []int64) {
	if len(ids) == 0 {
		return
	}
	if t.inCall {
		t.pending = append(t.pending, ids...)
	} else {
		t.active = append(t.active, ids...)
	}
}

func (t *steeringTurnTracker) fencedNow() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fenced
}

// closeAndTake fences the tracker and returns every id the call did not commit. A
// fenced tracker refuses further drains, so orphaned streaming tool goroutines
// cannot consume guidance after ca.Chat has returned.
func (t *steeringTurnTracker) closeAndTake() []int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fenced = true
	seen := make(map[int64]bool, len(t.active)+len(t.pending))
	out := make([]int64, 0, len(t.active)+len(t.pending))
	for _, id := range append(append([]int64(nil), t.active...), t.pending...) {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	t.active, t.pending = nil, nil
	return out
}

// trackedDrain is the single drain used by every steering call site: a fenced
// tracker refuses to drain (so orphaned tool goroutines cannot consume guidance
// after the call returned), and every drained id is recorded for commit/requeue.
func (s *Server) trackedDrain(busyKey, participant string, t *steeringTurnTracker) []string {
	// One critical section for fence-check, drain and recording: an orphaned tool
	// hook either completes (and its ids are visible to closeAndTake) or is
	// rejected after fencing. Lock order: state.mu -> tracker.mu -> chatMu.
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fenced {
		return nil
	}
	texts, ids := s.drainConversationSteeringIDs(busyKey, participant)
	t.noteLocked(ids)
	return texts
}

// trackedSeal is the final drain of a participant: it closes the run's steerable
// window only when it is still open and nobody stopped it while waiting.
func (s *Server) trackedSeal(ctx context.Context, busyKey, participant string, t *steeringTurnTracker) []string {
	// Same atomic contract as trackedDrain. The seal may wait for an in-flight
	// transcript write while holding t.mu; nothing that needs t.mu holds chatMu.
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fenced {
		return nil
	}
	texts, ids := s.closeConversationSteeringIDs(ctx, busyKey, participant)
	t.noteLocked(ids)
	return texts
}

// latchStopLocked marks the run stopped and closed without deleting it: the turn's
// defer is the single owner that drains it (and reports), so a stop leaves the
// state in place while the run exists. Only guidance whose transcript row is
// already persisted can be reported.
func (s *Server) latchStopLocked(busyKey string) int {
	run := s.chatSteer[busyKey]
	if run == nil {
		return 0
	}
	run.armed, run.closed, run.stopped = false, true, true
	return run.pendingReadyLocked()
}

// deleteSteeringLocked drops a run's state outright. Only used when no run exists
// to drain it; a live run is deleted by its own finalizer.
func (s *Server) deleteSteeringLocked(busyKey string) {
	delete(s.chatSteer, busyKey)
}

// stopConversationSteering is the turn finalizer's drain: it stops the run, waits
// for in-flight transcript writes, deletes the state and reports guidance no
// participant ever received. Items whose row was never persisted are not reported.
func (s *Server) stopConversationSteering(busyKey string) []string {
	s.chatMu.Lock()
	run := s.chatSteer[busyKey]
	if run == nil {
		s.chatMu.Unlock()
		return nil
	}
	run.armed, run.closed, run.stopped = false, true, true
	s.waitInflightLocked(run)
	if s.chatSteer[busyKey] != run {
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
	queued, ticket, err := s.queueConversationSteering(busyKey, msg)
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
		s.dropConversationSteering(busyKey, ticket)
		log.Printf(locale.Text(responseLanguage(w), "[conv %d] append steering failed: %v"), c.ID, err)
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !s.readyConversationSteering(busyKey, ticket) {
		// The run finalized while this row was being written: the guidance is
		// persisted but no participant can receive it, so it is reported here
		// instead of being acknowledged as delivered.
		notice := locale.Text(responseLanguage(w), "%d steering message(s) could not be delivered because the run ended first.", 1)
		_, _ = pg.AppendConvActivity(c.ID, db.Activity{Worker: c.AgentKey, Kind: "text", IsError: true,
			Summary: notice, Detail: notice})
		writeErr(w, http.StatusConflict, locale.Text(responseLanguage(w), "This conversation is not running"))
		return
	}
	_ = pg.TouchConversation(c.ID)
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "steering", "queued": queued})
}
