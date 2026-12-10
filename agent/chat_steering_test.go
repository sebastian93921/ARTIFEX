package agent

import (
	"context"
	"strings"
	"testing"
)

func steeringDrain(messages ...string) func() (string, bool) {
	return func() (string, bool) {
		if len(messages) == 0 {
			return "", false
		}
		msg := messages[0]
		messages = messages[1:]
		return msg, true
	}
}

func TestChatSteeringInterruptsNextTool(t *testing.T) {
	h := chatSteeringHooks{drain: steeringDrain("focus on existing evidence")}
	blocked, msg, _ := h.PreToolUse(context.Background(), "Bash", nil)
	if !blocked || !strings.Contains(msg, "focus on existing evidence") || !strings.Contains(msg, "not executed") {
		t.Fatalf("unexpected steering result: %v %q", blocked, msg)
	}
	blocked, _, _ = h.PreToolUse(context.Background(), "Bash", nil)
	if blocked {
		t.Fatal("drained steering must not block a second tool")
	}
}

func TestChatSteeringContinuesBeforeNaturalStop(t *testing.T) {
	h := chatSteeringHooks{drain: steeringDrain("summarize instead")}
	prevent, messages, _ := h.Stop(context.Background(), nil)
	if prevent || len(messages) != 1 || !strings.Contains(messages[0], "summarize instead") {
		t.Fatalf("unexpected stop steering: %v %#v", prevent, messages)
	}
}
