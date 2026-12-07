package server

// Foothold registry wiring: the effective full-auto-red-team switch, the
// agent-facing policy, the prompt brief, the automated approval decision, the
// heartbeat sweeper and the terminal-task cleanup hook.
//
// Precedence (fail closed at every step):
//
//	no risk ack anywhere                     -> off (a wiped ack row cannot arm it)
//	task override 'off'                      -> off for that task, even if global is on
//	task override 'on' (with ack)            -> on for that task (explicit force-on)
//	otherwise                                -> global value
//
// Scope is never part of this switch: db.FootholdScopeCheck rejects out-of-scope
// assets whether the switch is on or off.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/sebastian93921/artifex/agent"
	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/foothold"
	"github.com/sebastian93921/artifex/guard"
	"github.com/sebastian93921/artifex/intercept"
	"github.com/sebastian93921/artifex/locale"
)

// FullAutoRedteamConfirmWord is what the operator must type to enable the
// switch. Deliberately uppercase and unhidden: the risk acceptance must be an
// act, not a stray click.
const FullAutoRedteamConfirmWord = "FULL-AUTO-REDTEAM"

// PurgeAllConfirmWord guards the "clean everything" cleanup scope.
const PurgeAllConfirmWord = "PURGE-ALL"

// footholdAutoApproveTools is the whitelist the automated approval may release.
// It is intentionally narrow: registry bookkeeping and its cleanup only. Bash and
// the listener/relay tools still need a human even in full-auto mode, because
// those are the calls that can hurt the target or this host.
var footholdAutoApproveTools = map[string]bool{
	"foothold_register":    true,
	"foothold_update":      true,
	"foothold_appraise":    true,
	"foothold_revoke":      true,
	"foothold_purge":       true,
	"foothold_use":         true,
	"foothold_probe":       true,
	"foothold_tunnel_stop": true,
}

// effectiveFullAutoRedteam resolves the switch for one task (0 = no task: the
// global value alone).
func (s *Server) effectiveFullAutoRedteam(taskID int64) bool {
	ack := strings.TrimSpace(s.m.FullAutoRedteamAck()) != ""
	if taskID > 0 {
		if t, err := s.m.pg.GetTask(taskID); err == nil && t != nil {
			switch t.AutoRedteam {
			case "off":
				return false
			case "on":
				// A task-level override still requires the global risk acceptance:
				// no ack means nobody ever read the risk list.
				return ack
			}
		}
	}
	return s.m.FullAutoRedteam()
}

// footholdPolicyForTask is injected into the agent package; it decides whether
// the registry tools may write for a given task.
func (s *Server) footholdPolicyForTask(taskID int64) agent.FootholdPolicy {
	enabled := s.effectiveFullAutoRedteam(taskID)
	pol := agent.FootholdPolicy{
		Enabled:     enabled,
		MaxPerTask:  s.m.FootholdMaxPerTask(),
		TTL:         s.m.FootholdTTL(),
		BeatSeconds: s.m.FootholdBeatSeconds(),
	}
	if !enabled {
		if strings.TrimSpace(s.m.FullAutoRedteamAck()) == "" {
			pol.Reason = "full-auto red team has no recorded risk acknowledgement"
		} else {
			pol.Reason = "full-auto red team is off (settings or this task's override)"
		}
	}
	return pol
}

// autoApproveFoothold releases the ask gate for the registry whitelist when the
// effective switch is on for the calling task (task override included).
// Platform invariants and deny rules run before this.
func (s *Server) autoApproveFoothold(ctx context.Context, tool string, _ json.RawMessage) (bool, string) {
	if !footholdAutoApproveTools[tool] {
		return false, ""
	}
	taskID := intercept.TaskIDFromContext(ctx)
	if !s.effectiveFullAutoRedteam(taskID) {
		return false, ""
	}
	return true, "full_auto_redteam(task=" + fmt.Sprint(taskID) + ")"
}

// footholdBriefCache memoizes the rendered registry block per task for a few
// seconds: planner rounds, patrol rounds and worker runs can all fire close
// together and the block is identical.
type footholdBriefCache struct {
	mu      sync.Mutex
	entries map[int64]footholdBriefEntry
}

type footholdBriefEntry struct {
	at   time.Time
	text string
}

// footholdBriefForTask renders the prompt block (empty when the switch is off
// for this task).
func (s *Server) footholdBriefForTask(taskID int64) string {
	if taskID <= 0 || !s.effectiveFullAutoRedteam(taskID) {
		return ""
	}
	s.brief.mu.Lock()
	if e, ok := s.brief.entries[taskID]; ok && time.Since(e.at) < 10*time.Second {
		s.brief.mu.Unlock()
		return e.text
	}
	s.brief.mu.Unlock()

	rows, err := s.m.pg.LiveFootholdsForTask(taskID, 20)
	if err != nil {
		log.Printf("[foothold] brief for task %d: %v", taskID, err)
		return ""
	}
	text := agent.RenderFootholdBrief(rows, true, locale.ServerDefault())
	s.brief.mu.Lock()
	if s.brief.entries == nil {
		s.brief.entries = map[int64]footholdBriefEntry{}
	}
	s.brief.entries[taskID] = footholdBriefEntry{at: time.Now(), text: text}
	s.brief.mu.Unlock()
	return text
}

// footholdProber builds the probe set, including the beacon check that matches a
// live listener session (target calls back) instead of dialing the target.
func (s *Server) footholdProber() *foothold.Prober {
	p := foothold.NewProber()
	p.BeaconCheck = func(_ context.Context, t foothold.Target) (bool, string) {
		return false, "callback receivers are not available in this build"
	}
	return p
}

// startFootholdRuntime installs the tunnel manager, the policy/brief resolvers,
// the automated approval hook and the heartbeat sweeper.
func (s *Server) startFootholdRuntime() {
	if s.m == nil || s.m.pg == nil {
		return
	}
	if s.footholdTunnels == nil {
		s.footholdTunnels = foothold.NewTunnels()
	}
	agent.SetFootholdStore(s.m.pg, s.footholdTunnels)
	agent.SetFootholdPolicy(s.footholdPolicyForTask)
	agent.SetFootholdBrief(s.footholdBriefForTask)
	guard.SetAutoApprove(s.autoApproveFoothold)
	s.m.SetOnTerminal(s.onTaskTerminalFootholds)

	sweeper := foothold.NewSweeper(s.m.pg, s.footholdProber())
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[foothold] sweeper panic: %v", r)
			}
		}()
		sweeper.Run(s.ctx)
	}()
}

// onTaskTerminalFootholds runs the auto-cleanup policy when a task reaches a
// terminal state. It never blocks task settlement: the work happens on its own
// goroutine with its own timeout.
func (s *Server) onTaskTerminalFootholds(taskID int64) {
	if !s.m.FootholdAutopurge() {
		return
	}
	rows, err := s.m.pg.PurgeCandidates("task", taskID, 0, 0)
	if err != nil || len(rows) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		purger := foothold.NewPurger(s.m.pg)
		purger.Operator = "auto_task_end"
		if s.footholdTunnels != nil {
			purger.OnPurged = func(id int64) { s.footholdTunnels.StopFoothold(id) }
		}
		report, err := purger.Purge(ctx, "task", taskID, 0, 0)
		if err != nil {
			log.Printf("[foothold] auto purge task %d: %v", taskID, err)
			return
		}
		ok, skipped := 0, 0
		for _, r := range report {
			if r.OK {
				ok++
			}
			if r.Skipped {
				skipped++
			}
		}
		log.Printf("[foothold] auto purge task %d: purged=%d skipped=%d total=%d", taskID, ok, skipped, len(report))
	}()
}

// purgeFootholds is the operator-facing cleanup entry (REST and the auto hook
// share it).
func (s *Server) purgeFootholds(ctx context.Context, scope string, taskID, companyID, footholdID int64, operator string) ([]foothold.PurgeResult, error) {
	purger := foothold.NewPurger(s.m.pg)
	purger.Operator = operator
	if s.footholdTunnels != nil {
		purger.OnPurged = func(id int64) {
			s.footholdTunnels.StopFoothold(id)
			s.invalidateFootholdBrief()
		}
	}
	return purger.Purge(ctx, scope, taskID, companyID, footholdID)
}

func (s *Server) invalidateFootholdBrief() {
	s.brief.mu.Lock()
	s.brief.entries = map[int64]footholdBriefEntry{}
	s.brief.mu.Unlock()
}

// footholdRows is a small helper for the API layer.
func (s *Server) footholdRows(filter db.FootholdFilter) ([]db.Foothold, error) {
	return s.m.pg.ListFootholds(filter)
}
