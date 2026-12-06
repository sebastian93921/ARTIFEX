package server

// Foothold appraisal wiring: rules grade every row, and an optional appraiser
// pass turns the redacted evidence bundle into prose, ATT&CK suggestions and
// next-move advice.
//
// Division of labour (deliberate, see docs/foothold-registry.md):
//   - tier / red_score / blue_score / stage come from foothold.GradeFoothold and
//     are never taken from a model;
//   - the model may suggest techniques, but each suggestion is resolved against
//     the offline ATT&CK catalog and dropped when unknown;
//   - the model may disagree with the tier; that is stored as tier_suggestion and
//     surfaced for review, never applied.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/sebastian93921/artifex/agent"
	"github.com/sebastian93921/artifex/attack"
	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/foothold"
	"github.com/sebastian93921/artifex/locale"
)

// appraiseInflight collapses concurrent appraisals of the same row (UI button +
// agent tool + re-grade trigger can otherwise race into three model calls).
var appraiseInflight sync.Map

// appraiseProvider is a test seam; production leaves it nil so the appraiser
// follows the globally active LLM profile. It returns the model label too,
// because llm.Provider.Complete reports a stop reason, not the model name.
var appraiseProvider func() (llm.Provider, string, bool)

const appraisePrompt = `You are the appraisal officer of a red team inside an authorized red/blue exercise.
You receive one JSON evidence bundle describing a host the team already controls.
The bundle is the ONLY permitted source of facts: never add anything about the
target from general knowledge, and never invent technique IDs.

Write a target assessment with these exact JSON keys:
- "verdict": one blunt sentence on what this foothold is good for.
- "worth": array of {"asset","level":"high|medium|low","why","evidence"} where
  evidence names the bundle field the claim came from.
- "opsec": {"exposure":"high|medium|low","signals":[...],"advice":"..."} describing
  how easily the blue team would notice this foothold.
- "next_moves": array of {"action","why","tool","risk":"low|medium|high"}; tool must
  be one of the platform tools named in the bundle, or "none".
- "suggested_ttps": array of {"id","why"} reusing IDs that already appear in
  the bundle's ttp_ids; do not enumerate or guess other identifiers.
- "suggested_tier": your own view ("T0".."T4") if it differs from the graded tier.
- "confidence": "high|medium|low".

Rank by operational value, not by data volume. GO DEEP, NOT WIDE. BE BLUNT,
SPECIFIC, ACCURATE. Answer with JSON only, no prose around it. Keep every string
under 200 characters, and return at most 2 "worth" items and 2 "next_moves".`

type appraisalWorth struct {
	Asset    string `json:"asset"`
	Level    string `json:"level"`
	Why      string `json:"why"`
	Evidence string `json:"evidence"`
}

type appraisalOpsec struct {
	Exposure string   `json:"exposure"`
	Signals  []string `json:"signals"`
	Advice   string   `json:"advice"`
}

type appraisalMove struct {
	Action string `json:"action"`
	Why    string `json:"why"`
	Tool   string `json:"tool"`
	Risk   string `json:"risk"`
}

type appraisalTTP struct {
	ID  string `json:"id"`
	Why string `json:"why"`
}

type appraisalOutput struct {
	Verdict       string           `json:"verdict"`
	Worth         []appraisalWorth `json:"worth"`
	Opsec         appraisalOpsec   `json:"opsec"`
	NextMoves     []appraisalMove  `json:"next_moves"`
	SuggestedTTPs []appraisalTTP   `json:"suggested_ttps"`
	SuggestedTier string           `json:"suggested_tier"`
	Confidence    string           `json:"confidence"`
}

// appraiseFoothold re-grades one row. withLLM additionally asks the configured
// provider for the narrative; a missing provider or a refusal downgrades to
// rules-only without failing the call.
func (s *Server) appraiseFoothold(ctx context.Context, id int64, withLLM bool) (*db.Foothold, error) {
	if s == nil || s.m == nil || s.m.pg == nil {
		return nil, locale.Errorf("database not ready")
	}
	if _, busy := appraiseInflight.LoadOrStore(id, struct{}{}); busy {
		// Another appraisal is running; return the current row instead of piling on.
		return s.m.pg.GetFoothold(id)
	}
	defer appraiseInflight.Delete(id)

	f, err := s.m.pg.GetFoothold(id)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nil
	}

	g := foothold.GradeOf(f)
	entries := foothold.MergeTTPs(foothold.EntriesFromGrade(g, f), f.TTPs)

	appraisal := map[string]any{
		"catalog_version": attack.CatalogVersion,
		"red_reasons":     g.RedReasons,
		"blue_signals":    g.BlueSignals,
		"tactics":         g.Tactics,
		"next_stage":      g.NextStage,
	}
	source := "rules"
	modelName := ""
	var dropped []string

	if withLLM {
		if narr, extra, model, drop, ok := s.appraiseNarrative(ctx, f, g, entries); ok {
			for k, v := range narr {
				appraisal[k] = v
			}
			source, modelName, dropped = "llm", model, drop
			if len(extra) > 0 {
				entries = foothold.MergeTTPs(entries, extra)
			}
		} else {
			appraisal["llm"] = map[string]any{"status": "unavailable"}
		}
	}

	updated, err := s.m.pg.SetFootholdAppraisal(id, db.AppraisalUpdate{
		Tier:          g.Tier,
		RedScore:      g.RedScore,
		BlueScore:     g.BlueScore,
		Stage:         g.Stage,
		TTPs:          entries,
		Appraisal:     appraisal,
		Source:        source,
		Model:         modelName,
		DroppedTTPs:   dropped,
		RecordHistory: true,
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// appraiseNarrative builds the redacted bundle, calls the provider once and
// validates the answer. ok=false means "keep the rules-only grade".
func (s *Server) appraiseNarrative(ctx context.Context, f *db.Foothold, g foothold.Grade,
	entries []db.TTPEntry) (map[string]any, []db.TTPEntry, string, []string, bool) {
	var prov llm.Provider
	var modelLabel string
	var ok bool
	if appraiseProvider != nil {
		prov, modelLabel, ok = appraiseProvider()
	} else {
		var cfg agent.Config
		prov, cfg, ok = s.globalProvider()
		modelLabel = cfg.Model
	}
	if !ok || prov == nil {
		return nil, nil, "", nil, false
	}
	bundle := s.footholdEvidenceBundle(f, g, entries)
	body, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return nil, nil, "", nil, false
	}

	callCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	bundleText := string(body)
	text, ok := s.callAppraise(callCtx, prov, bundleText, 1200)
	if !ok {
		return nil, nil, "", nil, false
	}
	if strings.TrimSpace(text) == "" {
		// Reasoning models can spend the entire budget thinking and return no
		// content; one retry with a bigger budget beats losing the appraisal.
		text, ok = s.callAppraise(callCtx, prov, bundleText, 6000)
		if !ok {
			return nil, nil, "", nil, false
		}
	}
	if looksLikeRefusal(text) {
		log.Print(locale.Text(locale.ServerDefault(), "[foothold] appraisal refused by model; keeping rules grade"))
		return nil, nil, "", nil, false
	}
	out, ok := parseAppraisalJSON(text)
	if !ok {
		log.Printf(locale.Text(locale.ServerDefault(), "[foothold] appraisal returned unparseable JSON (len=%d head=%q tail=%q); keeping rules grade"),
			len(text), truncateStr(text, 120), tailStr(text, 120))
		return nil, nil, "", nil, false
	}

	// Validate every suggested technique against the catalog; unknown ones are
	// dropped (and reported) rather than written into the ledger.
	var dropped []string
	var extra []db.TTPEntry
	for _, sug := range out.SuggestedTTPs {
		cur, _, known := attack.Resolve(sug.ID)
		if !known {
			dropped = append(dropped, strings.TrimSpace(sug.ID))
			continue
		}
		tech, _ := attack.Lookup(cur)
		extra = append(extra, db.TTPEntry{
			ID: tech.ID, Tactic: tech.Tactic, Name: tech.Name,
			Evidence: "appraiser: " + truncateStr(sug.Why, 120),
			Source:   "appraiser", Confidence: "low",
			Noise: tech.Noise, DataSource: tech.DataSource,
		})
	}

	narr := map[string]any{
		"verdict":         out.Verdict,
		"worth":           out.Worth,
		"opsec":           out.Opsec,
		"next_moves":      out.NextMoves,
		"confidence":      out.Confidence,
		"tier_suggestion": strings.ToUpper(strings.TrimSpace(out.SuggestedTier)),
	}
	return narr, extra, modelLabel, dropped, true
}

// callAppraise performs one completion against the appraiser prompt. The
// provider reports a stop reason rather than a model name, so the model label
// is carried by the caller.
func (s *Server) callAppraise(ctx context.Context, prov llm.Provider, bundle string, budget int) (string, bool) {
	temp := 0.2
	req := llm.CompletionRequest{
		System:      []string{appraisePrompt},
		Messages:    []llm.Message{llm.UserText("Evidence bundle:\n" + bundle)},
		MaxTokens:   budget,
		Temperature: &temp,
	}
	msg, _, _, err := prov.Complete(ctx, req)
	if err != nil {
		log.Printf(locale.Text(locale.ServerDefault(), "[foothold] appraisal call failed: %v"), err)
		return "", false
	}
	return strings.TrimSpace(msg.Text()), true
}

// footholdEvidenceBundle is what the model is allowed to see: no purge script
// body, no marker token, no key path. Facts only, with the grade attached so the
// model argues with numbers instead of inventing them.
func (s *Server) footholdEvidenceBundle(f *db.Foothold, g foothold.Grade, entries []db.TTPEntry) map[string]any {
	// The full allowlist is deliberately NOT shipped: it is ~90 ids of prompt
	// bloat that invites a reasoning model to iterate over all of them, and the
	// server validates suggestions against the catalog anyway.
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	age := -1
	if f.LastSeen != nil {
		age = int(time.Since(*f.LastSeen).Seconds())
	}
	return map[string]any{
		"catalog_version": attack.CatalogVersion,
		"foothold": map[string]any{
			"label":            f.Label,
			"host":             f.Host,
			"os":               f.OS,
			"isolation":        f.Isolation,
			"isolation_flags":  f.IsolationFlags,
			"privilege":        f.Privilege,
			"access_kind":      f.AccessKind,
			"persist_kind":     f.PersistKind,
			"persist_path":     f.PersistPath,
			"credential_scope": f.CredentialScope,
			"reachable_cidrs":  f.Reachable,
			"capabilities":     f.Capabilities,
			"status":           f.Status,
			"beat_seconds":     f.BeatSeconds,
			"last_seen_age_s":  age,
			"has_purge_script": strings.TrimSpace(f.PurgeScript) != "",
			"has_marker":       strings.TrimSpace(f.MarkerToken) != "",
		},
		"grade": map[string]any{
			"tier": g.Tier, "red_score": g.RedScore, "blue_score": g.BlueScore,
			"stage": g.Stage, "next_stage": g.NextStage,
			"red_reasons": g.RedReasons, "blue_signals": g.BlueSignals,
		},
		"ttps":            entries,
		"ttp_ids":         ids,
		"available_tools": []string{"foothold_use", "foothold_update", "foothold_list", "http_request", "http_do", "bash", "none"},
	}
}

func looksLikeRefusal(text string) bool {
	if strings.TrimSpace(text) == "" {
		return true
	}
	low := strings.ToLower(text)
	for _, cue := range []string{"i can't", "i cannot", "i'm not able", "i am not able", "i won't", "无法协助", "我不能", "抱歉"} {
		// Only treat it as a refusal when the cue dominates the reply: a short
		// leading apology, not a long report that happens to contain the phrase.
		if strings.HasPrefix(low, cue) {
			return true
		}
	}
	return false
}

var jsonFence = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*\\})\\s*```")

// parseAppraisalJSON tolerates fenced output and leading prose, which models
// produce even when told not to.
func parseAppraisalJSON(text string) (appraisalOutput, bool) {
	var out appraisalOutput
	raw := strings.TrimSpace(text)
	if m := jsonFence.FindStringSubmatch(raw); len(m) == 2 {
		raw = m[1]
	} else if i, j := strings.Index(raw, "{"), strings.LastIndex(raw, "}"); i >= 0 && j > i {
		raw = raw[i : j+1]
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return out, false
	}
	if out.Verdict == "" && len(out.Worth) == 0 && len(out.NextMoves) == 0 {
		return out, false
	}
	switch strings.ToLower(out.Opsec.Exposure) {
	case "high", "medium", "low":
	default:
		out.Opsec.Exposure = "medium"
	}
	switch strings.ToLower(out.Confidence) {
	case "high", "medium", "low":
	default:
		out.Confidence = "low"
	}
	if t := strings.ToUpper(strings.TrimSpace(out.SuggestedTier)); foothold.TierRank(t) < 0 {
		out.SuggestedTier = ""
	}
	for i := range out.Worth {
		switch strings.ToLower(out.Worth[i].Level) {
		case "high", "medium", "low":
			out.Worth[i].Level = strings.ToLower(out.Worth[i].Level)
		default:
			out.Worth[i].Level = "medium"
		}
	}
	for i := range out.NextMoves {
		switch strings.ToLower(out.NextMoves[i].Risk) {
		case "low", "medium", "high":
			out.NextMoves[i].Risk = strings.ToLower(out.NextMoves[i].Risk)
		default:
			out.NextMoves[i].Risk = "medium"
		}
	}
	return out, true
}

func truncateStr(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func tailStr(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// footholdAppraisalText renders the one-line summary used by prompts and tools.
func footholdAppraisalText(f *db.Foothold) string {
	tier := f.Tier
	if f.TierOverride != "" {
		tier = f.TierOverride
	}
	if tier == "" {
		return ""
	}
	return fmt.Sprintf("%s red=%d blue=%d stage=%s", tier, f.RedScore, f.BlueScore, f.Stage)
}
