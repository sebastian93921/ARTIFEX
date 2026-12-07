package foothold

// Idempotent cleanup. Every foothold row carries the shell script that removes
// its artefact, recorded when the row was created. Purging executes that script
// (typically `ssh -i key user@host 'rm -f ...'`), records the outcome, and only
// marks the row purged when the script succeeded.
//
// Guard rails:
//   - a row that claims persistence but has an empty script is never executed
//     and is reported as a residual instead of silently skipped;
//   - when the row carries a platform marker token, the script MUST reference
//     that token. A script that does not is refused (skipped) because it cannot
//     prove which artefact it deletes;
//   - every execution is bounded by Timeout and its output is truncated before
//     storage.

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/sebastian93921/artifex/db"
)

// DefaultPurgeTimeout bounds one cleanup script. Longer than a probe because a
// script may open an ssh connection of its own.
const DefaultPurgeTimeout = 25 * time.Second

// PurgeResult is one line of the cleanup report.
type PurgeResult struct {
	FootholdID int64  `json:"foothold_id"`
	Label      string `json:"label"`
	TaskID     int64  `json:"task_id"`
	OK         bool   `json:"ok"`
	Skipped    bool   `json:"skipped"`
	Residual   string `json:"residual,omitempty"`
	Output     string `json:"output,omitempty"`
}

// Purger executes cleanup for a scope.
type Purger struct {
	DB       *db.DB
	Timeout  time.Duration
	Operator string
	// Run executes one shell script; injectable for tests. Default uses bash.
	Run func(ctx context.Context, script string) (string, error)
	// OnPurged runs after a successful purge (e.g. stop a tunnel through it).
	OnPurged func(footholdID int64)
}

// NewPurger returns a purger with production defaults.
func NewPurger(d *db.DB) *Purger {
	return &Purger{DB: d, Timeout: DefaultPurgeTimeout, Run: runBash}
}

func runBash(ctx context.Context, script string) (string, error) {
	cmd := exec.CommandContext(ctx, "bash", "-lc", script)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Purge cleans every row in scope: single | task | company | all.
// The returned slice is the report; a per-row failure never aborts the run.
func (p *Purger) Purge(ctx context.Context, scope string, taskID, companyID, footholdID int64) ([]PurgeResult, error) {
	if p.DB == nil {
		return nil, fmt.Errorf("foothold store is not enabled on this server")
	}
	rows, err := p.DB.PurgeCandidates(scope, taskID, companyID, footholdID)
	if err != nil {
		return nil, err
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultPurgeTimeout
	}
	run := p.Run
	if run == nil {
		run = runBash
	}
	report := make([]PurgeResult, 0, len(rows))
	for _, f := range rows {
		res := p.purgeOne(ctx, f, scope, timeout, run)
		rec := db.FootholdPurge{
			FootholdID: f.ID, TaskID: f.TaskID, Scope: scope,
			OK: res.OK, Skipped: res.Skipped, Residual: res.Residual,
			Output: res.Output, Operator: p.Operator,
		}
		if err := p.DB.RecordFootholdPurge(rec); err != nil {
			res.Residual = strings.TrimSpace(res.Residual + " | ledger: " + err.Error())
		}
		if res.OK && p.OnPurged != nil {
			p.OnPurged(f.ID)
		}
		report = append(report, res)
	}
	return report, nil
}

func (p *Purger) purgeOne(ctx context.Context, f db.Foothold, scope string, timeout time.Duration, run func(context.Context, string) (string, error)) PurgeResult {
	res := PurgeResult{FootholdID: f.ID, Label: f.Label, TaskID: f.TaskID}
	script := strings.TrimSpace(f.PurgeScript)
	switch {
	case f.Status == db.FootholdPurged:
		res.Skipped = true
		res.Output = "already purged"
		return res
	case f.PersistKind == "none" && script == "":
		res.Skipped = true
		res.Residual = "no persistence recorded; nothing to remove"
		return res
	case script == "":
		res.Skipped = true
		res.Residual = "persist_kind=" + f.PersistKind + " but no purge script recorded — remove manually: " + f.PersistPath
		return res
	case f.MarkerToken != "" && !strings.Contains(script, f.MarkerToken):
		res.Skipped = true
		res.Residual = "purge script does not reference this row's marker token; refusing to execute (ambiguous deletion target)"
		return res
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := run(runCtx, script)
	res.Output = clampOutput(out)
	if err != nil {
		res.OK = false
		res.Residual = "script failed: " + err.Error()
		return res
	}
	res.OK = true
	return res
}

func clampOutput(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 2000 {
		return s[:2000]
	}
	return s
}
