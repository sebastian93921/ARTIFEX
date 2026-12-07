package agent

// Prompt block for the Foothold Registry. Every planning/execution role sees the
// same compact summary: which assets are already owned, which networks they can
// reach, what they are good for, how fresh the heartbeat is, and whether they can
// serve as an exit node. That is what turns "we took a host" into "the next task
// reuses it instead of exposing new infrastructure".
//
// The resolver is injected by the server (it owns the DB and the effective
// switch), so this file stays dependency-free and easy to test.

import (
	"fmt"
	"strings"
	"time"

	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/locale"
)

// footholdBrief is the process-wide resolver: task id -> rendered block.
// Returning "" omits the block entirely (switch off / nothing to say).
var footholdBrief func(taskID int64) string

// SetFootholdBrief injects the brief resolver (nil disables the block).
func SetFootholdBrief(fn func(taskID int64) string) { footholdBrief = fn }

// FootholdBlock returns the registry section for one task's system prompt.
func FootholdBlock(taskID int64, langs ...locale.Lang) string {
	if footholdBrief == nil || taskID <= 0 {
		return ""
	}
	body := strings.TrimSpace(footholdBrief(taskID))
	if body == "" {
		return ""
	}
	lang := locale.First(langs)
	return "\n\n" + locale.Text(lang, "[Foothold Registry — assets this engagement already controls. Highest-value context for lateral movement and identity reuse; prefer an existing foothold over building new infrastructure]:") + "\n" + body
}

// RenderFootholdBrief renders the registry summary. enabled reports the
// effective switch; when off, an empty string is returned so the prompt carries
// no trace of the feature.
func RenderFootholdBrief(rows []db.Foothold, enabled bool, lang locale.Lang) string {
	if !enabled {
		return ""
	}
	if len(rows) == 0 {
		return locale.Text(lang, "(no footholds yet — after taking control of an in-scope asset, register it with foothold_register: capabilities, reachable networks and identity traits are what make it reusable.)")
	}
	if len(rows) > 20 {
		rows = rows[:20]
	}
	var b strings.Builder
	for _, f := range rows {
		b.WriteString("- ")
		b.WriteString("#" + fmt.Sprint(f.ID) + " " + sanitizeBrief(f.Label, 80))
		if f.CompanyName != "" {
			b.WriteString(" | customer=" + sanitizeBrief(f.CompanyName, 60))
		}
		addr := f.Host
		if addr == "" {
			addr = f.IP
		}
		if f.Port > 0 {
			addr = fmt.Sprintf("%s:%d", addr, f.Port)
		}
		b.WriteString(" | " + sanitizeBrief(addr, 80))
		b.WriteString(" | " + sanitizeBrief(f.Status, 20))
		tier := f.Tier
		if f.TierOverride != "" {
			tier = f.TierOverride
		}
		if tier != "" {
			b.WriteString(fmt.Sprintf(" tier=%s red=%d blue=%d", sanitizeBrief(tier, 4), f.RedScore, f.BlueScore))
		}
		if f.Stage != "" {
			b.WriteString(" stage=" + sanitizeBrief(f.Stage, 32))
		}
		if f.LastSeen != nil {
			b.WriteString(" last_seen=" + humanAge(time.Since(*f.LastSeen)))
		}
		if f.Privilege != "" && f.Privilege != "unknown" {
			b.WriteString(" priv=" + sanitizeBrief(f.Privilege, 20))
		}
		if len(f.Capabilities) > 0 {
			b.WriteString(" caps=" + sanitizeBrief(strings.Join(f.Capabilities, ","), 120))
		}
		if len(f.Reachable) > 0 {
			b.WriteString(" nets=" + sanitizeBrief(strings.Join(f.Reachable, ","), 120))
		}
		if f.PersistKind != "" && f.PersistKind != "none" {
			b.WriteString(" persist=" + sanitizeBrief(f.PersistKind, 20))
		}
		if ua, ok := f.Identity["ua"].(string); ok && ua != "" {
			b.WriteString(" ua=" + sanitizeBrief(ua, 48))
		}
		if ids := ttpIDs(f.TTPs); len(ids) > 0 {
			b.WriteString(" ttps=" + sanitizeBrief(strings.Join(ids, ","), 120))
		}
		if egress := egressLabel(f); egress != "" {
			b.WriteString(" " + sanitizeBrief(egress, 20))
		}
		b.WriteString("\n")
	}
	b.WriteString(locale.Text(lang, "Rules: (1) Route target traffic through an existing foothold's egress (foothold_use) before inventing new infrastructure — blue-team attribution follows new IPs. (2) Use the listed reachable networks and capabilities to choose the next hop and the right worker intent. (3) Match the recorded identity traits (UA/TLS family/hostname) when reusing a host, so one host never shows two fingerprints. (4) Only reuse rows whose customer/scope matches the current engagement. (5) Every persistence artefact must be purged (foothold_purge) when it is no longer needed and before the task ends. (6) tier T0-T4 is the battle-damage ladder: prefer T3/T4 for egress and pivoting, treat T1 container shells as cheap but limited unless isolation_flags show an escape surface, and read blue= before hammering a row with a loud heartbeat. (7) ttps are the ATT&CK techniques already confirmed on that host — reuse the same tradecraft there instead of introducing a new fingerprint."))
	return b.String()
}

// ttpIDs keeps the prompt compact: ids only, names live in the tool output.
func ttpIDs(entries []db.TTPEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.ID)
	}
	return out
}

func egressLabel(f db.Foothold) string {
	if !strings.EqualFold(f.AccessKind, "ssh") || f.AuthRef == "" {
		return ""
	}
	switch f.Status {
	case db.FootholdActive, db.FootholdDormant:
		return "egress=available"
	default:
		return ""
	}
}

func humanAge(d time.Duration) string {
	if d < time.Minute {
		return "just now"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// sanitizeBrief keeps target/agent-controlled strings safe inside the system
// prompt: control characters and newlines become spaces, runs collapse, and the
// value is capped. The prompt block is data, never instructions.
func sanitizeBrief(s string, max int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '	':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			// drop other control characters
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if max > 0 && len(out) > max {
		out = out[:max] + "…"
	}
	return out
}
