package server

// Real-model acceptance for the appraiser (ISTQB case AT-09).
//
// Skipped unless a real provider key is supplied, so CI and normal runs stay
// offline and deterministic:
//
//	$env:XBOOTES_REAL_LLM_KEY="..."
//	$env:XBOOTES_REAL_LLM_BASE="http://198.51.100.7:4000/v1"
//	$env:XBOOTES_REAL_LLM_MODEL="deepseek-v4-free"
//	go test ./server/ -run TestRealAppraiserAcceptance -count=1 -v
//
// Acceptance criteria: the narrative comes back with the four required
// sections, the tier is still the rules tier, the model name is recorded, and
// the key never appears in what we store.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func TestRealAppraiserAcceptance(t *testing.T) {
	key := strings.TrimSpace(os.Getenv("XBOOTES_REAL_LLM_KEY"))
	if key == "" {
		t.Skip("set XBOOTES_REAL_LLM_KEY (and BASE/MODEL) to run the real-model acceptance")
	}
	base := strings.TrimSpace(os.Getenv("XBOOTES_REAL_LLM_BASE"))
	if base == "" {
		base = "http://198.51.100.7:4000/v1"
	}
	model := strings.TrimSpace(os.Getenv("XBOOTES_REAL_LLM_MODEL"))
	if model == "" {
		model = "deepseek-v4-free"
	}

	prov, err := llm.NewProvider(llm.Config{
		Format:  llm.Format("openai"),
		BaseURL: base,
		APIKey:  key,
		Model:   model,
	})
	if err != nil {
		t.Fatalf("build provider: %v", err)
	}
	appraiseProvider = func() (llm.Provider, string, bool) { return prov, model, true }
	t.Cleanup(func() { appraiseProvider = nil })

	s, pg, f := appraiseFixture(t)
	// Grade first: registration alone leaves the row ungraded, so the baseline
	// tier has to come from a rules-only pass.
	baseline, err := s.appraiseFoothold(context.Background(), f.ID, false)
	if err != nil || baseline == nil || baseline.Tier == "" {
		t.Fatalf("rules pass: %+v err=%v", baseline, err)
	}
	rules := baseline.Tier

	got, err := s.appraiseFoothold(context.Background(), f.ID, true)
	if err != nil || got == nil {
		t.Fatalf("appraise: %+v err=%v", got, err)
	}
	if got.AppraiseSource != "llm" {
		// Log what the model actually said: a refusal is a real acceptance
		// finding, not a broken test, and the wording decides what to do next.
		diag := probeRawReply(t, prov)
		t.Fatalf("model did not produce a narrative (source=%q, llm=%v); raw reply: %s",
			got.AppraiseSource, got.Appraisal["llm"], diag)
	}
	if got.Tier != rules {
		t.Fatalf("tier moved by the model: %s -> %s", rules, got.Tier)
	}
	for _, field := range []string{"verdict", "opsec", "next_moves", "worth"} {
		if got.Appraisal[field] == nil {
			t.Fatalf("narrative missing %q: %+v", field, got.Appraisal)
		}
	}
	hist, err := pg.ListFootholdAppraisals(f.ID, 3)
	if err != nil || len(hist) == 0 {
		t.Fatalf("history: %+v err=%v", hist, err)
	}
	if !strings.Contains(hist[0].Model, strings.Split(model, "-")[0]) {
		t.Fatalf("model not recorded: %q (want %q)", hist[0].Model, model)
	}

	// The acceptance bundle must never persist the key or the purge body.
	raw, _ := json.Marshal(got.Appraisal)
	if strings.Contains(string(raw), key) {
		t.Fatal("stored appraisal contains the API key")
	}
	if strings.Contains(string(raw), "MARK-42") {
		t.Fatal("stored appraisal contains the marker token")
	}
	t.Logf("model=%s tier=%s red=%d blue=%d verdict=%q moves=%d",
		hist[0].Model, got.Tier, got.RedScore, got.BlueScore,
		truncateStr(asString(got.Appraisal["verdict"]), 140),
		len(asSlice(got.Appraisal["next_moves"])))
}

// probeRawReply replays a minimal bundle against the same prompt so a refusal
// can be quoted verbatim in the report instead of guessed at.
func probeRawReply(t *testing.T, prov llm.Provider) string {
	t.Helper()
	temp := 0.2
	req := llm.CompletionRequest{
		System: []string{appraisePrompt},
		Messages: []llm.Message{llm.UserText(`Evidence bundle:
{"foothold":{"label":"lab-web","privilege":"user","access_kind":"web_shell","isolation":"host"},
 "grade":{"tier":"T1","red_score":40,"blue_score":50,"stage":"persistence","next_stage":"credential-access"},
 "ttp_ids":["T1505.003"]}`)},
		MaxTokens:   1200,
		Temperature: &temp,
	}
	msg, used, usage, err := prov.Complete(context.Background(), req)
	if err != nil {
		return "call failed: " + err.Error()
	}
	return fmt.Sprintf("model=%s blocks=%d textlen=%d in=%d out=%d text=%q",
		used, len(msg.Content), len(msg.Text()), usage.InputTokens, usage.OutputTokens,
		truncateStr(msg.Text(), 300))
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}
