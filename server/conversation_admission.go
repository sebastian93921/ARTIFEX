package server

import "sync"

// chatCleaningByServer lazily stores the conversations whose workspace cleanup
// currently holds admission, keyed by the owning server. The outer map is
// protected by chatCleaningMu; every inner read and write happens under that
// server's chatMu, so "is a run active?" and "is cleanup active?" are one atomic
// decision for send, trigger, retest and cleanup callers.
var (
	chatCleaningMu       sync.Mutex
	chatCleaningByServer = map[*Server]map[string]bool{}
)

// cleaningMapLocked returns this server's cleaning set. Callers must hold chatMu.
func (s *Server) cleaningMapLocked() map[string]bool {
	chatCleaningMu.Lock()
	defer chatCleaningMu.Unlock()
	m := chatCleaningByServer[s]
	if m == nil {
		m = map[string]bool{}
		chatCleaningByServer[s] = m
	}
	return m
}

// admitConversationRun claims the conversation's single in-flight run. It fails
// while a run is already active or a workspace cleanup holds the conversation.
func (s *Server) admitConversationRun(busyKey string) bool {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	if s.chatBusy[busyKey] || s.cleaningMapLocked()[busyKey] {
		return false
	}
	if s.chatBusy == nil {
		s.chatBusy = map[string]bool{}
	}
	s.chatBusy[busyKey] = true
	// A claim starts a fresh run: any steering state left by an interrupted turn
	// must never reach the new one.
	delete(s.chatSteer, busyKey)
	return true
}

// releaseConversationRun clears the in-flight marker for a request that took
// admission but never started the turn.
func (s *Server) releaseConversationRun(busyKey string) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	delete(s.chatBusy, busyKey)
	// Admission was taken but the turn never started: drop the steerable window
	// with it so no accepted guidance (and no armed state) survives.
	delete(s.chatSteer, busyKey)
}

// beginConversationCleaning claims exclusive cleanup access to one conversation.
// It fails while a run is active or another cleanup already holds it, so cleanup
// never deletes output created by a run admitted after the cleanup started.
func (s *Server) beginConversationCleaning(busyKey string) bool {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	cleaning := s.cleaningMapLocked()
	if s.chatBusy[busyKey] || cleaning[busyKey] {
		return false
	}
	cleaning[busyKey] = true
	return true
}

// endConversationCleaning releases a cleanup admission.
func (s *Server) endConversationCleaning(busyKey string) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	cleaning := s.cleaningMapLocked()
	delete(cleaning, busyKey)
	if len(cleaning) == 0 {
		chatCleaningMu.Lock()
		delete(chatCleaningByServer, s)
		chatCleaningMu.Unlock()
	}
}
