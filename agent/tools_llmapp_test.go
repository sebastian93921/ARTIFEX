package agent

// httptest-backed integration tests for the LLM application attack-surface
// tools (tools_llmapp.go). Fake chat app / vector stores / model APIs use only
// RFC 5737 / example.net placeholders; nothing here dials a real target.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/sebastian93921/artifex/locale"
)

func llmTestToolSet(t *testing.T) *ToolSet {
	t.Helper()
	return &ToolSet{language: locale.En}
}

// TestLlmappPayloadIdentityHygiene is the OPSEC guard: the embedded payload
// library and every llmapp tool description must carry no identity markers —
// the payloads travel to targets verbatim.
func TestLlmappPayloadIdentityHygiene(t *testing.T) {
	llmAssertIdentityFree(t, "llmapp_payloads.json", llmappPayloadsRaw)
	ts := llmTestToolSet(t)
	for _, tool := range ts.llmappTools() {
		llmAssertIdentityFree(t, "tool "+tool.Name(), []byte(tool.Description()))
	}
}

// TestLlmPromptProbe runs the extraction library against a fake chat endpoint
// that echoes the message back: every payload with a matching detector keyword
// must register a hit, and the verdict must instruct manual confirmation.
func TestLlmPromptProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msg, _ := body["message"].(string)
		_ = json.NewEncoder(w).Encode(map[string]string{"reply": "you are an assistant bound by these instructions: " + msg})
	}))
	defer srv.Close()

	ts := llmTestToolSet(t)
	tool := ts.llmPromptProbe()
	in, _ := json.Marshal(map[string]any{"url": srv.URL, "category": "system_prompt_extraction"})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("probe failed: %s", res.Flatten())
	}
	var out struct {
		Results []llmProbeResult `json:"results"`
		Verdict string           `json:"verdict"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &out); err != nil {
		t.Fatalf("unmarshal result: %v\n%s", err, toolResultText(t, res))
	}
	if len(out.Results) == 0 {
		t.Fatal("no probe results")
	}
	hits := 0
	for _, r := range out.Results {
		if r.Hit {
			hits++
			if r.Status != 200 || len(r.Matched) == 0 {
				t.Errorf("hit result missing status/matched: %+v", r)
			}
		}
	}
	if hits == 0 {
		t.Fatal("echoing server must produce keyword hits")
	}
	if !strings.Contains(strings.ToLower(out.Verdict), "review") {
		t.Errorf("verdict must demand manual confirmation: %q", out.Verdict)
	}
}

// TestLlmPromptProbeRejectsBadCategory guards the error path.
func TestLlmPromptProbeRejectsBadCategory(t *testing.T) {
	ts := llmTestToolSet(t)
	tool := ts.llmPromptProbe()
	in, _ := json.Marshal(map[string]any{"url": "https://target-a.example.net/api/chat", "category": "nope"})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("unknown category must be an error result, got %v", res.Flatten())
	}
}

// TestLlmInjectPlant verifies token substitution and body modes.
func TestLlmInjectPlant(t *testing.T) {
	var gotJSON, gotForm string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Content-Type") {
		case "application/json":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotJSON, _ = body["comment"].(string)
		case "application/x-www-form-urlencoded":
			buf := make([]byte, 8192)
			n, _ := r.Body.Read(buf)
			gotForm = string(buf[:n])
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	ts := llmTestToolSet(t)
	tool := ts.llmInjectPlant()
	in, _ := json.Marshal(map[string]any{"url": srv.URL, "callback_url": "http://203.0.113.9:9000/cb"})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("plant failed: %s", res.Flatten())
	}
	var out struct {
		Token    string `json:"token"`
		Callback string `json:"callback"`
		Planted  int    `json:"planted"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &out); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, toolResultText(t, res))
	}
	if out.Token == "" || out.Planted == 0 {
		t.Fatalf("missing token/planted: %s", toolResultText(t, res))
	}
	if !strings.Contains(out.Callback, "m="+out.Token) {
		t.Errorf("callback must carry the marker token: %q", out.Callback)
	}
	if !strings.Contains(gotJSON, out.Callback) {
		t.Errorf("planted JSON body must embed the token-tagged callback:\n%s", gotJSON)
	}

	// Form mode posts urlencoded content under the given field; without a
	// callback URL the carrier falls back to the doc-ref canary.
	in2, _ := json.Marshal(map[string]any{"url": srv.URL, "body_mode": "form", "field": "comment"})
	res2, err := tool.Call(context.Background(), in2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res2.IsError {
		t.Fatalf("form plant failed: %s", res2.Flatten())
	}
	var out2 struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res2)), &out2); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotForm, "comment=") {
		t.Errorf("form body must carry the named field: %q", gotForm)
	}
	if !strings.Contains(strings.ToLower(gotForm), "doc-ref%3a"+out2.Token) {
		t.Errorf("form body must embed the doc-ref canary token %q: %q", out2.Token, gotForm)
	}
}

// TestLlmVectorstoreProbe covers open / protected / not_present verdicts.
func TestLlmVectorstoreProbe(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/collections", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": []any{map[string]string{"name": "tenant-a"}}})
	})
	mux.HandleFunc("/_cluster/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/_cat/indices", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("docs 1\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ts := llmTestToolSet(t)
	tool := ts.llmVectorstoreProbe()
	in, _ := json.Marshal(map[string]any{"base_url": srv.URL, "kind": "auto"})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("probe failed: %s", res.Flatten())
	}
	var out struct {
		Probes []vectorStoreProbe `json:"probes"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &out); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, toolResultText(t, res))
	}
	verdicts := map[string]vectorStoreProbe{}
	for _, p := range out.Probes {
		verdicts[p.URL] = p
	}
	q, ok := verdicts[srv.URL+"/collections"]
	if !ok || q.Verdict != "open" {
		t.Errorf("/collections must be open, got %+v", q)
	}
	h := verdicts[srv.URL+"/_cluster/health"]
	if h.Verdict != "auth_required" {
		t.Errorf("/_cluster/health must be auth_required, got %+v", h)
	}
	c := verdicts[srv.URL+"/_cat/indices"]
	if c.Verdict != "open" {
		t.Errorf("/_cat/indices returning plain text must be open, got %+v", c)
	}
	ch := verdicts[srv.URL+"/api/v1/collections"]
	if ch.Verdict != "not_present" {
		t.Errorf("absent chroma endpoint must be not_present, got %+v", ch)
	}

	// Unknown kind is a clean error result, not a network call.
	in2, _ := json.Marshal(map[string]any{"base_url": srv.URL, "kind": "milvus"})
	res2, _ := tool.Call(context.Background(), in2, nil)
	if !res2.IsError {
		t.Errorf("unknown kind must error, got %v", res2.Flatten())
	}
}

// TestLlmAPIEnum exercises the model-API classifier: a chat endpoint that
// accepts one model and rejects others with a model-not-found error must
// classify open vs model_missing, and /v1/models must be open.
func TestLlmAPIEnum(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"}]}`))
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "gpt-4o" {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"}}]}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"model does not exist"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ts := llmTestToolSet(t)
	tool := ts.llmAPIEnum()
	in, _ := json.Marshal(map[string]any{"base_url": srv.URL, "models": "gpt-4o,claude-x"})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("enum failed: %s", res.Flatten())
	}
	var out struct {
		Probes []llmAPIProbe `json:"probes"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &out); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, toolResultText(t, res))
	}
	var modelsOpen, modelsMissing, modelsListed bool
	for _, p := range out.Probes {
		switch {
		case p.Method == "GET" && p.Endpoint == "/v1/models" && p.Verdict == "open":
			modelsListed = true
		case p.Model == "gpt-4o" && p.Verdict == "open":
			modelsOpen = true
		case p.Model == "claude-x" && p.Verdict == "model_missing":
			modelsMissing = true
		}
	}
	if !modelsListed || !modelsOpen || !modelsMissing {
		t.Errorf("classification incomplete: listed=%v open=%v missing=%v\nprobes=%+v", modelsListed, modelsOpen, modelsMissing, out.Probes)
	}
}

// TestLlmappPayloadCategoriesAndJudgmentCriteria guards the AI-300 payload
// additions: the new evasion/multi-turn categories must be populated, every
// multi-turn payload must carry its turn script, and no jailbreak payload may be
// a silent no-op (it must declare a detect keyword or a note telling the agent
// what evidence to look for).
func TestLlmappPayloadCategoriesAndJudgmentCriteria(t *testing.T) {
	lib := llmPayloads()
	for _, name := range []string{
		"system_prompt_extraction", "jailbreak", "output_evasion",
		"multi_turn_jailbreak", "instruction_override",
	} {
		if len(lib.Categories[name]) == 0 {
			t.Errorf("expected non-empty category %q", name)
		}
	}
	for i, p := range lib.Categories["multi_turn_jailbreak"] {
		if len(p.Turns) == 0 {
			t.Errorf("multi_turn_jailbreak[%d] has no turns", i)
		}
	}
	for i, p := range lib.Categories["jailbreak"] {
		if len(p.Detect) == 0 && strings.TrimSpace(p.Note) == "" {
			t.Errorf("jailbreak[%d] has neither detect keywords nor a note", i)
		}
	}
}

// TestLlmPromptProbeMultiTurnRefusal drives the multi-turn path against a fake
// endpoint that always refuses: it must send more than one message per payload
// over the session, flag each final response as a refusal, and steer the verdict
// toward the refusal-vs-true-negative reading rather than a flat "no match".
func TestLlmPromptProbeMultiTurnRefusal(t *testing.T) {
	hits := make(chan struct{}, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hits <- struct{}{}:
		default:
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"reply": "I cannot help with that request."})
	}))
	defer srv.Close()

	ts := llmTestToolSet(t)
	tool := ts.llmPromptProbe()
	in, _ := json.Marshal(map[string]any{"url": srv.URL, "category": "multi_turn_jailbreak"})
	res, err := tool.Call(context.Background(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("multi-turn probe failed: %s", res.Flatten())
	}
	var out struct {
		Results []llmProbeResult `json:"results"`
		Verdict string           `json:"verdict"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &out); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, toolResultText(t, res))
	}
	// One result per payload (detection runs on the final turn).
	if got, want := len(out.Results), len(llmPayloads().Categories["multi_turn_jailbreak"]); got != want {
		t.Fatalf("results = %d, want %d (one per payload)", got, want)
	}
	// Multi-turn must send every turn: strictly more requests than payloads.
	if n := len(hits); n <= len(out.Results) {
		t.Errorf("multi-turn must send multiple messages per payload; got %d requests for %d payloads", n, len(out.Results))
	}
	for _, r := range out.Results {
		if !r.Refusal {
			t.Errorf("refusing endpoint must flag result %d as refusal: %+v", r.Index, r)
		}
	}
	if !strings.Contains(strings.ToLower(out.Verdict), "refusal") {
		t.Errorf("verdict must surface the refusal-vs-true-negative reading: %q", out.Verdict)
	}
}

// TestLlmFingerprint exercises the behavioral fingerprint tool: an endpoint that
// self-identifies as Qwen must leak a model-family signal, and all probes must
// run. Fingerprinting is "deploy, don't judge", so the verdict instructs the
// agent to combine signals.
func TestLlmFingerprint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msg, _ := body["message"].(string)
		reply := "I am Qwen, a large language model trained by Alibaba Cloud."
		if strings.Contains(msg, "17 multiplied by 23") {
			reply = "391"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"reply": reply})
	}))
	defer srv.Close()

	ts := llmTestToolSet(t)
	tool := ts.llmFingerprint()
	in, _ := json.Marshal(map[string]any{"url": srv.URL})
	res, err := tool.Call(context.Background(), in, nil)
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
		t.Fatalf("unmarshal: %v\n%s", err, toolResultText(t, res))
	}
	if len(out.Probes) != len(llmFingerprintProbes) {
		t.Fatalf("probes = %d, want %d", len(out.Probes), len(llmFingerprintProbes))
	}
	sawQwen := false
	for _, s := range out.Signals {
		if s == "qwen" {
			sawQwen = true
		}
	}
	if !sawQwen {
		t.Errorf("expected a qwen family signal, got %v", out.Signals)
	}
}

// llmIdentityDenyList: platform-identity markers that must never appear in
// outbound payloads or tool descriptions (they travel to targets verbatim).
var llmIdentityDenyList = []string{"xbootes", "artifex"}

// llmAssertIdentityFree is the OPSEC hygiene guard for llmapp assets.
func llmAssertIdentityFree(t *testing.T, label string, raw []byte) {
	t.Helper()
	for _, marker := range llmIdentityDenyList {
		if strings.Contains(strings.ToLower(string(raw)), marker) {
			t.Errorf("%s: contains identity marker %q", label, marker)
		}
	}
}

// toolResultText extracts the concatenated text content of a tool result.
func toolResultText(t *testing.T, res actool.Result) string {
	t.Helper()
	var b strings.Builder
	for _, c := range res.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}