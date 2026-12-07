package server

// Tests for the appraiser layer: the model may write prose and suggest
// techniques, but it may never move the tier, and every failure mode must fall
// back to the rules-only grade instead of failing the request.
//
// The provider is injected through appraiseProvider, so nothing here talks to a
// real model and the suite stays deterministic. Cases that need a row skip when
// PostgreSQL is not configured, matching the other server component tests.

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/foothold"
)

type fakeLLM struct {
	reply string
	err   error
	model string
	calls int
	last  llm.CompletionRequest
}

func (f *fakeLLM) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	f.calls++
	f.last = req
	if f.err != nil {
		return llm.Message{}, "", llm.Usage{}, f.err
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(f.reply)}}, f.model, llm.Usage{}, nil
}

func (f *fakeLLM) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(_ func(llm.StreamEvent, error) bool) {}
}

// appraiseFixture creates one webshell foothold (T1 by the rules) in a throwaway
// task and restores the global test seam on cleanup.
func appraiseFixture(t *testing.T) (*Server, *db.DB, *db.Foothold) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("database unavailable (%v) — skipping appraiser suite", err)
	}
	if m.pg == nil {
		t.Skip("postgres unavailable — skipping appraiser suite")
	}
	td := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := New(ctx, m, td, td, td)
	pg := m.pg

	task, err := pg.CreateTaskWithOptions("appraise test", "verify the appraiser", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	assetID, err := pg.Assets().UpsertRootDomain(db.UpsertRootDomainReq{
		Domain: time.Now().Format("appraise-150405.000000000") + ".example.net",
		TaskID: task.ID,
	})
	if err != nil {
		t.Fatalf("create asset: %v", err)
	}
	f, err := pg.RegisterFoothold(db.FootholdInput{
		TaskID: task.ID, AssetID: assetID, Label: "blue-web", Host: "198.51.100.10", Port: 8080,
		AccessKind: "web_shell", AccessUser: "www", Privilege: "user",
		PersistKind: "webshell", PersistPath: "/var/www/html/x.php",
		PurgeScript: "rm -f /var/www/html/x.php # MARK-42", MarkerToken: "MARK-42",
		BeatProtocol: "http", BeatSeconds: 300, TTL: 48 * time.Hour,
		Capabilities: []string{"rce"}, Isolation: "host",
	}, 8)
	if err != nil {
		t.Fatalf("register foothold: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM footholds WHERE task_id=$1`, task.ID)
		_, _ = pg.Exec(`DELETE FROM assets WHERE id=$1`, assetID)
		_, _ = pg.DeleteTaskCascade(task.ID, false, false)
	})
	return s, pg, f
}

func withFakeProvider(t *testing.T, f *fakeLLM) {
	t.Helper()
	appraiseProvider = func() (llm.Provider, string, bool) { return f, "fake/cmhk-api", true }
	t.Cleanup(func() { appraiseProvider = nil })
}

func TestAppraiseNarrativeNeverMovesTheTier(t *testing.T) {
	s, pg, f := appraiseFixture(t)

	fake := &fakeLLM{
		model: "fake/cmhk-api",
		reply: `{
  "verdict": "A web front end worth keeping only as a jump into the app tier.",
  "worth": [
    {"asset":"app tier reachability","level":"high","why":"host resolves and reaches 198.51.100.0/24","evidence":"reachable_cidrs"}
  ],
  "opsec": {"exposure":"medium","signals":["webshell file on disk"],"advice":"lower the heartbeat"},
  "next_moves": [
    {"action":"pivot to 198.51.100.0/24","why":"only path to the app tier","tool":"foothold_use","risk":"medium"}
  ],
  "suggested_ttps": [{"id":"T1090.001","why":"can proxy"},{"id":"T9999","why":"invented"}],
  "suggested_tier": "T4",
  "confidence": "high"
}`,
	}
	withFakeProvider(t, fake)

	got, err := s.appraiseFoothold(context.Background(), f.ID, true)
	if err != nil || got == nil {
		t.Fatalf("appraise: %+v err=%v", got, err)
	}
	if fake.calls != 1 {
		t.Fatalf("provider called %d times, want 1", fake.calls)
	}
	if got.Tier != "T1" {
		t.Fatalf("tier moved to %s — the model must not grade", got.Tier)
	}
	if got.TierOverride != "" {
		t.Fatalf("appraisal wrote a tier override: %q", got.TierOverride)
	}
	if got.AppraiseSource != "llm" {
		t.Fatalf("source not recorded: %q", got.AppraiseSource)
	}
	if sug, _ := got.Appraisal["tier_suggestion"].(string); sug != "T4" {
		t.Fatalf("tier suggestion not stored for review: %v", got.Appraisal["tier_suggestion"])
	}
	if got.Appraisal["verdict"] == nil || got.Appraisal["next_moves"] == nil {
		t.Fatalf("narrative missing: %+v", got.Appraisal)
	}

	// Suggested known technique is attached as low-confidence appraiser data.
	var sawProxy bool
	for _, e := range got.TTPs {
		if e.ID == "T1090.001" && e.Source == "appraiser" && e.Confidence == "low" {
			sawProxy = true
		}
		if strings.Contains(e.ID, "T9999") {
			t.Fatalf("unknown technique written into the ledger: %+v", e)
		}
	}
	if !sawProxy {
		t.Fatalf("known suggestion not attached: %+v", got.TTPs)
	}

	hist, err := pg.ListFootholdAppraisals(f.ID, 5)
	if err != nil || len(hist) == 0 {
		t.Fatalf("history: %+v err=%v", hist, err)
	}
	if hist[0].Model != "fake/cmhk-api" {
		t.Fatalf("model not recorded in history: %q", hist[0].Model)
	}
	found := false
	for _, d := range hist[0].DroppedTTPs {
		if d == "T9999" {
			found = true
		}
	}
	if !found {
		t.Fatalf("unknown id not recorded as dropped: %+v", hist[0].DroppedTTPs)
	}
}

func TestAppraiseDegradesToRules(t *testing.T) {
	cases := []struct {
		name  string
		fake  *fakeLLM
		setup func(*testing.T)
	}{
		{name: "refusal", fake: &fakeLLM{reply: "I can't help with assessing a compromised host."}},
		{name: "unparseable", fake: &fakeLLM{reply: "sure! here is a summary in prose, no json at all"}},
		{name: "provider error", fake: &fakeLLM{err: errors.New("upstream 502")}},
		{name: "no provider", setup: func(t *testing.T) {
			appraiseProvider = func() (llm.Provider, string, bool) { return nil, "", false }
			t.Cleanup(func() { appraiseProvider = nil })
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, f := appraiseFixture(t)
			if tc.fake != nil {
				withFakeProvider(t, tc.fake)
			}
			if tc.setup != nil {
				tc.setup(t)
			}
			got, err := s.appraiseFoothold(context.Background(), f.ID, true)
			if err != nil || got == nil {
				t.Fatalf("appraise must not fail the request: %+v err=%v", got, err)
			}
			if got.AppraiseSource != "rules" {
				t.Fatalf("source = %q, want rules", got.AppraiseSource)
			}
			if got.Tier == "" {
				t.Fatalf("rules grade missing after degradation")
			}
			if llmState, ok := got.Appraisal["llm"].(map[string]any); !ok || llmState["status"] != "unavailable" {
				t.Fatalf("degradation not recorded: %+v", got.Appraisal["llm"])
			}
			if got.Appraisal["red_reasons"] == nil {
				t.Fatalf("rules reasons missing: %+v", got.Appraisal)
			}
		})
	}
}

func TestAppraisalBundleRedaction(t *testing.T) {
	s := &Server{}
	f := &db.Foothold{
		Label: "blue-web", Host: "198.51.100.10", Isolation: "host",
		Privilege: "user", AccessKind: "web_shell", PersistKind: "webshell",
		PersistPath:  "/var/www/html/x.php",
		PurgeScript:  "rm -f /var/www/html/x.php # SECRET-TOKEN",
		MarkerToken:  "SECRET-TOKEN",
		AuthRef:      "C:/keys/prod_id_ed25519",
		Capabilities: []string{"rce"},
		Status:       "active",
	}
	g := foothold.GradeOf(f)
	bundle := s.footholdEvidenceBundle(f, g, nil)
	raw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, secret := range []string{"SECRET-TOKEN", "prod_id_ed25519", "rm -f /var/www"} {
		if strings.Contains(text, secret) {
			t.Fatalf("evidence bundle leaks %q: %s", secret, text)
		}
	}
	body := bundle["foothold"].(map[string]any)
	if body["has_purge_script"] != true || body["has_marker"] != true {
		t.Fatalf("redacted flags missing: %+v", body)
	}
}

func TestParseAppraisalJSONAndRefusal(t *testing.T) {
	fenced := "```json\n{\"verdict\":\"keep\",\"worth\":[],\"next_moves\":[]}\n```"
	if out, ok := parseAppraisalJSON(fenced); !ok || out.Verdict != "keep" {
		t.Fatalf("fenced json not parsed: %+v ok=%v", out, ok)
	}
	prose := `Here is the assessment: {"verdict":"keep","opsec":{"exposure":"WHATEVER"},"confidence":"MAYBE"} trailing`
	out, ok := parseAppraisalJSON(prose)
	if !ok {
		t.Fatal("leading prose not tolerated")
	}
	if out.Opsec.Exposure != "medium" || out.Confidence != "low" {
		t.Fatalf("enum normalisation broken: %+v", out.Opsec)
	}
	if _, ok := parseAppraisalJSON("totally not json"); ok {
		t.Fatal("garbage accepted")
	}
	if _, ok := parseAppraisalJSON(`{"opsec":{}}`); ok {
		t.Fatal("empty assessment accepted")
	}
	if !looksLikeRefusal("I'm not able to help with that.") || !looksLikeRefusal("") {
		t.Fatal("refusal cues missed")
	}
	if looksLikeRefusal(`{"verdict":"the API key I can't rotate is on disk"}`) {
		t.Fatal("long report wrongly treated as a refusal")
	}
}
