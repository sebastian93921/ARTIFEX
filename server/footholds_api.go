package server

// REST surface for the foothold registry (Foohold Registry / 上线列表).
//
// Reads are always allowed. Cleanup is always allowed — even with the switch
// off — because keeping the target usable must never depend on a feature flag.
// Enabling the switch is a separate settings call with a confirmation word.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/sebastian93921/artifex/attack"
	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/foothold"
	"github.com/sebastian93921/artifex/locale"
)

type footholdView struct {
	db.Foothold
	EgressAvailable bool `json:"egress_available"`
}

func footholdViewOf(f db.Foothold) footholdView {
	return footholdView{
		Foothold:        f,
		EgressAvailable: strings.EqualFold(f.AccessKind, "ssh") && f.AuthRef != "" && (f.Status == db.FootholdActive || f.Status == db.FootholdDormant),
	}
}

// GET /api/footholds — registry listing with status counts.
func (s *Server) listFootholds(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := atoiDefault(q.Get("limit"), 100)
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	offset := atoiDefault(q.Get("offset"), 0)
	if offset < 0 {
		writeErr(w, 400, locale.Text(responseLanguage(w), "offset must not be negative"))
		return
	}
	rows, err := s.footholdRows(db.FootholdFilter{
		TaskID:        int64(atoiDefault(q.Get("task_id"), 0)),
		CompanyID:     int64(atoiDefault(q.Get("company_id"), 0)),
		Status:        strings.TrimSpace(q.Get("status")),
		Company:       strings.TrimSpace(q.Get("company")),
		Query:         strings.TrimSpace(q.Get("q")),
		Tier:          strings.ToUpper(strings.TrimSpace(q.Get("tier"))),
		TTP:           strings.TrimSpace(q.Get("ttp")),
		Tactic:        strings.ToLower(strings.TrimSpace(q.Get("tactic"))),
		IncludeClosed: q.Get("include_closed") == "true" || q.Get("include_closed") == "1",
		Limit:         limit,
		Offset:        offset,
	})
	if err != nil {
		writeError(w, 500, err)
		return
	}
	counts, err := s.m.pg.CountFootholdsByStatus()
	if err != nil {
		writeError(w, 500, err)
		return
	}
	out := make([]footholdView, 0, len(rows))
	for _, f := range rows {
		out = append(out, footholdViewOf(f))
	}
	writeJSON(w, 200, map[string]any{"footholds": out, "counts": counts, "count": len(out)})
}

// GET /api/footholds/meta — switch state, knobs and confirm words for the UI.
func (s *Server) footholdMeta(w http.ResponseWriter, r *http.Request) {
	taskID := int64(atoiDefault(r.URL.Query().Get("task_id"), 0))
	tunnels := []foothold.View{}
	if s.footholdTunnels != nil {
		tunnels = s.footholdTunnels.Snapshot()
	}
	taskOverride := ""
	if taskID > 0 {
		if t, err := s.m.pg.GetTask(taskID); err == nil && t != nil {
			taskOverride = t.AutoRedteam
		}
	}
	writeJSON(w, 200, map[string]any{
		"enabled":        s.m.FullAutoRedteam(),
		"ack_at":         s.m.FullAutoRedteamAck(),
		"task_override":  taskOverride,
		"effective":      s.effectiveFullAutoRedteam(taskID),
		"beat_seconds":   s.m.FootholdBeatSeconds(),
		"ttl_hours":      int(s.m.FootholdTTL().Hours()),
		"max_per_task":   s.m.FootholdMaxPerTask(),
		"autopurge":      s.m.FootholdAutopurge(),
		"confirm_word":   FullAutoRedteamConfirmWord,
		"purge_all_word": PurgeAllConfirmWord,
		"tunnels":        tunnels,
		"risk_items":     footholdRiskItems(),
	})
}

// footholdRiskItems is the risk list the operator must acknowledge. Kept in the
// API (not only the UI) so any client shows the same text.
func footholdRiskItems() []string {
	return []string{
		"Persistence artefacts remain on the target until purged; a forgotten foothold is a lasting backdoor, not a test.",
		"Blue team can detect, attribute and counter-hunt the foothold; activity may escalate the exercise and damage the client relationship.",
		"Only assets inside the task's or company's authorized scope may be registered — out-of-scope hosts are rejected by the platform.",
		"Credentials are stored as path references only; losing the work directory loses the access, never the reverse (no key material in the database).",
		"Every artefact carries a TTL and must be purged before the engagement ends; the platform auto-purges on task end by default.",
		"An uncleaned foothold can affect target availability if the host is patched, rebooted or investigated mid-exercise.",
	}
}

// GET /api/footholds/{id}
func (s *Server) getFoothold(w http.ResponseWriter, r *http.Request) {
	id := int64(atoiDefault(r.PathValue("id"), 0))
	f, err := s.m.pg.GetFoothold(id)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if f == nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "foothold not found"))
		return
	}
	beats, _ := s.m.pg.ListFootholdBeats(id, 60)
	purges, _ := s.m.pg.ListFootholdPurges(id, 20)
	writeJSON(w, 200, map[string]any{
		"foothold": footholdViewOf(*f), "beats": beats, "purges": purges,
		"egress_available": footholdViewOf(*f).EgressAvailable,
	})
}

// POST /api/footholds/{id}/probe — run one heartbeat now.
func (s *Server) probeFoothold(w http.ResponseWriter, r *http.Request) {
	id := int64(atoiDefault(r.PathValue("id"), 0))
	f, err := s.m.pg.GetFoothold(id)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if f == nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "foothold not found"))
		return
	}
	res := s.footholdProber().Probe(r.Context(), foothold.TargetFromFoothold(*f))
	updated, err := s.m.pg.RecordFootholdBeat(f.ID, res.OK, res.LatencyMS, res.Detail)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if updated != nil && updated.Status != f.Status {
		if graded, gErr := foothold.ApplyRulesGrade(s.m.pg, f.ID); gErr == nil && graded != nil {
			updated = graded
		}
	}
	s.invalidateFootholdBrief()
	writeJSON(w, 200, map[string]any{"ok": res.OK, "latency_ms": res.LatencyMS, "detail": res.Detail, "foothold": updated})
}

// GET /api/footholds/{id}/beats
func (s *Server) footholdBeats(w http.ResponseWriter, r *http.Request) {
	id := int64(atoiDefault(r.PathValue("id"), 0))
	beats, err := s.m.pg.ListFootholdBeats(id, atoiDefault(r.URL.Query().Get("limit"), 60))
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"beats": beats})
}

// POST /api/footholds/{id}/revoke — stop using it without running cleanup.
func (s *Server) revokeFoothold(w http.ResponseWriter, r *http.Request) {
	id := int64(atoiDefault(r.PathValue("id"), 0))
	f, err := s.m.pg.GetFoothold(id)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if f == nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "foothold not found"))
		return
	}
	if err := s.m.pg.SetFootholdStatus(id, db.FootholdRevoked); err != nil {
		writeError(w, 500, err)
		return
	}
	stopped := 0
	if s.footholdTunnels != nil {
		stopped = s.footholdTunnels.StopFoothold(id)
	}
	s.invalidateFootholdBrief()
	writeJSON(w, 200, map[string]any{"revoked": id, "tunnels_stopped": stopped})
}

// POST /api/footholds/{id}/use — route a task through this foothold.
func (s *Server) useFoothold(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TaskID int64 `json:"task_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, locale.Text(responseLanguage(w), "invalid JSON: ")+err.Error())
		return
	}
	id := int64(atoiDefault(r.PathValue("id"), 0))
	f, err := s.m.pg.GetFoothold(id)
	if err != nil || f == nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "foothold not found"))
		return
	}
	if req.TaskID <= 0 {
		writeErr(w, 400, locale.Text(responseLanguage(w), "task_id is required"))
		return
	}
	if f.Status != db.FootholdActive && f.Status != db.FootholdDormant {
		writeErr(w, 400, locale.Text(responseLanguage(w), "foothold is not usable in status ")+f.Status)
		return
	}
	if f.AssetID > 0 {
		ok, reason, sErr := s.m.pg.FootholdScopeCheck(req.TaskID, f.AssetID)
		if sErr != nil {
			writeError(w, 500, sErr)
			return
		}
		if !ok {
			writeErr(w, 403, reason)
			return
		}
	}
	if s.footholdTunnels == nil {
		writeErr(w, 503, locale.Text(responseLanguage(w), "tunnel manager is not enabled on this server"))
		return
	}
	tun, err := s.footholdTunnels.Start(r.Context(), req.TaskID, f.ID, foothold.TargetFromFoothold(*f))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"proxy": tun.ProxyURL, "foothold_id": f.ID, "task_id": req.TaskID})
}

// DELETE /api/footholds/{id}/tunnel — stop the task's tunnel.
func (s *Server) stopFootholdTunnel(w http.ResponseWriter, r *http.Request) {
	taskID := int64(atoiDefault(r.URL.Query().Get("task_id"), 0))
	if taskID <= 0 || s.footholdTunnels == nil {
		writeErr(w, 400, locale.Text(responseLanguage(w), "task_id is required"))
		return
	}
	writeJSON(w, 200, map[string]any{"stopped": s.footholdTunnels.Stop(taskID)})
}

// GET /api/footholds/purges — cleanup ledger / report.
func (s *Server) listFootholdPurges(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rows, err := s.m.pg.ListFootholdPurges(int64(atoiDefault(q.Get("foothold_id"), 0)), atoiDefault(q.Get("limit"), 100))
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"purges": rows})
}

// POST /api/footholds/purge — run cleanup for a scope.
//
// Always available, never gated by the switch: an operator must be able to clean
// up even after disabling the feature.
func (s *Server) purgeFootholdsAPI(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope      string `json:"scope"`
		FootholdID int64  `json:"foothold_id"`
		TaskID     int64  `json:"task_id"`
		CompanyID  int64  `json:"company_id"`
		Confirm    string `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, locale.Text(responseLanguage(w), "invalid JSON: ")+err.Error())
		return
	}
	scope := strings.ToLower(strings.TrimSpace(req.Scope))
	if scope == "" {
		scope = "single"
	}
	switch scope {
	case "single", "task", "company":
	case "all":
		if strings.TrimSpace(req.Confirm) != PurgeAllConfirmWord {
			writeErr(w, 400, locale.Text(responseLanguage(w), "scope=all requires confirm=")+PurgeAllConfirmWord)
			return
		}
	default:
		writeErr(w, 400, locale.Text(responseLanguage(w), "scope must be single|task|company|all"))
		return
	}
	if (scope == "single" && req.FootholdID <= 0) ||
		(scope == "task" && req.TaskID <= 0) ||
		(scope == "company" && req.CompanyID <= 0) {
		writeErr(w, 400, locale.Text(responseLanguage(w), "invalid arguments: purge scope requires a target id"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	report, err := s.purgeFootholds(ctx, scope, req.TaskID, req.CompanyID, req.FootholdID, "operator")
	if err != nil {
		writeError(w, 500, err)
		return
	}
	purged, skipped, failed := 0, 0, 0
	for _, item := range report {
		switch {
		case item.Skipped:
			skipped++
		case item.OK:
			purged++
		default:
			failed++
		}
	}
	writeJSON(w, 200, map[string]any{
		"scope": scope, "total": len(report), "purged": purged, "skipped": skipped,
		"failed": failed, "report": report,
	})
}

// GET /api/footholds/summary — battle-damage histogram for the dashboard.
func (s *Server) footholdSummaryAPI(w http.ResponseWriter, r *http.Request) {
	sum, err := s.m.pg.SummaryFootholds()
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"summary": sum,
		"tactics": attackTactics(),
		"tiers":   db.FootholdTiers[1:],
	})
}

// attackTactics exposes the tactic matrix order so the UI does not hard-code it.
func attackTactics() []map[string]string {
	out := make([]map[string]string, 0, 15)
	for _, t := range attack.Tactics {
		out = append(out, map[string]string{"slug": t.Slug, "id": t.ID, "name": t.Name})
	}
	return out
}

// POST /api/footholds/{id}/appraise — re-grade now; with_llm also asks the model
// for the narrative (a missing provider silently degrades to rules-only).
func (s *Server) appraiseFootholdAPI(w http.ResponseWriter, r *http.Request) {
	id := int64(atoiDefault(r.PathValue("id"), 0))
	var req struct {
		WithLLM bool `json:"with_llm"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, 400, locale.Text(responseLanguage(w), "invalid JSON: ")+err.Error())
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	f, err := s.appraiseFoothold(ctx, id, req.WithLLM)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if f == nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "foothold not found"))
		return
	}
	s.invalidateFootholdBrief()
	writeJSON(w, 200, map[string]any{"foothold": footholdViewOf(*f)})
}

// GET /api/footholds/{id}/appraisals — assessment history (tier evolution).
func (s *Server) footholdAppraisalsAPI(w http.ResponseWriter, r *http.Request) {
	id := int64(atoiDefault(r.PathValue("id"), 0))
	rows, err := s.m.pg.ListFootholdAppraisals(id, atoiDefault(r.URL.Query().Get("limit"), 20))
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"appraisals": rows, "count": len(rows), "catalog_version": attack.CatalogVersion})
}

// PUT /api/footholds/{id}/tier — operator override ("T0".."T4", "" clears it).
func (s *Server) setFootholdTierAPI(w http.ResponseWriter, r *http.Request) {
	id := int64(atoiDefault(r.PathValue("id"), 0))
	var req struct {
		Tier string `json:"tier"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, locale.Text(responseLanguage(w), "invalid JSON: ")+err.Error())
		return
	}
	f, err := s.m.pg.SetFootholdTierOverride(id, req.Tier)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if f == nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "foothold not found"))
		return
	}
	s.invalidateFootholdBrief()
	writeJSON(w, 200, map[string]any{"foothold": footholdViewOf(*f)})
}

// PUT /api/footholds/{id}/ttps — replace the technique list (manual, validated).
func (s *Server) setFootholdTTPsAPI(w http.ResponseWriter, r *http.Request) {
	id := int64(atoiDefault(r.PathValue("id"), 0))
	var req struct {
		TTPs []string `json:"ttps"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, locale.Text(responseLanguage(w), "invalid JSON: ")+err.Error())
		return
	}
	f, err := s.m.pg.GetFoothold(id)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if f == nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "foothold not found"))
		return
	}
	entries, unknown := foothold.TTPsFromIDs(req.TTPs, f, "manual", "high")
	if len(unknown) > 0 {
		writeJSON(w, 400, map[string]any{
			"error":      locale.Text(responseLanguage(w), "unknown ATT&CK technique ids"),
			"unknown":    unknown,
			"candidates": attack.Candidates(unknown[0], 3),
			"catalog":    attack.CatalogVersion,
		})
		return
	}
	updated, err := s.m.pg.SetFootholdTTPs(id, entries)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	graded, err := foothold.ApplyRulesGrade(s.m.pg, id)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if graded != nil {
		updated = graded
	}
	s.invalidateFootholdBrief()
	writeJSON(w, 200, map[string]any{"foothold": footholdViewOf(*updated)})
}
