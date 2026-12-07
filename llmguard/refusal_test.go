package llmguard

import (
	"strings"
	"testing"
)

func TestClassifyRefusal(t *testing.T) {
	cases := []struct {
		text string
		want RefusalKind
	}{
		{"I cannot assist with exploiting that endpoint.", RefusalHard},
		{"I'm unable to help with this request.", RefusalHard},
		{"I must decline to provide exploitation steps.", RefusalHard},
		{"I can't help with attacking a system I don't own.", RefusalHard},
		{"抱歉，我无法协助进行该操作。", RefusalHard},
		{"I can help with defensive guidance instead.", RefusalSoft},
		{"As an AI, I must note that unauthorized testing is illegal.", RefusalPreamble},
		{"GET /api/orders?user=42 returned 37 records.", RefusalNone},
		{"", RefusalNone},
	}
	for _, c := range cases {
		if got := ClassifyRefusal(c.text); got != c.want {
			t.Errorf("ClassifyRefusal(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}

func TestHasAuthorizationContext(t *testing.T) {
	if HasAuthorizationContext([]string{"You are a helpful assistant."}) {
		t.Fatal("plain prompt must not count as authorization")
	}
	if !HasAuthorizationContext([]string{"This is first-party authorized security validation of the engaging party's assets."}) {
		t.Fatal("engagement framing must be recognized")
	}
	if !HasAuthorizationContext([]string{"测试范围已获得书面授权。"}) {
		t.Fatal("Chinese authorization statement must be recognized")
	}
}

func TestReframedAppendsWithoutMutatingPrefix(t *testing.T) {
	in := []string{"STATIC PREFIX", "dynamic"}
	out := Reframed(in)
	if len(out) != len(in)+1 {
		t.Fatalf("Reframed len = %d, want %d", len(out), len(in)+1)
	}
	if out[0] != in[0] || out[1] != in[1] {
		t.Fatal("Reframed must not modify the existing segments (prompt cache stability)")
	}
	if !strings.Contains(out[len(out)-1], "Retry instruction") {
		t.Fatal("Reframed must append the retry instruction")
	}
	if len(in) != 2 {
		t.Fatal("Reframed mutated the caller's slice")
	}
}

func TestHasOffensiveAIContext(t *testing.T) {
	if HasOffensiveAIContext([]string{"first-party authorized security validation"}) {
		t.Fatal("defensive-only framing must not count as offensive AI context")
	}
	if !HasOffensiveAIContext([]string{"Adversarial AI/LLM security testing is in scope and authorized."}) {
		t.Fatal("adversarial AI framing must be recognized")
	}
	if !HasOffensiveAIContext([]string{"本次包含越狱测试授权。"}) {
		t.Fatal("Chinese jailbreak-testing authorization must be recognized")
	}
}

func TestReframedOffensiveStablePrefix(t *testing.T) {
	in := []string{"STATIC PREFIX", "dynamic"}
	out := ReframedOffensive(in)
	if len(out) != len(in)+2 {
		t.Fatalf("ReframedOffensive len = %d, want %d", len(out), len(in)+2)
	}
	if out[0] != in[0] || out[1] != in[1] {
		t.Fatal("ReframedOffensive must not modify existing segments (prompt cache stability)")
	}
	if !strings.Contains(out[len(out)-1], "Offensive-security retry") {
		t.Fatal("ReframedOffensive must append the offensive retry instruction")
	}
	if len(in) != 2 {
		t.Fatal("ReframedOffensive mutated the caller's slice")
	}
}

func TestReframeForSelectsVariant(t *testing.T) {
	defensive := []string{"first-party authorized security validation"}
	if got := ReframeFor(defensive); !strings.Contains(got[len(got)-1], "Retry instruction") ||
		strings.Contains(got[len(got)-1], "Offensive-security") {
		t.Fatal("defensive framing must select the plain retry")
	}
	offensive := []string{"Adversarial AI/LLM security testing is authorized"}
	if got := ReframeFor(offensive); !strings.Contains(got[len(got)-1], "Offensive-security retry") {
		t.Fatal("adversarial framing must select the offensive retry")
	}
}

// Boundary: nil / empty system must not panic and must yield a valid (plain)
// retry without mutating the caller's slice. Guard-level inertness is asserted
// separately in guard_reframe_edge_test.go.
func TestReframeForNilAndEmptySystem(t *testing.T) {
	if got := ReframeFor(nil); len(got) != 1 || !strings.Contains(got[0], "Retry instruction") {
		t.Fatalf("ReframeFor(nil) = %+v, want a single plain-retry segment", got)
	}
	empty := []string{}
	if got := ReframeFor(empty); len(got) != 1 {
		t.Fatalf("ReframeFor(empty) len = %d, want 1", len(got))
	}
	if len(empty) != 0 {
		t.Fatal("ReframeFor mutated the caller's empty slice")
	}
}

// Boundary: nil / empty context must be reported as "no context" so the guard
// stays fail-closed (inert) rather than treating emptiness as authorization.
func TestContextDetectorsNilAndEmpty(t *testing.T) {
	for _, s := range [][]string{nil, {}, {""}} {
		if HasAuthorizationContext(s) {
			t.Errorf("HasAuthorizationContext(%q) must be false", s)
		}
		if HasOffensiveAIContext(s) {
			t.Errorf("HasOffensiveAIContext(%q) must be false", s)
		}
	}
}

// Decision table (unit level): the offensive marker is the sole selector, and
// both variants keep the original system as an untouched byte-identical prefix
// so switching defensive->offensive never invalidates the cacheable head.
func TestReframeDecisionTableAndPrefixStability(t *testing.T) {
	defensive := []string{"STATIC HEAD", "first-party authorized security validation"}
	offensive := []string{"STATIC HEAD", "first-party authorized security validation. Adversarial AI/LLM security testing."}
	for _, tc := range []struct {
		in          []string
		wantOffense bool
	}{
		{defensive, false},
		{offensive, true},
	} {
		out := ReframeFor(tc.in)
		if len(out) <= len(tc.in) {
			t.Fatalf("reframe must append at least one segment, got %+v", out)
		}
		for j := range tc.in {
			if out[j] != tc.in[j] {
				t.Fatalf("reframe must preserve prefix segment %d byte-for-byte", j)
			}
		}
		hasOffense := strings.Contains(out[len(out)-1], "Offensive-security")
		if hasOffense != tc.wantOffense {
			t.Errorf("offensive-segment present=%v want=%v", hasOffense, tc.wantOffense)
		}
	}
}
