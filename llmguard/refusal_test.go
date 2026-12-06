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
