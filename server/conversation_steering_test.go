package server

import "testing"

func TestConversationSteeringQueue(t *testing.T) {
	s := &Server{chatBusy: map[string]bool{"conv-1": true}}
	if _, err := s.queueConversationSteering("conv-1", "focus on evidence"); err != nil {
		t.Fatal(err)
	}
	msg, ok := s.drainConversationSteering("conv-1")
	if !ok || msg != "focus on evidence" {
		t.Fatalf("unexpected drain: %q %v", msg, ok)
	}
	if _, ok := s.drainConversationSteering("conv-1"); ok {
		t.Fatal("queue should be empty")
	}
	for i := 0; i < maxConversationSteeringQueue; i++ {
		if _, err := s.queueConversationSteering("conv-1", "next"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.queueConversationSteering("conv-1", "overflow"); err == nil {
		t.Fatal("expected bounded queue rejection")
	}
	delete(s.chatBusy, "conv-1")
	if _, err := s.queueConversationSteering("conv-1", "too late"); err == nil {
		t.Fatal("expected idle conversation rejection")
	}
}
