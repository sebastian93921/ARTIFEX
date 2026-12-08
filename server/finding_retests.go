package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/intercept"
	"github.com/sebastianmkk/artifex/locale"
)

// Retest-admission and verdict-authorization messages are registered here, like
// other server-owned bundles, because the locale catalogs are edited separately.
func init() {
	for _, msg := range []string{
		"The conversation is being cleaned up; retry the retest",
		"The retest agent is not configured",
		"A retest verdict must be saved from this conversation's own run",
		"Retest verdicts are saved only by the retester during adjudication",
		"Retest verdicts are saved only by the single retester run or the retester's adjudication",
	} {
		locale.Register(msg, msg)
	}
}

func (s *Server) listActiveFindingRetests(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	items, err := pg.ListActiveFindingRetests(r.Context())
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"retests": items})
}

func (s *Server) listFindingRetests(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, locale.Text(responseLanguage(w), "bad finding id"))
		return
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
	items, err := pg.ListFindingRetests(id)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]any{"retests": items})
}

func (s *Server) startFindingRetest(w http.ResponseWriter, r *http.Request) {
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
		Notes        string   `json:"notes"`
		Participants []string `json:"participants"`
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	req.Notes = strings.TrimSpace(req.Notes)
	if utf8.RuneCountInString(req.Notes) > 4000 {
		writeErr(w, 400, locale.Text(responseLanguage(w), "Retest notes must not exceed 4000 characters"))
		return
	}
	// A joint retest keeps the retester as the primary agent (it owns the retest
	// lifecycle tools) and adds at most two more agents for the evidence pass.
	participants, err := s.chatParticipants(pg, req.Participants, responseLanguage(w))
	if err != nil {
		writeChatParticipantsError(w, err)
		return
	}
	if len(participants) > 1 {
		if !slices.Contains(participants, db.FindingRetestAgentKey) {
			writeErr(w, 400, locale.Text(responseLanguage(w), "A joint retest must include the retest agent"))
			return
		}
		participants = append([]string{db.FindingRetestAgentKey}, slices.DeleteFunc(slices.Clone(participants), func(key string) bool {
			return key == db.FindingRetestAgentKey
		})...)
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
	if code, err := s.validateRetestExecution(locale.FromRequest(r)); err != nil {
		writeError(w, code, err)
		return
	}
	retest, conv, created, err := pg.CreateFindingRetestWithParticipants(r.Context(), id, req.Notes, participants)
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
			s.finishRetest(retest.ID, "failed", locale.Text(responseLanguage(w), "The conversation is being cleaned up; retry the retest"), locale.FromRequest(r))
			writeErr(w, 409, locale.Text(responseLanguage(w), "The conversation is being cleaned up; retry the retest"))
			return
		}
		s.runConversationWithContext(r.Context(), conv, retest.InitialMessageForLanguage(locale.FromRequest(r)), busyKey)
	}
	code := http.StatusOK
	if created {
		code = http.StatusAccepted
	}
	writeJSON(w, code, map[string]any{"retest": retest, "created": created})
}

// validateRetestExecution is the shared admission for manual and queued retest
// starts: a missing/disabled retester or unbound lifecycle tool is 409, while an
// unavailable LLM or a stopping service is 503.
func (s *Server) validateRetestExecution(lang locale.Lang) (int, error) {
	if s == nil || s.m == nil || s.m.pg == nil {
		return http.StatusServiceUnavailable, locale.NewError("The retest agent is not configured")
	}
	a, err := s.m.pg.GetAgentByKey(db.FindingRetestAgentKey)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	if a == nil || !a.Enabled {
		return http.StatusConflict, locale.NewError("The finding retest agent is missing or disabled; configure retester in agent management")
	}
	for _, key := range []string{"get_finding_retest_context", "record_finding_retest_result"} {
		t, err := s.m.pg.GetTool(key)
		if err != nil {
			return http.StatusInternalServerError, err
		}
		if t == nil || !t.Enabled || !slices.Contains(t.Agents, a.Key) {
			return http.StatusConflict, locale.Errorf("Enable and bind this tool for the retest agent: %s", key)
		}
	}
	if s.resolveChatAgent(&db.Conversation{AgentKey: a.Key}) == nil {
		return http.StatusServiceUnavailable, locale.NewError(s.chatUnavailableReason(lang))
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		return http.StatusServiceUnavailable, locale.NewError("Service is stopping")
	}
	return 0, nil
}

// retestAdjudication marks the retester's final adjudication phase on the run
// context, so the verdict tool can distinguish it from the evidence/review passes.
type retestAdjudication struct {
	conversationID int64
	agentKey       string
}

type retestAdjudicationKey struct{}

func withRetestAdjudication(ctx context.Context, conversationID int64, agentKey string) context.Context {
	return context.WithValue(ctx, retestAdjudicationKey{}, retestAdjudication{conversationID: conversationID, agentKey: agentKey})
}

func retestAdjudicationFromContext(ctx context.Context) (retestAdjudication, bool) {
	v, ok := ctx.Value(retestAdjudicationKey{}).(retestAdjudication)
	return v, ok
}

// authorizeRetestResult allows a verdict write only from the retester's own
// single-agent run or the retester's marked adjudication phase. The decision
// uses the runtime session identity, never the conversation id alone.
func (s *Server) authorizeRetestResult(ctx context.Context, convID int64) error {
	if convID <= 0 {
		return locale.NewError("This conversation has no retest record; start a retest from finding details")
	}
	runConvID, agentKey, ok := db.ParseConversationSession(agent.RunInfoFrom(ctx).SessionID)
	if !ok || runConvID != convID {
		return locale.NewError("A retest verdict must be saved from this conversation's own run")
	}
	if adj, ok := retestAdjudicationFromContext(ctx); ok {
		if adj.conversationID != convID || adj.agentKey != db.FindingRetestAgentKey {
			return locale.NewError("Retest verdicts are saved only by the retester during adjudication")
		}
		if agentKey != "" && agentKey != adj.agentKey {
			return locale.NewError("Retest verdicts are saved only by the retester during adjudication")
		}
		return nil
	}
	if agentKey != "" {
		return locale.NewError("Retest verdicts are saved only by the retester during adjudication")
	}
	c, err := s.m.pg.GetConversation(convID)
	if err != nil {
		return err
	}
	if c == nil || c.AgentKey != db.FindingRetestAgentKey || len(c.Participants) >= minChatParticipants {
		return locale.NewError("Retest verdicts are saved only by the single retester run or the retester's adjudication")
	}
	return nil
}

// Both tools derive the finding from server-owned conversation context. Tool
// arguments cannot redirect a result into a different finding or conversation.
func (s *Server) findingRetestTools(langs ...locale.Lang) []actool.CoreTool {
	lang := findingToolLanguage(langs)
	return []actool.CoreTool{
		roTool("get_finding_retest_context", locale.Text(lang, "Read the finding evidence snapshot, retest status, notes, and current task constraints for this retest conversation. Takes no arguments and can read only this conversation."),
			objSchema(map[string]any{}), func(ctx context.Context, _ json.RawMessage) (actool.Result, error) {
				r, err := s.m.pg.FindingRetestForConversation(ctx, intercept.ConvIDFromContext(ctx))
				if err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				if r == nil {
					// A chain-analysis specialist has no retest row; give it the same
					// stored selection the analyst reads instead of failing.
					payload, err := s.chainContextPayload(ctx, intercept.ConvIDFromContext(ctx))
					if err != nil {
						return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
					}
					if payload != nil {
						return jsonResult(payload)
					}
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "This conversation has no retest record; start a retest from finding details")), nil
				}
				var constraints []db.Constraint
				f, err := s.m.pg.GetFinding(r.FindingID)
				if err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				if f != nil && f.TaskID != nil {
					if task, ok := s.m.Task(strconv.FormatInt(*f.TaskID, 10)); ok {
						constraints, err = task.Store.ListConstraints()
						if err != nil {
							return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
						}
					}
				}
				return jsonResult(map[string]any{"retest": r, "current_constraints": constraints})
			}),
		wrTool("record_finding_retest_result", locale.Text(lang, "Save the sole conclusion for the current retest conversation, preserving the original finding evidence and report. When the conversation completes successfully with verdict fixed, the system marks the finding fixed; other verdicts preserve its status. Supply evidence from checks actually performed and explain blockers when the result cannot be confirmed."),
			objSchema(map[string]any{
				"verdict":  map[string]any{"type": "string", "enum": []string{"reproduced", "fixed", "inconclusive"}},
				"summary":  strParam(locale.Text(lang, "Summary of this retest conclusion")),
				"evidence": strParam(locale.Text(lang, "Markdown: steps actually performed, observations, controls, and basis for the conclusion; if inconclusive, list completed checks and blockers")),
			}, "verdict", "summary", "evidence"), func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
				var a struct {
					Verdict  string `json:"verdict"`
					Summary  string `json:"summary"`
					Evidence string `json:"evidence"`
				}
				if err := json.Unmarshal(in, &a); err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				convID := intercept.ConvIDFromContext(ctx)
				if err := s.authorizeRetestResult(ctx, convID); err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				if err := s.m.pg.RecordFindingRetestResult(ctx, convID, a.Verdict, a.Summary, a.Evidence); err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				return jsonResult(map[string]any{"saved": true, "verdict": a.Verdict})
			}),
	}
}

// Seed the editable agent atomically, without an automatic discovery trigger.
// Once seeded, user edits/deletion survive restarts; a pre-existing key is kept.
func (s *Server) seedFindingRetester() error {
	for _, t := range s.findingRetestTools() {
		schema, _ := json.Marshal(t.InputSchema())
		bindings, _ := json.Marshal([]string{db.FindingRetestAgentKey})
		if err := s.m.pg.SeedTool(t.Name(), t.Description(), schema, bindings); err != nil {
			return err
		}
	}
	const flag = "finding_retester_seed_v1"
	tx, err := s.m.pg.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock this migration, including concurrent server initialization.
	if _, err = tx.Exec(`SELECT pg_advisory_xact_lock(7337741010)`); err != nil {
		return err
	}
	var done string
	err = tx.QueryRow(`SELECT value FROM settings WHERE key=$1`, flag).Scan(&done)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if done == "true" {
		return nil
	}
	var id int64
	err = tx.QueryRow(`INSERT INTO agents(key,name,description,role,builtin,enabled)
	VALUES ($1,$2,$3,'assistant',false,true)
	ON CONFLICT (key) DO NOTHING RETURNING id`, db.FindingRetestAgentKey, locale.Text(locale.En, "Finding retest"), locale.Text(locale.En, "Started manually from finding details; reads original evidence and saves an independent retest conclusion.")).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if id > 0 {
		var pid int64
		if err = tx.QueryRow(`INSERT INTO agent_prompts(agent_id,version,template_text,note,updated_by)
		VALUES ($1,1,$2,$3,'system') RETURNING id`, id, agent.RetesterDefaultPrompt, locale.Text(locale.En, "Built-in default")).Scan(&pid); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE agents SET current_prompt_id=$1 WHERE id=$2`, pid, id); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT INTO settings(key,value) VALUES ($1,'true') ON CONFLICT(key) DO UPDATE SET value='true'`, flag); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) finishRetest(id int64, status, reason string, langs ...locale.Lang) {
	if err := s.m.pg.FinishFindingRetest(id, status, reason); err != nil {
		// Surface failure to the conversation runner rather than inventing a result.
		log.Printf(locale.Text(locale.First(langs), "[retest %d] finish: %v"), id, locale.ErrorMessage(locale.First(langs), err))
	}
}
