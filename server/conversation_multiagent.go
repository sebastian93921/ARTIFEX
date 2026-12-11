package server

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/locale"
)

// A joint turn is a bounded discussion: one evidence pass per participant, one
// review/rebuttal pass per participant, then a single adjudication by the
// primary participant. Nothing loops, so a 3-agent thread runs at most 7 agent
// turns; each forwarded block is truncated to keep the prompts bounded.
const maxForwardedEvidenceRunes = 6000

// multiAgentSessionID names one participant's isolated transcript session, so
// each agent keeps its own history even though the thread is shared.
func multiAgentSessionID(convID int64, agentKey string) string {
	return "conv-" + strconv.FormatInt(convID, 10) + "-p-" + agentKey
}

// legacySessionTranscript reports whether the conversation already has a
// single-agent transcript. Expansion resumes that history for the primary
// participant instead of starting a fresh per-participant session.
func (s *Server) legacySessionTranscript(convID int64) bool {
	if s.m == nil || s.m.dir == "" || convID <= 0 {
		return false
	}
	info, err := os.Stat(filepath.Join(s.m.dir, "transcripts", s.convBusyKey(convID)+".jsonl"))
	return err == nil && info.Mode().IsRegular()
}

// runMultiAgentTurn coordinates one user turn for a joint conversation. It
// returns an error only when the whole turn produced nothing usable, so a turn
// where one participant failed still completes with the others' evidence.
func (s *Server) runMultiAgentTurn(ctx context.Context, c *db.Conversation, msg string, emit func(db.Activity)) error {
	lang := locale.FromContext(ctx)
	participants, err := s.loadChatParticipants(c, lang)
	if err != nil {
		return err
	}
	primary := participants[0]
	resumeLegacy := s.legacySessionTranscript(c.ID)
	sessionFor := func(a *db.Agent) string {
		if resumeLegacy && a.Key == primary.Key {
			return s.convBusyKey(c.ID)
		}
		return multiAgentSessionID(c.ID, a.Key)
	}

	// Total wall-clock bound: the sum of the participants' own run budgets, and
	// every individual call also keeps its per-agent limit.
	var total time.Duration
	for _, a := range participants {
		total += time.Duration(a.RunSecs) * time.Second
	}
	deadline := time.Time{}
	if total > 0 {
		deadline = time.Now().Add(total)
	}

	busyKey := s.convBusyKey(c.ID)
	keys := make([]string, 0, len(participants))
	for _, a := range participants {
		keys = append(keys, a.Key)
	}
	s.setSteeringParticipants(busyKey, keys)

	// The adjudicator is the last actor and therefore the only participant whose
	// final drain closes the turn's steerable window; everyone else leaves the
	// active roster as they finish, so phase-3 queue depth stays honest.
	adjudicator := participants[0]
	adjudicatorKey := participants[0].Key
	// Only the phase-3 call may close the turn's steerable window: an earlier
	// participant's final drain must leave the queue open for everyone after it.
	finalPhase := false
	evidenceKeys := map[string]bool{}
	reviewed := map[string]bool{}
	// syncActive narrows the roster to the participants that can still receive
	// guidance: the adjudicator plus anyone with evidence not yet reviewed.
	syncActive := func() {
		active := []string{adjudicatorKey}
		for _, a := range participants {
			if a.Key == adjudicatorKey || reviewed[a.Key] || !evidenceKeys[a.Key] {
				continue
			}
			active = append(active, a.Key)
		}
		s.setSteeringParticipants(busyKey, active)
	}
	run := func(runCtx context.Context, a *db.Agent, prompt string) (string, error) {
		if err := runCtx.Err(); err != nil {
			return "", err
		}
		// The participant's own binding wins, then the conversation's profile,
		// then the global config — the same precedence a single-agent turn uses,
		// resolved per participant so each agent gets its own profile and prompt.
		ca := s.resolveChatAgent(&db.Conversation{AgentKey: a.Key, LLMProfileID: c.LLMProfileID})
		if ca == nil {
			return "", locale.Errorf("%s has no usable LLM configuration", a.Name)
		}
		budget := time.Duration(a.RunSecs) * time.Second
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return "", locale.NewError("The joint conversation reached its time limit")
			}
			if budget <= 0 || remaining < budget {
				budget = remaining
			}
		}
		// The tracker fences this participant call: guidance it answers is committed
		// turn by turn, guidance drained but never answered is handed back, and no
		// drain is possible after the call returns (orphaned streaming tool hooks).
		tracker := &steeringTurnTracker{}
		runCtx = agent.WithChatSteeringTurnHooks(runCtx, tracker.begin, tracker.commit, tracker.end)
		runCtx = agent.WithChatSteeringDrains(runCtx, func(participant string) func() []string {
			return func() []string { return s.trackedDrain(busyKey, participant, tracker) }
		})
		runCtx = agent.WithChatSteeringSeal(runCtx, func(participant string) []string {
			if finalPhase && participant == adjudicatorKey {
				return s.trackedSeal(runCtx, busyKey, participant, tracker)
			}
			return s.trackedDrain(busyKey, participant, tracker)
		})
		// Drain and commit in one step, right before the model call starts: guidance
		// accepted before this participant's first call is IN the prompt, so it
		// never answers blind and then rewrites the same phase steered.
		steering := s.trackedDrain(busyKey, a.Key, tracker)
		if len(steering) > 0 {
			prompt += jointSteeringSection(locale.FromContext(runCtx), steering)
		}
		callCtx, cancelCall := context.WithCancel(runCtx)
		text, err := ca.Chat(callCtx, a.Key, sessionFor(a), prompt, a.MaxTurns, budget, a.WebSearch, emit)
		cancelCall()
		if uncommitted := tracker.closeAndTake(); len(uncommitted) > 0 {
			s.requeueConversationSteering(busyKey, a.Key, uncommitted)
		}
		return text, err
	}

	// Phase 1 — evidence pass, in participant order.
	evidence := make(map[string]string, len(participants))
	var lastErr error
	for _, a := range participants {
		text, err := run(ctx, a, evidencePrompt(lang, a, participants, msg))
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
			reportParticipantFailure(emit, a, locale.Text(lang, "evidence pass"), err, lang)
			continue
		}
		evidence[a.Key] = text
		evidenceKeys[a.Key] = true
	}
	if len(evidence) == 0 {
		if lastErr == nil {
			lastErr = locale.NewError("No participant completed the evidence pass")
		}
		return lastErr
	}
	// Phase 1 decided who can still speak: a participant without evidence is gone.
	adjudicator = participants[0]
	if !evidenceKeys[adjudicator.Key] {
		for _, a := range participants {
			if evidenceKeys[a.Key] {
				adjudicator = a
				break
			}
		}
	}
	adjudicatorKey = adjudicator.Key
	syncActive()

	// Phase 2 — review/rebuttal: each participant sees the others' evidence.
	reviews := make(map[string]string, len(evidence))
	for _, a := range participants {
		if _, ok := evidence[a.Key]; !ok {
			continue // already reported; the remaining agents still get to review
		}
		text, err := run(ctx, a, reviewPrompt(lang, a, participants, evidence, msg))
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			reportParticipantFailure(emit, a, locale.Text(lang, "review pass"), err, lang)
		} else {
			reviews[a.Key] = text
		}
		reviewed[a.Key] = true
		syncActive()
	}

	// Phase 3 — the adjudicator alone is left in the active steering roster, so the
	// queue depth counts only guidance it still owes.
	syncActive()
	finalPhase = true
	adjudicationCtx := ctx
	if adjudicator.Key == db.FindingRetestAgentKey {
		// Mark the retester's adjudication phase: the only joint phase allowed to
		// save a retest verdict.
		adjudicationCtx = withRetestAdjudication(ctx, c.ID, adjudicator.Key)
	}
	if adjudicator.Key == db.ChainAnalystAgentKey {
		// Mark the analyst's adjudication phase: the only joint phase allowed to
		// save a chain conclusion.
		adjudicationCtx = withChainAdjudication(adjudicationCtx, c.ID, adjudicator.Key)
	}
	if _, err := run(adjudicationCtx, adjudicator, adjudicationPrompt(lang, adjudicator, participants, evidence, reviews, msg)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reportParticipantFailure(emit, adjudicator, locale.Text(lang, "adjudication"), err, lang)
		return err
	}
	// The adjudicator's Chat already ran the turn's final drain under its own
	// budget. Close here so a completion that ended on budget/veto cannot leave the
	// window open; anything undelivered stays unmarked and is reported upstream.
	s.closeConversationSteering(ctx, busyKey)
	return nil
}

// jointSteeringSection appends guidance the participant accepted before its first
// model call, so a joint pass never answers blind and then writes a second,
// steered answer for the same phase.
func jointSteeringSection(lang locale.Lang, steering []string) string {
	if len(steering) == 0 {
		return ""
	}
	return locale.Text(lang, "\n\n── Live user steering ──\n%s", strings.Join(steering, "\n"))
}

// loadChatParticipants resolves the thread's participant keys to agent rows.
func (s *Server) loadChatParticipants(c *db.Conversation, lang locale.Lang) ([]*db.Agent, error) {
	out := make([]*db.Agent, 0, len(c.Participants))
	for _, key := range c.Participants {
		a, err := s.m.pg.GetAgentByKey(key)
		if err != nil {
			return nil, err
		}
		if a == nil || !a.Enabled {
			return nil, locale.Errorf("Agent %s is unavailable", key)
		}
		out = append(out, a)
	}
	if len(out) < minChatParticipants {
		return nil, locale.Errorf("A joint conversation needs at least %d agents", minChatParticipants)
	}
	return out, nil
}

// reportParticipantFailure records one agent's failure in its own lane and lets
// the turn continue, so a single broken participant cannot discard the others'
// work.
func reportParticipantFailure(emit func(db.Activity), a *db.Agent, phase string, err error, lang locale.Lang) {
	reason := locale.ErrorMessage(lang, err)
	emit(db.Activity{
		Worker:  a.Key,
		Kind:    "text",
		IsError: true,
		Summary: locale.Text(lang, "(%s · %s failed: %s)", phase, a.Name, reason),
		Detail:  reason,
	})
}

// participantRoster renders "Name (key)" for every participant.
func participantRoster(participants []*db.Agent) string {
	parts := make([]string, 0, len(participants))
	for _, a := range participants {
		parts = append(parts, a.Name+" ("+a.Key+")")
	}
	return strings.Join(parts, ", ")
}

// evidencePrompt asks one participant for its independent, evidence-based view.
func evidencePrompt(lang locale.Lang, self *db.Agent, participants []*db.Agent, msg string) string {
	return locale.Text(lang, "[Joint conversation · evidence pass]\nParticipants: %s. You are %s (%s).\nGive your own evidence-based assessment of the request below: what you verified from the available evidence, what you cannot confirm, and your severity or retest view with the reasoning behind it. Do not speculate beyond evidence; name what is missing. Start your reply with a line naming this phase and your agent name.\n\n── Request ──\n%s",
		participantRoster(participants), self.Name, self.Key, msg) + jointParticipantBoundary(lang)
}

// jointParticipantBoundary keeps evidence and review participants from trying to
// perform the adjudicator's file/result actions when the original request names
// deliverables they cannot access.
func jointParticipantBoundary(lang locale.Lang) string {
	return locale.Text(lang, "\n\n── Phase boundary ──\nIn this phase, you are an evidence/review participant, not the author. Do not write files, publish artifacts, or save the final conclusion (including save_chain_analysis_result or record_finding_retest_result), even if the request asks for it. Return your evidence or review as text; the adjudicator saves the deliverable.")
}

// reviewPrompt forwards the other participants' bounded evidence and asks for a
// structured rebuttal.
func reviewPrompt(lang locale.Lang, self *db.Agent, participants []*db.Agent, evidence map[string]string, msg string) string {
	var others strings.Builder
	for _, a := range participants {
		if a.Key == self.Key {
			continue
		}
		if text, ok := evidence[a.Key]; ok {
			others.WriteString("\n── " + a.Name + " (" + a.Key + ") ──\n" + boundForward(text, maxForwardedEvidenceRunes, lang) + "\n")
		}
	}
	return locale.Text(lang, "[Joint conversation · review pass]\nParticipants: %s. You are %s (%s).\nBelow is the evidence pass from the other participants. Confirm what holds, contest what does not, and state which evidence would settle each disagreement. Do not repeat your whole report. Start your reply with a line naming this phase and your agent name.\n\n── Request ──\n%s\n\n── Other participants' evidence ──\n%s",
		participantRoster(participants), self.Name, self.Key, msg, others.String()) + jointParticipantBoundary(lang)
}

// adjudicationPrompt asks the primary participant for the joint assessment.
func adjudicationPrompt(lang locale.Lang, self *db.Agent, participants []*db.Agent, evidence, reviews map[string]string, msg string) string {
	var b strings.Builder
	for _, a := range participants {
		if text, ok := evidence[a.Key]; ok {
			b.WriteString("\n── " + a.Name + " (" + a.Key + ") · evidence ──\n" + boundForward(text, maxForwardedEvidenceRunes, lang) + "\n")
		}
		if text, ok := reviews[a.Key]; ok {
			b.WriteString("\n── " + a.Name + " (" + a.Key + ") · review ──\n" + boundForward(text, maxForwardedEvidenceRunes, lang) + "\n")
		}
	}
	prompt := locale.Text(lang, "[Joint conversation · adjudication]\nParticipants: %s. You are %s (%s) and write the joint assessment.\nWeigh the evidence and reviews below and produce: 1) the agreed conclusions, 2) the points still unverified, 3) the final severity with its evidence-based rationale. Do not raise or lower severity on discussion alone — every change needs cited evidence. Start your reply with a line naming this phase and your agent name.\n\n── Request ──\n%s\n\n── Evidence and reviews ──\n%s",
		participantRoster(participants), self.Name, self.Key, msg, b.String())
	if self.Key == db.FindingRetestAgentKey {
		prompt += locale.Text(lang, "\n\nSave the joint conclusion with record_finding_retest_result: the verdict must follow the evidence, and the evidence field must cover the checks performed by every participant.")
	}
	if self.Key == db.ChainAnalystAgentKey {
		prompt += locale.Text(lang, "\n\nSave the joint conclusion with save_chain_analysis_result: every link must match the evidence and reviews above, unresolved preconditions stay listed, and the advisory severity must follow the demonstrated end impact. Do not change any finding.")
	}
	return prompt
}

// boundForward truncates one forwarded block on a rune boundary.
func boundForward(text string, max int, lang locale.Lang) string {
	runes := []rune(text)
	if len(runes) <= max {
		return text
	}
	return string(runes[:max]) + locale.Text(lang, "\n…(truncated for forwarding; %d characters total)", len(runes))
}
