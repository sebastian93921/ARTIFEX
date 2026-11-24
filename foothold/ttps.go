package foothold

// Mapping between the ledger and MITRE ATT&CK. Rules derive the authoritative
// list; agent and operator declarations are merged on top; the appraiser may add
// low-confidence suggestions that were already validated against the catalog.

import (
	"strings"

	"github.com/sebastian93921/artifex/attack"
	"github.com/sebastian93921/artifex/db"
)

// EvidenceFor names the ledger field a technique mapping came from. The UI shows
// it next to the chip so a reviewer can audit the claim without trusting a model.
func EvidenceFor(id string, f *db.Foothold) string {
	if f == nil {
		return "ledger"
	}
	switch attack.Tactic(id) {
	case "initial-access", "execution":
		return "access_kind=" + f.AccessKind
	case "persistence":
		return "persist_kind=" + f.PersistKind
	case "privilege-escalation":
		if len(f.IsolationFlags) > 0 {
			return "isolation_flags=" + strings.Join(f.IsolationFlags, ",")
		}
		return "privilege=" + f.Privilege
	case "credential-access":
		return "credential_scope=" + f.CredentialScope
	case "discovery":
		if len(f.Reachable) > 0 {
			return "reachable_cidrs=" + strings.Join(f.Reachable, ",")
		}
		return "capabilities=" + strings.Join(f.Capabilities, ",")
	case "lateral-movement", "collection", "exfiltration", "impact":
		return "capabilities=" + strings.Join(f.Capabilities, ",")
	case "command-and-control":
		return "access_kind=" + f.AccessKind + "/beat_protocol=" + f.BeatProtocol
	case "stealth", "defense-impairment":
		return "purge_script present"
	}
	return "ledger"
}

// EntriesFromGrade turns rule-derived IDs into storage entries.
func EntriesFromGrade(g Grade, f *db.Foothold) []db.TTPEntry {
	out := make([]db.TTPEntry, 0, len(g.TTPs))
	for _, id := range g.TTPs {
		tech, ok := attack.Lookup(id)
		if !ok {
			continue
		}
		out = append(out, db.TTPEntry{
			ID:         tech.ID,
			Tactic:     tech.Tactic,
			Name:       tech.Name,
			Evidence:   EvidenceFor(tech.ID, f),
			Source:     "rules",
			Confidence: "high",
			Noise:      tech.Noise,
			DataSource: tech.DataSource,
		})
	}
	return out
}

// MergeTTPs keeps operator/agent declarations that rules did not derive and lets
// a manual entry win over a rule entry for the same technique.
func MergeTTPs(rules, existing []db.TTPEntry) []db.TTPEntry {
	byID := map[string]db.TTPEntry{}
	order := make([]string, 0, len(rules)+len(existing))
	for _, e := range rules {
		byID[e.ID] = e
		order = append(order, e.ID)
	}
	for _, e := range existing {
		switch e.Source {
		case "manual", "agent", "appraiser":
		default:
			continue
		}
		if _, ok := byID[e.ID]; ok {
			if e.Source == "manual" {
				byID[e.ID] = e
			}
			continue
		}
		byID[e.ID] = e
		order = append(order, e.ID)
	}
	out := make([]db.TTPEntry, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out
}

// TTPsFromIDs validates and enriches a raw list of technique IDs (agent or
// operator input). Unknown IDs come back in unknown so the caller can explain.
func TTPsFromIDs(ids []string, f *db.Foothold, source, confidence string) (entries []db.TTPEntry, unknown []string) {
	clean, _, unknown := attack.Validate(ids)
	for _, id := range clean {
		tech, ok := attack.Lookup(id)
		if !ok {
			continue
		}
		entries = append(entries, db.TTPEntry{
			ID: tech.ID, Tactic: tech.Tactic, Name: tech.Name,
			Evidence:   EvidenceFor(tech.ID, f),
			Source:     source,
			Confidence: confidence,
			Noise:      tech.Noise,
			DataSource: tech.DataSource,
		})
	}
	return entries, unknown
}
