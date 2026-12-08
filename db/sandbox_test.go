package db

import "testing"

// The transcript session key is the only run identity some helpers receive, so
// participant sessions must resolve to their conversation instead of silently
// dropping scope, and malformed suffixes must never be guessed into an id.
func TestConversationIDFromSessionParticipantSessions(t *testing.T) {
	for _, tc := range []struct {
		session string
		want    int64
	}{
		{"conv-12", 12},
		{"conv-1", 1},
		{"conv-12-p-analyst", 12},
		{"conv-12-p-retester", 12},
		{"conv-12-p-agent_2", 12},
		{"conv-12-p-a", 12},
		{"conv-12-p-", 0},
		{"conv-12-p", 0},
		{"conv-12-p-2analyst", 0},
		{"conv-12-p-Analyst", 0},
		{"conv-12-p-analyst-extra", 0},
		{"conv-12-p-analyst.beta", 0},
		{"conv-12-extra", 0},
		{"conv-12-", 0},
		{"conv-", 0},
		{"conv-0", 0},
		{"conv--1", 0},
		{"conv-12x", 0},
		{"conv- 12", 0},
		{"conv-12 ", 0},
		{"", 0},
		{"task-12", 0},
		{"conv-9223372036854775808", 0},
	} {
		if got := ConversationIDFromSession(tc.session); got != tc.want {
			t.Errorf("ConversationIDFromSession(%q) = %d, want %d", tc.session, got, tc.want)
		}
	}
}

func TestParseConversationSession(t *testing.T) {
	for _, tc := range []struct {
		session string
		wantID  int64
		wantKey string
		wantOK  bool
	}{
		{"conv-7", 7, "", true},
		{"conv-7-p-analyst", 7, "analyst", true},
		{"conv-7-p-agent_2", 7, "agent_2", true},
		{"conv-7-p-", 0, "", false},
		{"conv-7-p-analyst-more", 0, "", false},
		{"conv-7-p-2analyst", 0, "", false},
		{"conv-7-extra", 0, "", false},
		{"conv-7-", 0, "", false},
		{"conv-0", 0, "", false},
		{"conv-", 0, "", false},
		{"", 0, "", false},
		{"conv-7-p-analyst-p-extra", 0, "", false},
	} {
		id, key, ok := ParseConversationSession(tc.session)
		if id != tc.wantID || key != tc.wantKey || ok != tc.wantOK {
			t.Errorf("ParseConversationSession(%q) = (%d, %q, %v), want (%d, %q, %v)",
				tc.session, id, key, ok, tc.wantID, tc.wantKey, tc.wantOK)
		}
	}
}
