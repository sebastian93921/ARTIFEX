package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/intercept"
	"github.com/sebastianmkk/artifex/locale"
)

// A chat thread may queue retests for findings it already discussed. Child
// retests run strictly one at a time per parent (the queue's partial unique
// index enforces it), reuse the manual retest lifecycle, and each child thread
// is linked to its parent for navigation. The queue never accepts targets:
// only IDs of existing findings, whose stored snapshot/assets/constraints are
// what the retester receives.
// Queue-specific user-facing reasons; registered here like other server-owned
// bundles because the locale catalogs are edited outside this feature.
func init() {
	for _, msg := range []string{
		"The conversation is busy or being cleaned; the queued retest did not start",
		"Queued retest failed: %v",
		"[retest queue %d] claim attempt %d: %v",
		"[retest queue %d] item %d panicked: %v",
		"[retest queue %d] pending: %v",
		"[retest queue %d] finish %s: %v",
		"[retest queue %d] link active retest: %v",
		"[retest queue %d] link child: %v",
	} {
		locale.Register(msg, msg)
	}
}

const maxQueuedRetestWait = 600 * time.Second

const maxForwardedRetestEvidenceRunes = 12000

// Queue pump timing: claim errors are retried with a bounded backoff, and a
// pump that could not claim because another worker owns the single running slot
// pauses before restarting instead of spinning on claim/pending checks.
// Terminal queue writes retry with a capped backoff so a transient DB error
// cannot leave a claimed row running; service cancellation stops the retry.
const (
	retestQueueClaimAttempts    = 3
	retestQueueClaimBackoff     = 200 * time.Millisecond
	retestQueueRestartPause     = 500 * time.Millisecond
	retestQueueFinishBackoff    = 25 * time.Millisecond
	retestQueueFinishMaxBackoff = 400 * time.Millisecond
)

// The chat panel polls the queue; keep each list response small by previewing
// evidence here (the full text stays in the child transcript and the collect tool).
const maxListedRetestEvidenceRunes = 1200

// findingRetestQueueTools exposes the explicit queue mechanism to the main chat.
func (s *Server) findingRetestQueueTools(langs ...locale.Lang) []actool.CoreTool {
	lang := findingToolLanguage(langs)
	return []actool.CoreTool{
		wrTool("queue_finding_retests",
			locale.Text(lang, "Queue independent retests for existing findings discussed in this conversation. Pass only finding IDs; there are no target, scope, or URL arguments. Retests run strictly one at a time, at most %d pending or running per conversation, and each gets its own child conversation linked to this one. Duplicate or already-active retests are not started twice. Read the results with collect_finding_retest_results before drawing a conclusion.", db.MaxQueuedFindingRetests),
			objSchema(map[string]any{
				"finding_ids": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "integer"},
					"description": locale.Text(lang, "Existing finding IDs to retest, in queue order"),
				},
				"notes": strParam(locale.Text(lang, "Optional notes for every queued retest")),
			}, "finding_ids"),
			func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
				var a struct {
					FindingIDs []json.RawMessage `json:"finding_ids"`
					Notes      string            `json:"notes"`
				}
				if err := json.Unmarshal(in, &a); err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				notes := strings.TrimSpace(a.Notes)
				if utf8.RuneCountInString(notes) > 4000 {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "Retest notes must not exceed 4000 characters")), nil
				}
				ids, invalid := parseFindingIDList(a.FindingIDs)
				if len(invalid) > 0 {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "Invalid finding ID: %s", strings.Join(invalid, ", "))), nil
				}
				if len(ids) == 0 {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "Provide at least one finding ID")), nil
				}
				if len(ids) > db.MaxQueuedFindingRetests {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "Queue at most %d retests at a time", db.MaxQueuedFindingRetests)), nil
				}
				convID := intercept.ConvIDFromContext(ctx)
				if convID <= 0 {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "This tool can only be used inside a chat conversation")), nil
				}
				if err := s.validateRetestQueueParent(ctx, convID); err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				// A chain analysis may only confirm links inside its selected
				// findings; it must never widen the target set.
				if analysis, err := s.m.pg.ChainAnalysisForConversation(ctx, convID); err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				} else if analysis != nil {
					allowed := make(map[int64]bool, len(analysis.FindingIDs))
					for _, findingID := range analysis.FindingIDs {
						allowed[findingID] = true
					}
					for _, findingID := range ids {
						if !allowed[findingID] {
							return actool.Errorf(locale.Text(locale.FromContext(ctx), "This chain analysis can only retest findings selected for it: %s", missingText(analysis.FindingIDs))), nil
						}
					}
				}
				queued, duplicates, missing, err := s.m.pg.EnqueueConversationRetests(ctx, convID, ids, notes, db.MaxQueuedFindingRetests)
				// The pump is idempotent and exits immediately when nothing is
				// pending. Start it for every outcome: the enqueue can commit and
				// then fail its readback, and a duplicate-only response may be the
				// only retry after a pump was lost — neither may strand work.
				s.startRetestQueuePump(convID, locale.FromContext(ctx))
				if err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				return jsonResult(map[string]any{
					"queued":     queued,
					"duplicates": missingText(duplicates),
					"missing":    missingText(missing),
					"max":        db.MaxQueuedFindingRetests,
					"next":       locale.Text(locale.FromContext(ctx), "Retests run sequentially in their own child conversations. Call collect_finding_retest_results to read verdict and evidence before consolidating the findings."),
				})
			}),
		roTool("collect_finding_retest_results",
			locale.Text(lang, "Read this conversation's queued retest status and each completed retest's verdict, summary and evidence. wait_seconds waits up to %d seconds for pending/running retests to finish (0 reads the current state). Consolidate severity only from the returned evidence; this tool never changes a finding or its severity.", int(maxQueuedRetestWait/time.Second)),
			objSchema(map[string]any{
				"wait_seconds": map[string]any{
					"type":        "integer",
					"minimum":     0,
					"maximum":     int(maxQueuedRetestWait / time.Second),
					"description": locale.Text(lang, "Wait up to this many seconds for queued retests to finish; 0 returns the current state"),
				},
			}),
			func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
				var a struct {
					WaitSeconds int `json:"wait_seconds"`
				}
				_ = json.Unmarshal(in, &a)
				wait := time.Duration(a.WaitSeconds) * time.Second
				if wait < 0 {
					wait = 0
				}
				if wait > maxQueuedRetestWait {
					wait = maxQueuedRetestWait
				}
				convID := intercept.ConvIDFromContext(ctx)
				if convID <= 0 {
					return actool.Errorf(locale.Text(locale.FromContext(ctx), "This tool can only be used inside a chat conversation")), nil
				}
				items, err := s.waitForConversationRetests(ctx, convID, wait)
				if err != nil {
					return actool.Errorf(locale.ErrorMessage(locale.FromContext(ctx), err)), nil
				}
				lang := locale.FromContext(ctx)
				out := make([]map[string]any, 0, len(items))
				pending := 0
				for _, item := range items {
					if queuedRetestActive(item) {
						pending++
					}
					out = append(out, map[string]any{
						"finding_id":      strconv.FormatInt(item.FindingID, 10),
						"finding_title":   item.FindingTitle,
						"status":          item.Status,
						"retest_status":   item.RetestStatus,
						"verdict":         item.Verdict,
						"summary":         item.Summary,
						"evidence":        boundForward(item.Evidence, maxForwardedRetestEvidenceRunes, lang),
						"error":           item.Error,
						"conversation_id": item.ConversationID,
						"retest_id":       item.RetestID,
					})
				}
				return jsonResult(map[string]any{
					"retests":  out,
					"total":    len(items),
					"pending":  pending,
					"guidance": locale.Text(lang, "Summarize the consolidated assessment in this conversation and cite the child retest evidence for every conclusion. A severity change needs that evidence; do not raise or lower severity from discussion alone."),
				})
			}),
	}
}

// validateRetestQueueParent keeps the queue one level deep and outside retest
// threads: only a top-level chat may schedule children.
func (s *Server) validateRetestQueueParent(ctx context.Context, convID int64) error {
	c, err := s.m.pg.GetConversation(convID)
	if err != nil {
		return err
	}
	if c == nil {
		return locale.NewError("conversation not found")
	}
	if c.ParentConversationID != nil {
		return locale.NewError("A queued retest conversation cannot queue more retests")
	}
	r, err := s.m.pg.FindingRetestForConversation(ctx, convID)
	if err != nil {
		return err
	}
	if r != nil {
		return locale.NewError("A retest conversation cannot queue more retests")
	}
	return nil
}

// parseFindingIDList accepts JSON numbers and numeric strings, returning the
// rejected raw values so the tool can name them.
func parseFindingIDList(raw []json.RawMessage) ([]int64, []string) {
	seen := map[int64]struct{}{}
	out := []int64{}
	var invalid []string
	for _, entry := range raw {
		id := parseProfileID(entry) // number or numeric string
		if id <= 0 {
			invalid = append(invalid, strings.Trim(string(entry), `"`))
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, invalid
}

func missingText(ids []int64) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, strconv.FormatInt(id, 10))
	}
	return out
}

// queuedRetestActive reports whether a queue entry still has work in flight.
// A skipped entry is terminal by itself, but the retest it linked may be a
// manual/unrelated run that is still pending or running.
func queuedRetestActive(item *db.ConversationRetest) bool {
	if item.Status == "pending" || item.Status == "running" {
		return true
	}
	return item.RetestStatus == "pending" || item.RetestStatus == "running"
}

// waitForConversationRetests polls a queue until it is idle, the wait budget
// expires, or the turn is cancelled.
func (s *Server) waitForConversationRetests(ctx context.Context, convID int64, wait time.Duration) ([]*db.ConversationRetest, error) {
	deadline := time.Now().Add(wait)
	for {
		items, err := s.m.pg.ListConversationRetests(ctx, convID)
		if err != nil {
			return nil, err
		}
		active := false
		for _, item := range items {
			if queuedRetestActive(item) {
				active = true
				break
			}
		}
		if !active || wait <= 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return items, nil
		}
		select {
		case <-time.After(1500 * time.Millisecond):
		case <-ctx.Done():
			return items, nil
		}
	}
}

// startRetestQueuePump runs at most one drain loop per parent conversation.
func (s *Server) startRetestQueuePump(parentConvID int64, lang locale.Lang) {
	s.retestQueueMu.Lock()
	if s.retestQueuePumps == nil {
		s.retestQueuePumps = map[int64]bool{}
	}
	if s.retestQueuePumps[parentConvID] {
		s.retestQueueMu.Unlock()
		return
	}
	s.retestQueuePumps[parentConvID] = true
	s.retestQueueMu.Unlock()
	go s.runRetestQueuePump(parentConvID, lang)
}

// claimQueuedRetest claims the next item, retrying transient failures with a
// bounded backoff so one blip does not end the drain for this conversation.
func (s *Server) claimQueuedRetest(ctx context.Context, parentConvID int64, lang locale.Lang) (*db.ConversationRetest, error) {
	var lastErr error
	for attempt := 0; attempt < retestQueueClaimAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * retestQueueClaimBackoff):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		item, err := s.m.pg.ClaimNextConversationRetest(ctx, parentConvID)
		if err == nil {
			return item, nil
		}
		lastErr = err
		log.Printf(locale.Text(lang, "[retest queue %d] claim attempt %d: %v"), parentConvID, attempt+1, err)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

// finishQueuedRetest persists a terminal queue status, retrying a transient
// write failure with capped backoff while the service is live. The DB update is
// conditional, so a row already sealed terminal (for example by a user stop) is
// a successful no-op and the retry never overwrites it.
func (s *Server) finishQueuedRetest(itemID int64, status, reason string) {
	delay := retestQueueFinishBackoff
	for {
		err := s.m.pg.FinishConversationRetest(itemID, status, reason)
		if err == nil {
			return
		}
		log.Printf(locale.Text(locale.ServerDefault(), "[retest queue %d] finish %s: %v"), itemID, status, err)
		select {
		case <-time.After(delay):
		case <-s.ctx.Done():
			return
		}
		if delay < retestQueueFinishMaxBackoff {
			delay *= 2
			if delay > retestQueueFinishMaxBackoff {
				delay = retestQueueFinishMaxBackoff
			}
		}
	}
}

// linkQueuedRetest records the child retest and conversation on a claimed queue
// row, retrying a transient write failure with capped backoff while the service
// is live. Only the link write is retried; the child turn is never re-executed.
// A false result with no error means the row is already terminal (for example a
// stop won, or the parent was deleted), so the caller must not finish it again.
func (s *Server) linkQueuedRetest(itemID, retestID int64, conversationID *int64, failureFormat string) (bool, error) {
	delay := retestQueueFinishBackoff
	for {
		linked, err := s.m.pg.LinkConversationRetest(itemID, retestID, conversationID)
		if err == nil {
			return linked, nil
		}
		log.Printf(locale.Text(locale.ServerDefault(), failureFormat), itemID, err)
		select {
		case <-time.After(delay):
		case <-s.ctx.Done():
			return false, err
		}
		if delay < retestQueueFinishMaxBackoff {
			delay *= 2
			if delay > retestQueueFinishMaxBackoff {
				delay = retestQueueFinishMaxBackoff
			}
		}
	}
}

// runRetestQueuePump drains one parent's queue in order. The child run is
// synchronous, so the next retest cannot start before the previous one ends.
func (s *Server) runRetestQueuePump(parentConvID int64, lang locale.Lang) {
	restart := true
	claimed := 0
	defer func() {
		if r := recover(); r != nil {
			log.Printf(locale.Text(lang, "[retest queue %d] pump panicked: %v"), parentConvID, r)
			restart = false
		}
		s.retestQueueMu.Lock()
		delete(s.retestQueuePumps, parentConvID)
		s.retestQueueMu.Unlock()
		// An enqueue that saw this pump registered may have added work after the
		// final claim; restart only when the queue really still has pending items
		// and the pump is not failing for an external reason.
		if !restart || s.ctx.Err() != nil {
			return
		}
		pending, err := s.m.pg.PendingConversationRetest(parentConvID)
		if err != nil {
			// The readback failed, so the queue cannot be proven empty. Keep
			// retrying while the service lives rather than stranding work.
			log.Printf(locale.Text(lang, "[retest queue %d] pending: %v"), parentConvID, err)
		} else if !pending {
			return
		}
		// A pump that never claimed was blocked by another worker's single running
		// slot or by a transient claim error; likewise pause after a failed pending
		// readback. Either way the retry must be spaced, not a spin.
		if claimed == 0 || err != nil {
			select {
			case <-time.After(retestQueueRestartPause):
			case <-s.ctx.Done():
				return
			}
		}
		s.startRetestQueuePump(parentConvID, lang)
	}()
	ctx := locale.WithLang(s.ctx, lang)
	for s.ctx.Err() == nil {
		item, err := s.claimQueuedRetest(ctx, parentConvID, lang)
		if err != nil {
			// Let the deferred pending/backoff path retry a transient claim error
			// instead of ending this conversation's drain permanently.
			log.Printf(locale.Text(lang, "[retest queue %d] claim: %v"), parentConvID, err)
			return
		}
		if item == nil {
			return
		}
		claimed++
		s.runQueuedRetestSafely(ctx, item, lang)
	}
}

// runQueuedRetestSafely isolates one item: a panic seals only that item failed
// (when it is still nonterminal) and the pump keeps draining the rest.
func (s *Server) runQueuedRetestSafely(ctx context.Context, item *db.ConversationRetest, lang locale.Lang) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf(locale.Text(lang, "[retest queue %d] item %d panicked: %v"), item.ParentConversationID, item.ID, r)
			s.finishQueuedRetest(item.ID, "failed", locale.Text(lang, "Queued retest failed: %v", r))
		}
	}()
	s.runQueuedRetest(ctx, item, lang)
}

// admitQueuedRetestRun is the queue lane's call into the shared per-conversation
// admission contract. A variable so tests can simulate cleanup holding the
// freshly created child conversation.
var admitQueuedRetestRun = func(s *Server, busyKey string) bool { return s.admitConversationRun(busyKey) }

// releaseQueuedRun drops a run registration that never reached the turn.
func (s *Server) releaseQueuedRun(busyKey string) {
	s.chatMu.Lock()
	delete(s.chatCancel, busyKey)
	delete(s.chatBusy, busyKey)
	delete(s.chatSteer, busyKey)
	s.chatMu.Unlock()
}

// runQueuedRetest performs one queue item: the same execution admission as a
// manual retest, child creation that honours a stop won after the claim, then a
// synchronous child turn and the sealed retest outcome copied onto the queue row.
func (s *Server) runQueuedRetest(ctx context.Context, item *db.ConversationRetest, lang locale.Lang) {
	// A disabled/missing retester, disabled or unbound lifecycle tool, missing
	// LLM, or stopping service must fail the item before any child row or model
	// call exists — the same gate the manual start endpoint applies.
	if _, err := s.validateRetestExecution(lang); err != nil {
		s.finishQueuedRetest(item.ID, "failed", locale.ErrorMessage(lang, err))
		return
	}
	retest, conv, created, err := s.m.pg.CreateQueuedFindingRetest(ctx, item.ID, item.FindingID, item.Notes, item.ParentConversationID)
	if errors.Is(err, db.ErrQueuedRetestStopped) {
		s.finishQueuedRetest(item.ID, "stopped", locale.Text(lang, "Queue stopped before the retest started"))
		return
	}
	if err != nil {
		s.finishQueuedRetest(item.ID, "failed", locale.ErrorMessage(lang, err))
		return
	}
	if !created {
		// The active retest belongs to another run: link it for readback but never
		// seal it, and do nothing when a stop already closed the queue row. The
		// link write retries a transient error so the claimed row is not stranded.
		linked, err := s.linkQueuedRetest(item.ID, retest.ID, retest.ConversationID, "[retest queue %d] link active retest: %v")
		if err != nil || !linked {
			return
		}
		s.finishQueuedRetest(item.ID, "skipped", locale.Text(lang, "A retest for this finding is already active; it was not started again"))
		return
	}
	linked, err := s.linkQueuedRetest(item.ID, retest.ID, &conv.ID, "[retest queue %d] link child: %v")
	if err != nil || !linked {
		// A stop won between creation and linking (or the service is stopping):
		// seal only the child we created.
		reason := locale.Text(lang, "Queue stopped before the retest started")
		if err := s.m.pg.FinishFindingRetest(retest.ID, "stopped", reason); err != nil {
			log.Printf(locale.Text(lang, "[retest queue %d] seal stopped child: %v"), item.ParentConversationID, err)
		}
		s.finishQueuedRetest(item.ID, "stopped", reason)
		return
	}
	busyKey := s.convBusyKey(conv.ID)
	if !admitQueuedRetestRun(s, busyKey) {
		reason := locale.Text(lang, "The conversation is busy or being cleaned; the queued retest did not start")
		_ = s.m.pg.FinishFindingRetest(retest.ID, "failed", reason)
		s.finishQueuedRetest(item.ID, "failed", reason)
		return
	}
	// Register cancellation before the first model call. A stop that lands before
	// this registration is visible in the queue status checked next; a stop after
	// it finds chatCancel and aborts the turn.
	runCtx, cancel := s.conversationRunContext(conv.ID, busyKey)
	runCtx = locale.WithLang(runCtx, lang)
	queueStatus, statusErr := s.m.pg.ConversationRetestStatus(item.ID)
	if statusErr != nil || queueStatus != "running" {
		cancel(agent.AbortChatStoppedByUser)
		s.releaseQueuedRun(busyKey)
		if statusErr != nil {
			reason := locale.ErrorMessage(lang, statusErr)
			_ = s.m.pg.FinishFindingRetest(retest.ID, "failed", reason)
			s.finishQueuedRetest(item.ID, "failed", reason)
			return
		}
		reason := locale.Text(lang, "Queue stopped before the retest started")
		if err := s.m.pg.FinishFindingRetest(retest.ID, "stopped", reason); err != nil {
			log.Printf(locale.Text(lang, "[retest queue %d] seal stopped child: %v"), item.ParentConversationID, err)
		}
		s.finishQueuedRetest(item.ID, "stopped", reason)
		return
	}
	s.runConversationTurn(runCtx, cancel, conv, retest.InitialMessageForLanguage(lang), busyKey)
	status, reason := "failed", ""
	if done, err := s.m.pg.FindingRetestByID(retest.ID); err != nil {
		reason = locale.ErrorMessage(lang, err)
	} else if done != nil {
		switch done.Status {
		case "completed", "failed", "stopped":
			status = done.Status
		}
		reason = done.Error
	}
	s.finishQueuedRetest(item.ID, status, reason)
}

// retestQueueToolStore is the DB subset used by the one-time queue-tool binding
// repair; a regression test injects a failed seed/bind through it.
type retestQueueToolStore interface {
	SeedTool(key, desc string, schema, agents json.RawMessage) error
	GetSetting(key string) (value string, ok bool, err error)
	AddAgentToToolBinding(agentKey string, keys []string) error
	SetSetting(key, value string) error
}

// seedFindingRetestQueueTools registers the tools and binds them to the
// chat-facing assistant agents (first insert), plus a one-time binding repair
// for databases whose rows predate this feature.
func (s *Server) seedFindingRetestQueueTools() {
	s.seedFindingRetestQueueToolsIn(s.m.pg)
}

func (s *Server) seedFindingRetestQueueToolsIn(pg retestQueueToolStore) {
	bindings, _ := json.Marshal([]string{"auto", "pentest"})
	ok := true
	for _, t := range s.findingRetestQueueTools() {
		schema, _ := json.Marshal(t.InputSchema())
		if err := pg.SeedTool(t.Name(), t.Description(), schema, bindings); err != nil {
			log.Printf(locale.Text(locale.ServerDefault(), "[retest queue] seed %s: %v"), t.Name(), err)
			ok = false
		}
	}
	const flag = "finding_retest_queue_bindings_v1"
	if v, _, _ := pg.GetSetting(flag); v == "true" {
		return
	}
	keys := []string{"queue_finding_retests", "collect_finding_retest_results"}
	for _, agentKey := range []string{"auto", "pentest"} {
		if err := pg.AddAgentToToolBinding(agentKey, keys); err != nil {
			log.Printf(locale.Text(locale.ServerDefault(), "[retest queue] bind %s: %v"), agentKey, err)
			ok = false
		}
	}
	// Only record success after every seed and bind succeeded; otherwise the
	// next startup must retry instead of leaving the tools unbound forever.
	if !ok {
		return
	}
	_ = pg.SetSetting(flag, "true")
}

// listConversationRetests returns a parent's queue for the chat panel. Evidence
// is previewed, not dumped: the child transcript and the collect tool hold the
// full text, so the 2s panel poll stays small.
func (s *Server) listConversationRetests(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	items, err := pg.ListConversationRetests(r.Context(), c.ID)
	if err != nil {
		writeError(w, 500, err)
		return
	}
	lang := responseLanguage(w)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		evidence, truncated := boundForwardFlag(item.Evidence, maxListedRetestEvidenceRunes, lang)
		out = append(out, map[string]any{
			"id":                     item.ID,
			"parent_conversation_id": item.ParentConversationID,
			"finding_id":             strconv.FormatInt(item.FindingID, 10),
			"finding_title":          item.FindingTitle,
			"finding_severity":       item.FindingSeverity,
			"position":               item.Position,
			"status":                 item.Status,
			"retest_status":          item.RetestStatus,
			"verdict":                item.Verdict,
			"notes":                  item.Notes,
			"summary":                item.Summary,
			"evidence":               evidence,
			"evidence_truncated":     truncated,
			"error":                  item.Error,
			"retest_id":              item.RetestID,
			"conversation_id":        item.ConversationID,
			"created_at":             item.CreatedAt,
			"started_at":             item.StartedAt,
			"finished_at":            item.FinishedAt,
		})
	}
	writeJSON(w, 200, map[string]any{"retests": out})
}

// boundForwardFlag truncates one forwarded block on a rune boundary and reports
// whether it cut text.
func boundForwardFlag(text string, max int, lang locale.Lang) (string, bool) {
	runes := []rune(text)
	if len(runes) <= max {
		return text, false
	}
	return string(runes[:max]) + "\n" + locale.Text(lang, "…(truncated for forwarding; %d characters total)", len(runes)), true
}

// stopConversationRetests cancels a parent's queue: pending items stop now and
// the running child's turn is aborted, which seals its retest as stopped.
func (s *Server) stopConversationRetests(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	pending, running, conversations, err := pg.StopQueuedConversationRetests(r.Context(), c.ID, locale.Text(responseLanguage(w), "Queue stopped by the user"))
	if err != nil {
		writeError(w, 500, err)
		return
	}
	for _, id := range conversations {
		s.cancelConversation(id)
	}
	writeJSON(w, 200, map[string]any{"stopped": pending, "running": running})
}

// cancelChildConversations aborts the owned child turns of a parent before the
// parent's cascade deletes their rows, and returns their ids so the caller can
// remove the workspaces the cascade leaves behind.
func (s *Server) cancelChildConversations(parentConvID int64) []int64 {
	ids, err := s.m.pg.ChildConversationIDs(parentConvID)
	if err != nil {
		log.Printf(locale.Text(locale.ServerDefault(), "[conv %d] child retests: %v"), parentConvID, err)
		return nil
	}
	for _, id := range ids {
		s.cancelConversation(id)
	}
	return ids
}
