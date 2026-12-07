package foothold

// ApplyRulesGrade is the single entry point both the agent tools and the HTTP
// API use after a registry row changes. It never calls a model: the tier and the
// two scores are always reproducible from the row.

import (
	"github.com/sebastian93921/artifex/db"
)

// GradeOf grades an in-memory row.
func GradeOf(f *db.Foothold) Grade {
	if f == nil {
		return Grade{}
	}
	return GradeFoothold(GradeInput{
		AccessKind:      f.AccessKind,
		Privilege:       f.Privilege,
		PersistKind:     f.PersistKind,
		PersistPath:     f.PersistPath,
		PurgeScript:     f.PurgeScript,
		AuthRef:         f.AuthRef,
		Isolation:       f.Isolation,
		IsolationFlags:  f.IsolationFlags,
		CredentialScope: f.CredentialScope,
		Capabilities:    f.Capabilities,
		Reachable:       f.Reachable,
		BeatProtocol:    f.BeatProtocol,
		BeatSeconds:     f.BeatSeconds,
		OS:              f.OS,
		Status:          f.Status,
	})
}

// AppraisalFrom builds the rules-only appraisal payload for a row.
func AppraisalFrom(f *db.Foothold) (db.AppraisalUpdate, Grade) {
	g := GradeOf(f)
	entries := MergeTTPs(EntriesFromGrade(g, f), f.TTPs)
	return db.AppraisalUpdate{
		Tier:      g.Tier,
		RedScore:  g.RedScore,
		BlueScore: g.BlueScore,
		Stage:     g.Stage,
		TTPs:      entries,
		Appraisal: map[string]any{
			"red_reasons":  g.RedReasons,
			"blue_signals": g.BlueSignals,
			"tactics":      g.Tactics,
			"next_stage":   g.NextStage,
			"source":       "rules",
		},
		Source: "rules",
	}, g
}

// ApplyRulesGrade loads, grades and stores one row. Returns nil (no error) when
// the row is gone.
func ApplyRulesGrade(d *db.DB, id int64) (*db.Foothold, error) {
	if d == nil || id <= 0 {
		return nil, nil
	}
	f, err := d.GetFoothold(id)
	if err != nil || f == nil {
		return nil, err
	}
	upd, _ := AppraisalFrom(f)
	// Only write history when the grade actually changed, so a sweep that
	// re-grades ten times does not produce ten identical records.
	changed := f.Tier != upd.Tier || f.RedScore != upd.RedScore ||
		f.BlueScore != upd.BlueScore || f.Stage != upd.Stage ||
		len(f.TTPs) != len(upd.TTPs)
	upd.RecordHistory = changed
	return d.SetFootholdAppraisal(id, upd)
}
