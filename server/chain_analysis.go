package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/intercept"
	"github.com/sebastianmkk/artifex/locale"
)

const (
	maxChainLinks         = 50
	maxChainPreconditions = 50
	maxChainSummaryRunes  = 16000
	maxChainEvidenceRunes = 6000
)

// chainLink is one ordered dependency in the proposed attack chain.
type chainLink struct {
	FromFindingID int64  `json:"from_finding_id"`
	ToFindingID   int64  `json:"to_finding_id"`
	Status        string `json:"status"`
	Precondition  string `json:"precondition"`
	Evidence      string `json:"evidence"`
}

// chainSeverity is the analyst's advisory view of the whole path.
type chainSeverity struct {
	Recommended        string `json:"recommended"`
	Rationale          string `json:"rationale"`
	DemonstratedImpact string `json:"demonstrated_impact"`
}

// chainResult is the structured conclusion persisted for the UI. Saving it never
// changes any finding.
type chainResult struct {
	Links         []chainLink   `json:"links"`
	Preconditions []string      `json:"preconditions"`
	Severity      chainSeverity `json:"severity"`
	Summary       string        `json:"summary"`
	ReportPath    string        `json:"report_path,omitempty"`
}

// chainContextPayload renders the stored chain selection for the analyst and
// for any specialist that reads the same conversation.
func (s *Server) chainContextPayload(ctx context.Context, convID int64) (map[string]any, error) {
	if convID <= 0 {
		return nil, locale.NewError("This tool can only be used inside a chat conversation")
	}
	analysis, snapshots, err := s.m.pg.ChainAnalysisContext(ctx, convID)
	if err != nil {
		return nil, err
	}
	if analysis == nil {
		return nil, nil
	}
	lang := locale.FromContext(ctx)
	findings := make([]map[string]any, 0, len(snapshots))
	for i, snap := range snapshots {
		f := snap.Finding
		item := map[string]any{
			"finding_id":    chainIntField(f, "id"),
			"task_id":       chainIntField(f, "task_id"),
			"vulnclass":     chainString(f, "vulnclass"),
			"name":          chainString(f, "name"),
			"severity":      chainString(f, "severity"),
			"status":        chainString(f, "status"),
			"summary":       boundForward(chainString(f, "summary"), 2000, lang),
			"evidence":      boundForward(chainString(f, "evidence"), maxChainEvidenceRunes, lang),
			"traffic_count": chainIntField(f, "traffic_count"),
			"source":        i == 0,
		}
		if report := chainString(f, "report"); report != "" {
			item["report"] = boundForward(report, maxChainEvidenceRunes, lang)
		}
		labels := make([]string, 0, len(snap.Assets))
		for _, asset := range snap.Assets {
			if label := chainString(asset, "label", "value", "name"); label != "" {
				labels = append(labels, label)
			}
		}
		item["assets"] = labels
		notes := make([]string, 0, len(snap.Constraints))
		for _, c := range snap.Constraints {
			if note := chainString(c, "note", "value", "description"); note != "" {
				notes = append(notes, note)
			}
		}
		item["constraints"] = notes
		findings = append(findings, item)
	}
	queued, err := s.m.pg.ListConversationRetests(ctx, convID)
	if err != nil {
		return nil, err
	}
	retests := make([]map[string]any, 0, len(queued))
	for _, item := range queued {
		retests = append(retests, map[string]any{
			"finding_id":      strconv.FormatInt(item.FindingID, 10),
			"finding_title":   item.FindingTitle,
			"status":          item.Status,
			"verdict":         item.Verdict,
			"summary":         item.Summary,
			"evidence":        boundForward(item.Evidence, maxForwardedRetestEvidenceRunes, lang),
			"error":           item.Error,
			"conversation_id": item.ConversationID,
		})
	}
	return map[string]any{
		"analysis": map[string]any{
			"id":                analysis.ID,
			"source_finding_id": analysis.FindingID,
			"finding_ids":       analysis.FindingIDs,
			"status":            analysis.Status,
			"notes":             analysis.Notes,
		},
		"findings": findings,
		"retests":  retests,
		"scope":    locale.Text(lang, "Exactly these findings and their stored assets are in scope. Do not probe, scan or add targets; classify each link from stored evidence and queue a retest only for a selected finding."),
	}, nil
}

// chainAnalysisTools exposes the stored selection plus the only write the chain
// analyst owns: its advisory conclusion.
func (s *Server) chainAnalysisTools(langs ...locale.Lang) []actool.CoreTool {
	lang := findingToolLanguage(langs)
	return []actool.CoreTool{
		roTool("get_chain_analysis_context", locale.Text(lang, "Read the finding snapshots selected for this chain analysis, their assets and task constraints, and the status of any retests queued from this conversation. Takes no arguments and can read only this conversation; the snapshot is the complete target scope."),
			objSchema(map[string]any{}), func(ctx context.Context, _ json.RawMessage) (actool.Result, error) {
				payload, err := s.chainContextPayload(ctx, intercept.ConvIDFromContext(ctx))
				if err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				if payload == nil {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "This conversation has no chain analysis; start one from finding details")), nil
				}
				return jsonResult(payload)
			}),
		wrTool("add_chain_findings", locale.Text(lang, "Optional only when the operator started with no related findings: search existing findings and add the relevant ones to this analysis before mapping links. It cannot add targets or findings outside the database, and it cannot widen an operator-selected chain."),
			objSchema(map[string]any{
				"finding_ids": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "integer"},
					"minItems":    1,
					"maxItems":    db.MaxChainAnalysisFindings - 1,
					"description": locale.Text(lang, "Existing finding IDs to add; only when the analysis has no related findings selected"),
				},
			}, "finding_ids"), func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
				var req struct {
					FindingIDs []json.RawMessage `json:"finding_ids"`
				}
				if err := json.Unmarshal(in, &req); err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				findingIDs, invalid := parseFindingIDList(req.FindingIDs)
				if len(invalid) > 0 {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "Invalid finding ID: %s", strings.Join(invalid, ", "))), nil
				}
				convID := intercept.ConvIDFromContext(ctx)
				if convID <= 0 {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "This tool can only be used inside a chain-analysis conversation")), nil
				}
				runConvID, runAgentKey, ok := db.ParseConversationSession(agent.RunInfoFrom(ctx).SessionID)
				if !ok || runConvID != convID || (runAgentKey != "" && runAgentKey != db.ChainAnalystAgentKey) {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "Only the chain analyst can add findings to this analysis")), nil
				}
				c, err := s.m.pg.GetConversation(convID)
				if err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				if c == nil || c.AgentKey != db.ChainAnalystAgentKey {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "Only the chain analyst can add findings to this analysis")), nil
				}
				added, all, err := s.m.pg.AddChainFindings(ctx, convID, findingIDs)
				if err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				if len(added) == 0 {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "Select at least one existing finding to add")), nil
				}
				return jsonResult(map[string]any{
					"added_finding_ids": added,
					"finding_ids":       all,
					"note":              locale.Text(locale.FromContext(ctx), "Call get_chain_analysis_context to reload the expanded snapshots before mapping links."),
				})
			}),
		wrTool("save_chain_analysis_result", locale.Text(lang, "Save the advisory chain conclusion for this conversation: the ordered links with status verified/potential/blocked, the unresolved preconditions, the severity rationale based on demonstrated end impact, a summary and optionally the published report path. The platform never changes finding severity or status from this result."),
			objSchema(map[string]any{
				"links": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"from_finding_id": map[string]any{"type": "integer", "description": locale.Text(lang, "Earlier finding in the link; must be selected for this analysis")},
							"to_finding_id":   map[string]any{"type": "integer", "description": locale.Text(lang, "Later finding the earlier one enables; must be selected for this analysis")},
							"status":          map[string]any{"type": "string", "enum": db.ChainLinkStatuses, "description": locale.Text(lang, "verified (evidence shows the precondition met), potential (plausible, unconfirmed) or blocked (precondition unmet)")},
							"precondition":    strParam(locale.Text(lang, "Condition that must hold for this link; required for potential and blocked links")),
							"evidence":        strParam(locale.Text(lang, "Stored evidence establishing the link; required for verified links")),
						},
						"required": []string{"from_finding_id", "to_finding_id", "status"},
					},
				},
				"preconditions": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": locale.Text(lang, "Unresolved preconditions for the chain as a whole, one per entry"),
				},
				"severity": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"recommended":         map[string]any{"type": "string", "enum": []string{"", "critical", "high", "medium", "low"}, "description": locale.Text(lang, "Advisory overall severity; empty when the chain is not demonstrated")},
						"rationale":           strParam(locale.Text(lang, "Why the demonstrated end impact does or does not justify that severity")),
						"demonstrated_impact": strParam(locale.Text(lang, "The end impact actually demonstrable from the verified links")),
					},
					"required": []string{"rationale"},
				},
				"summary":     strParam(locale.Text(lang, "Markdown summary of the chain, per-link confidence and limitations")),
				"report_path": strParam(locale.Text(lang, "Optional workspace-relative path of the published chain report")),
			}, "links", "severity", "summary"),
			func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
				var req chainResult
				if err := json.Unmarshal(in, &req); err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				convID := intercept.ConvIDFromContext(ctx)
				if convID <= 0 {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "This tool can only be used inside a chat conversation")), nil
				}
				analysis, err := s.m.pg.ChainAnalysisForConversation(ctx, convID)
				if err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				if analysis == nil {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "This conversation has no chain analysis; start one from finding details")), nil
				}
				if err := s.authorizeChainResult(ctx, convID); err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				lang := locale.FromContext(ctx)
				if normalized, err := normalizeChainResult(&req, analysis, lang); err != nil {
					return actool.Errorf(locale.ErrorMessage(lang, err)), nil
				} else {
					req = *normalized
				}
				blob, err := json.Marshal(req)
				if err != nil {
					return actool.Errorf(locale.ErrorMessage(lang, err)), nil
				}
				if err := s.m.pg.SaveChainAnalysisResult(ctx, convID, blob); err != nil {
					return actool.Errorf(locale.ErrorMessage(lang, err)), nil
				}
				return jsonResult(map[string]any{
					"saved":         true,
					"links":         len(req.Links),
					"verified":      countChainLinks(req.Links, "verified"),
					"potential":     countChainLinks(req.Links, "potential"),
					"blocked":       countChainLinks(req.Links, "blocked"),
					"preconditions": len(req.Preconditions),
					"note":          locale.Text(lang, "The chain conclusion is advisory; no finding severity or status was changed."),
				})
			}),
	}
}

// normalizeChainResult validates the conclusion against the selected findings and
// trims bounded fields. It never accepts a finding outside the selection.
func normalizeChainResult(req *chainResult, analysis *db.ChainAnalysis, lang locale.Lang) (*chainResult, error) {
	allowed := make(map[int64]bool, len(analysis.FindingIDs))
	for _, id := range analysis.FindingIDs {
		allowed[id] = true
	}
	if len(req.Links) > maxChainLinks {
		return nil, locale.Errorf("A chain conclusion has at most %d links", maxChainLinks)
	}
	seen := map[string]bool{}
	links := make([]chainLink, 0, len(req.Links))
	for _, link := range req.Links {
		if !allowed[link.FromFindingID] || !allowed[link.ToFindingID] {
			return nil, locale.NewError("Every link endpoint must be a finding selected for this analysis")
		}
		if link.FromFindingID == link.ToFindingID {
			return nil, locale.NewError("A link must connect two different findings")
		}
		out := chainLink{FromFindingID: link.FromFindingID, ToFindingID: link.ToFindingID, Status: strings.TrimSpace(link.Status),
			Precondition: strings.TrimSpace(link.Precondition), Evidence: strings.TrimSpace(link.Evidence)}
		valid := false
		for _, status := range db.ChainLinkStatuses {
			if out.Status == status {
				valid = true
				break
			}
		}
		if !valid {
			return nil, locale.Errorf("Invalid link status %q; use verified, potential or blocked", out.Status)
		}
		key := strconv.FormatInt(out.FromFindingID, 10) + "->" + strconv.FormatInt(out.ToFindingID, 10)
		if seen[key] {
			return nil, locale.Errorf("Duplicate link %s; describe each dependency once", key)
		}
		seen[key] = true
		if out.Status == "verified" && out.Evidence == "" {
			return nil, locale.NewError("A verified link needs the stored evidence that establishes it")
		}
		if out.Status != "verified" && out.Precondition == "" {
			return nil, locale.NewError("A potential or blocked link needs the precondition that is unresolved or unmet")
		}
		if utf8.RuneCountInString(out.Precondition) > 2000 || utf8.RuneCountInString(out.Evidence) > maxChainEvidenceRunes {
			return nil, locale.NewError("A link precondition or evidence value is too long")
		}
		links = append(links, out)
	}
	if len(req.Preconditions) > maxChainPreconditions {
		return nil, locale.Errorf("List at most %d unresolved preconditions", maxChainPreconditions)
	}
	preconditions := make([]string, 0, len(req.Preconditions))
	for _, entry := range req.Preconditions {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if utf8.RuneCountInString(entry) > 2000 {
			return nil, locale.NewError("A precondition must not exceed 2000 characters")
		}
		preconditions = append(preconditions, entry)
	}
	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		return nil, locale.NewError("A chain conclusion needs a summary")
	}
	if utf8.RuneCountInString(summary) > maxChainSummaryRunes {
		return nil, locale.Errorf("The summary must not exceed %d characters", maxChainSummaryRunes)
	}
	severity := chainSeverity{
		Recommended:        strings.TrimSpace(req.Severity.Recommended),
		Rationale:          strings.TrimSpace(req.Severity.Rationale),
		DemonstratedImpact: strings.TrimSpace(req.Severity.DemonstratedImpact),
	}
	switch severity.Recommended {
	case "", "critical", "high", "medium", "low":
	default:
		return nil, locale.NewError("severity.recommended must be critical, high, medium, low or empty")
	}
	if utf8.RuneCountInString(severity.Rationale) > 8000 || utf8.RuneCountInString(severity.DemonstratedImpact) > 4000 {
		return nil, locale.NewError("The severity rationale or demonstrated impact is too long")
	}
	reportPath := strings.TrimSpace(req.ReportPath)
	if reportPath != "" {
		clean := path.Clean(reportPath)
		if path.IsAbs(reportPath) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(reportPath, "\\") {
			return nil, locale.NewError("report_path must be a workspace-relative file path")
		}
		reportPath = clean
	}
	if len(links) == 0 && severity.Recommended != "" {
		return nil, locale.NewError("A chain with no links cannot carry a severity; leave severity.recommended empty and explain the missing preconditions")
	}
	return &chainResult{Links: links, Preconditions: preconditions, Severity: severity, Summary: summary, ReportPath: reportPath}, nil
}

// chainString returns the first non-empty string value among keys.
func chainString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// chainIntField reads a numeric JSON value (float64 through encoding/json).
func chainIntField(m map[string]any, key string) int64 {
	if v, ok := m[key].(float64); ok {
		return int64(v)
	}
	return 0
}

func countChainLinks(links []chainLink, status string) int {
	n := 0
	for _, link := range links {
		if link.Status == status {
			n++
		}
	}
	return n
}

// chainParticipants resolves the roster: the analyst always leads, and a
// specialist joins when the caller selected only the analyst.
func (s *Server) chainParticipants(pg *db.DB, requested []string, lang locale.Lang) ([]string, error) {
	keys := make([]string, 0, len(requested))
	for _, key := range requested {
		if key = strings.TrimSpace(key); key != "" {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		keys = append(keys, s.chainParticipantDefaults(pg)...)
	}
	hasAnalyst := false
	for _, key := range keys {
		if key == db.ChainAnalystAgentKey {
			hasAnalyst = true
			break
		}
	}
	if !hasAnalyst {
		return nil, invalidParticipantf("A chain analysis must include the chain analyst")
	}
	if len(keys) < minChatParticipants {
		for _, key := range s.chainParticipantDefaults(pg) {
			if !containsString(keys, key) {
				keys = append(keys, key)
			}
			if len(keys) >= minChatParticipants {
				break
			}
		}
	}
	normalized, err := s.chatParticipants(pg, keys, lang)
	if err != nil {
		return nil, err
	}
	// The analyst is the primary agent: it writes the conclusion.
	ordered := []string{db.ChainAnalystAgentKey}
	for _, key := range normalized {
		if key != db.ChainAnalystAgentKey {
			ordered = append(ordered, key)
		}
	}
	return ordered, nil
}

// chainParticipantDefaults prefers the penetration-testing specialist, then the
// finding retest agent, then any other conversational agent.
func (s *Server) chainParticipantDefaults(pg *db.DB) []string {
	out := []string{db.ChainAnalystAgentKey}
	for _, key := range []string{"pentest", db.FindingRetestAgentKey} {
		if a, err := pg.GetAgentByKey(key); err == nil && a != nil && a.Enabled {
			return append(out, key)
		}
	}
	agents, err := s.chatAgentRegistry(pg)
	if err == nil {
		for _, a := range agents {
			if a.Key != db.ChainAnalystAgentKey {
				return append(out, a.Key)
			}
		}
	}
	return out
}

// chainAdjudication marks the chain analyst's final adjudication phase on the run
// context, so the conclusion tool can distinguish it from the evidence and review
// passes of the same joint turn.
type chainAdjudication struct {
	conversationID int64
	agentKey       string
}

type chainAdjudicationKey struct{}

func withChainAdjudication(ctx context.Context, conversationID int64, agentKey string) context.Context {
	return context.WithValue(ctx, chainAdjudicationKey{}, chainAdjudication{conversationID: conversationID, agentKey: agentKey})
}

func chainAdjudicationFromContext(ctx context.Context) (chainAdjudication, bool) {
	v, ok := ctx.Value(chainAdjudicationKey{}).(chainAdjudication)
	return v, ok
}

// authorizeChainResult allows a conclusion write only from the analyst's own
// single-agent run or the analyst's marked adjudication phase. The decision uses
// the runtime session identity, never the conversation id alone, so an evidence
// pass cannot seal the result and lock out adjudication.
func (s *Server) authorizeChainResult(ctx context.Context, convID int64) error {
	if convID <= 0 {
		return locale.NewError("This conversation has no chain analysis; start one from finding details")
	}
	runConvID, agentKey, ok := db.ParseConversationSession(agent.RunInfoFrom(ctx).SessionID)
	if !ok || runConvID != convID {
		return locale.NewError("A chain conclusion must be saved from this conversation's own run")
	}
	if adj, ok := chainAdjudicationFromContext(ctx); ok {
		if adj.conversationID != convID || adj.agentKey != db.ChainAnalystAgentKey {
			return locale.NewError("Chain conclusions are saved only by the analyst during adjudication")
		}
		if agentKey != "" && agentKey != adj.agentKey {
			return locale.NewError("Chain conclusions are saved only by the analyst during adjudication")
		}
		return nil
	}
	if agentKey != "" {
		return locale.NewError("Chain conclusions are saved only by the analyst during adjudication")
	}
	c, err := s.m.pg.GetConversation(convID)
	if err != nil {
		return err
	}
	if c == nil || c.AgentKey != db.ChainAnalystAgentKey || len(c.Participants) >= minChatParticipants {
		return locale.NewError("Chain conclusions are saved only by the single analyst run or the analyst's adjudication")
	}
	return nil
}

func (s *Server) startFindingChainAnalysis(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, locale.Text(responseLanguage(w), "bad finding id"))
		return
	}
	var req struct {
		Notes        string            `json:"notes"`
		Participants []string          `json:"participants"`
		FindingIDs   []json.RawMessage `json:"finding_ids"`
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	req.Notes = strings.TrimSpace(req.Notes)
	if utf8.RuneCountInString(req.Notes) > 4000 {
		writeErr(w, 400, locale.Text(responseLanguage(w), "Chain analysis notes must not exceed 4000 characters"))
		return
	}
	related, invalid := parseFindingIDList(req.FindingIDs)
	if len(invalid) > 0 {
		writeErr(w, 400, locale.Text(responseLanguage(w), "Invalid finding ID: %s", strings.Join(invalid, ", ")))
		return
	}
	for _, relatedID := range related {
		item, err := pg.GetFinding(relatedID)
		if err != nil {
			writeError(w, 500, err)
			return
		}
		if item == nil {
			writeErr(w, 400, locale.Text(responseLanguage(w), "Related finding not found: %d", relatedID))
			return
		}
	}
	f, err := pg.GetFinding(id)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if f == nil {
		writeErr(w, 404, locale.Text(responseLanguage(w), "finding not found"))
		return
	}
	a, err := pg.GetAgentByKey(db.ChainAnalystAgentKey)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if a == nil || !a.Enabled {
		writeErr(w, 409, locale.Text(responseLanguage(w), "The chain analyst agent is missing or disabled; configure chain_analyst in agent management"))
		return
	}
	for _, key := range []string{"get_chain_analysis_context", "save_chain_analysis_result", "search_findings", "queue_finding_retests", "collect_finding_retest_results"} {
		t, err := pg.GetTool(key)
		if err != nil {
			writeError(w, 500, err)
			return
		}
		if t == nil || !t.Enabled || !containsString(t.Agents, a.Key) {
			writeErr(w, 409, locale.Text(responseLanguage(w), "Enable and bind this tool for the chain analyst: %s", key))
			return
		}
	}
	participants, err := s.chainParticipants(pg, req.Participants, responseLanguage(w))
	if err != nil {
		writeChatParticipantsError(w, err)
		return
	}
	if s.resolveChatAgent(&db.Conversation{AgentKey: a.Key}) == nil {
		writeErr(w, 503, s.chatUnavailableReason(locale.FromRequest(r)))
		return
	}
	if s.ctx.Err() != nil {
		writeErr(w, 503, locale.Text(responseLanguage(w), "Service is stopping"))
		return
	}
	analysis, conv, created, err := pg.CreateChainAnalysis(r.Context(), id, related, req.Notes, participants)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, locale.Text(responseLanguage(w), "finding not found"))
		return
	}
	if err != nil {
		writeError(w, 500, err)
		return
	}
	if created {
		busyKey := s.convBusyKey(conv.ID)
		if !s.admitConversationRun(busyKey) {
			reason := locale.Text(responseLanguage(w), "The conversation is being cleaned up; retry the chain analysis")
			s.finishChainAnalysis(analysis.ID, "failed", reason, locale.FromRequest(r))
			writeErr(w, http.StatusConflict, reason)
			return
		}
		s.runConversationWithContext(r.Context(), conv, analysis.InitialMessageForLanguage(locale.FromRequest(r)), busyKey)
	}
	code := http.StatusOK
	if created {
		code = http.StatusAccepted
	}
	writeJSON(w, code, map[string]any{"analysis": analysis, "created": created})
}

// listFindingChainAnalyses returns a finding's analysis history for the detail page.
func (s *Server) listFindingChainAnalyses(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, locale.Text(responseLanguage(w), "bad finding id"))
		return
	}
	items, err := pg.ListChainAnalyses(id)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"analyses": items})
}

// getConversationChainAnalysis powers the chain panel in a linked conversation;
// ordinary conversations answer with a null analysis.
func (s *Server) getConversationChainAnalysis(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	a, err := pg.ChainAnalysisForConversation(r.Context(), c.ID)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"analysis": a})
}

// seedChainAnalyst registers the chain tools and binds the existing read and
// retest-orchestration tools the analyst is allowed to use. The bindings run once:
// a later startup must not silently re-add tools an operator deliberately removed.
func (s *Server) seedChainAnalyst() {
	for _, t := range s.chainAnalysisTools() {
		schema, _ := json.Marshal(t.InputSchema())
		bindings, _ := json.Marshal([]string{db.ChainAnalystAgentKey})
		if err := s.m.pg.SeedTool(t.Name(), t.Description(), schema, bindings); err != nil {
			log.Printf(locale.Text(locale.ServerDefault(), "[chain analyst] seed %s: %v"), t.Name(), err)
		}
	}
	const flag = "chain_analyst_tool_bindings_v1"
	if v, _, _ := s.m.pg.GetSetting(flag); v == "true" {
		return
	}
	if err := s.m.pg.AddAgentToToolBinding(db.ChainAnalystAgentKey, []string{"search_findings", "queue_finding_retests", "collect_finding_retest_results"}); err != nil {
		// Record success only after the whole binding set landed, so a partial
		// migration is retried on the next startup.
		log.Printf(locale.Text(locale.ServerDefault(), "[chain analyst] bind read tools: %v"), err)
		return
	}
	if err := s.m.pg.SetSetting(flag, "true"); err != nil {
		log.Printf(locale.Text(locale.ServerDefault(), "[chain analyst] record migration: %v"), err)
	}
}

// finishChainAnalysis seals the conversation's analysis after its turn ends.
func (s *Server) finishChainAnalysis(id int64, status, reason string, langs ...locale.Lang) {
	if err := s.m.pg.FinishChainAnalysis(id, status, reason); err != nil {
		log.Printf(locale.Text(locale.First(langs), "[chain analysis %d] finish: %v"), id, locale.ErrorMessage(locale.First(langs), err))
	}
}
