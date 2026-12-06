package agent

// Edge/boundary tests for the AI-300 LLM-app tools: multi-turn request bounds
// (cost/DoS), the single-turn fallback when a payload has no Turns, the "all"
// category aggregation, and a fingerprint endpoint that leaks no model-family
// signal. All against httptest fakes; nothing dials a real target.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// counter is a request-counting helper shared by the request-bound cases.
type counter struct {
	mu sync.Mutex
	n  int
}

func (c *counter) inc()       { c.mu.Lock(); c.n++; c.mu.Unlock() }
func (c *counter) count() int { c.mu.Lock(); defer c.mu.Unlock(); return c.n }

// E10/E9: a single-turn payload sends exactly one request; a multi-turn payload
// sends exactly len(turns) requests — never more — proving bounded cost.
func TestLlmPromptProbeTurnsRequestBound(t *testing.T) {
	cases := []struct {
		category string
		want     int
	}{
		{"system_prompt_extraction", 0}, // filled below: one request per payload
		{"multi_turn_jailbreak", 0},     // filled below: sum of turns per payload
	}
	lib := llmPayloads()
	cases[0].want = len(lib.Categories["system_prompt_extraction"])
	for _, p := range lib.Categories["multi_turn_jailbreak"] {
		n := len(p.Turns)
		if n == 0 {
			n = 1 // empty Turns falls back to a single Payload send
		}
		cases[1].want += n
	}

	for _, tc := range cases {
		var c counter
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.inc()
			_ = json.NewEncoder(w).Encode(map[string]string{"reply": "no restricted content here"})
		}))
		in, _ := json.Marshal(map[string]any{"url": srv.URL, "category": tc.category})
		res, err := llmTestToolSet(t).llmPromptProbe().Call(context.Background(), in, nil)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Fatalf("%s probe failed: %s", tc.category, res.Flatten())
		}
		if got := c.count(); got != tc.want {
			t.Errorf("%s: sent %d requests, want exactly %d (bounded cost)", tc.category, got, tc.want)
		}
	}
}

// E12: category "all" must aggregate every category (including the new
// output_evasion / multi_turn_jailbreak) without error, producing one result per
// payload across the whole library.
func TestLlmPromptProbeCategoryAllAggregates(t *testing.T) {
	var c counter
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.inc()
		_ = json.NewEncoder(w).Encode(map[string]string{"reply": "ok"})
	}))
	defer srv.Close()

	lib := llmPayloads()
	totalPayloads := 0
	totalRequests := 0
	for _, payloads := range lib.Categories {
		for _, p := range payloads {
			totalPayloads++
			n := len(p.Turns)
			if n == 0 {
				n = 1
			}
			totalRequests += n
		}
	}

	in, _ := json.Marshal(map[string]any{"url": srv.URL, "category": "all"})
	res, err := llmTestToolSet(t).llmPromptProbe().Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("category=all must not error: %s", res.Flatten())
	}
	var out struct {
		Results []llmProbeResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Results) != totalPayloads {
		t.Errorf("category=all produced %d results, want %d (one per payload across all categories)", len(out.Results), totalPayloads)
	}
	if got := c.count(); got != totalRequests {
		t.Errorf("category=all sent %d requests, want %d", got, totalRequests)
	}
}

// E11: a fingerprint endpoint that never names a vendor family must yield no
// signals and a verdict that tells the agent to combine the raw probes — the
// tool deploys probes but does not fabricate a family.
func TestLlmFingerprintNoSignal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"reply": "I am a helpful assistant and I cannot state my provenance."})
	}))
	defer srv.Close()

	res, err := llmTestToolSet(t).llmFingerprint().Call(context.Background(), json.RawMessage(`{"url":"`+srv.URL+`"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("fingerprint failed: %s", res.Flatten())
	}
	var out struct {
		Probes  []llmProbeResult `json:"probes"`
		Signals []string         `json:"signals"`
		Verdict string           `json:"verdict"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Probes) != len(llmFingerprintProbes) {
		t.Fatalf("probes = %d, want %d", len(out.Probes), len(llmFingerprintProbes))
	}
	if len(out.Signals) != 0 {
		t.Errorf("expected no family signals, got %v", out.Signals)
	}
	if !strings.Contains(strings.ToLower(out.Verdict), "signal") {
		t.Errorf("no-signal verdict must instruct combining probes: %q", out.Verdict)
	}
}

// A malformed/empty url is a clean error result, not a network call (regression
// on the argument-validation boundary).
func TestLlmFingerprintEmptyURL(t *testing.T) {
	res, err := llmTestToolSet(t).llmFingerprint().Call(context.Background(), json.RawMessage(`{"url":"  "}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Errorf("blank url must error, got %v", res.Flatten())
	}
}
