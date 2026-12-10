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

func (s *Server) queueConversationSteering(busyKey, msg string) (int, error) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	if !s.chatBusy[busyKey] {
		return 0, locale.Errorf("This conversation is not running")
	}
	if s.chatSteer == nil {
		s.chatSteer = map[string][]string{}
	}
	if len(s.chatSteer[busyKey]) >= maxConversationSteeringQueue {
		return 0, locale.Errorf("Too many steering messages are already queued")
	}
	s.chatSteer[busyKey] = append(s.chatSteer[busyKey], msg)
	return len(s.chatSteer[busyKey]), nil
}

func (s *Server) drainConversationSteering(busyKey string) (string, bool) {
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	queue := s.chatSteer[busyKey]
	if len(queue) == 0 {
		return "", false
	}
	msg := queue[0]
	if len(queue) == 1 {
		delete(s.chatSteer, busyKey)
	} else {
		s.chatSteer[busyKey] = queue[1:]
	}
	return msg, true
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
	queued, err := s.queueConversationSteering(s.convBusyKey(c.ID), msg)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	ua := userActivityWithAttachments(c.AgentKey, msg, nil)
	ua.Summary = firstLine("Steering: "+msg, 200)
	ua.Detail = msg
	if _, err := pg.AppendConvActivity(c.ID, ua); err != nil {
		log.Printf(locale.Text(responseLanguage(w), "[conv %d] append steering failed: %v"), c.ID, err)
	}
	_ = pg.TouchConversation(c.ID)
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "steering", "queued": queued})
}
