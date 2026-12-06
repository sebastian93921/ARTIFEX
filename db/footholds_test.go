package db

// Integration tests for the foothold registry. Real PostgreSQL, skipped when no
// DSN is configured (see testDSN). Every row this file creates is removed on
// cleanup: the registry is global state on a shared dev database.

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestFootholdRegistryLifecycle(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { d.Close() })

	task, err := d.CreateTaskWithOptions("foothold test", "verify the registry", TaskCreateOptions{})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	domain := fmt.Sprintf("fh-%d.example.net", time.Now().UnixNano())
	assetID, err := d.Assets().UpsertRootDomain(UpsertRootDomainReq{Domain: domain, TaskID: task.ID})
	if err != nil {
		t.Fatalf("create in-scope asset: %v", err)
	}
	outDomain := fmt.Sprintf("fh-outside-%d.example.net", time.Now().UnixNano())
	outAssetID, err := d.Assets().UpsertRootDomain(UpsertRootDomainReq{Domain: outDomain})
	if err != nil {
		t.Fatalf("create out-of-scope asset: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM footholds WHERE task_id=$1`, task.ID)
		_, _ = d.Exec(`DELETE FROM assets WHERE id = ANY($1)`, fmt.Sprintf("{%d,%d}", assetID, outAssetID))
		_, _ = d.DeleteTaskCascade(task.ID, false, false)
	})

	t.Run("scope check accepts a task-linked asset and rejects a stray one", func(t *testing.T) {
		ok, reason, err := d.FootholdScopeCheck(task.ID, assetID)
		if err != nil || !ok {
			t.Fatalf("in-scope asset rejected: ok=%v reason=%q err=%v", ok, reason, err)
		}
		ok, _, err = d.FootholdScopeCheck(task.ID, outAssetID)
		if err != nil {
			t.Fatalf("scope check: %v", err)
		}
		if ok {
			t.Fatal("out-of-scope asset accepted — scope binding is broken")
		}
	})

	t.Run("registration enforces the purge-script rule", func(t *testing.T) {
		// asset_id is mandatory: without it the scope check cannot run.
		if _, err := d.RegisterFoothold(FootholdInput{
			TaskID: task.ID, Label: "no-asset", Host: "198.51.100.9", AccessKind: "ssh",
		}, 8); err == nil {
			t.Fatal("registration without asset_id was accepted")
		}
		_, err := d.RegisterFoothold(FootholdInput{
			TaskID: task.ID, AssetID: assetID, Label: "no-purge",
			Host: "198.51.100.10", AccessKind: "ssh", PersistKind: "ssh_key",
		}, 8)
		if err == nil {
			t.Fatal("persistence without purge_script was accepted")
		}
		_, err = d.RegisterFoothold(FootholdInput{
			TaskID: task.ID, AssetID: outAssetID, Label: "outside",
			Host: "198.51.100.11", AccessKind: "ssh",
		}, 8)
		if err == nil {
			t.Fatal("out-of-scope asset was registered")
		}
	})

	var id int64
	t.Run("register, dedupe, heartbeat state machine", func(t *testing.T) {
		f, err := d.RegisterFoothold(FootholdInput{
			TaskID: task.ID, AssetID: assetID, Label: "blue-web-01",
			Host: "198.51.100.12", IP: "198.51.100.12", Port: 22,
			AccessKind: "ssh", AccessUser: "ops", AuthRef: "/tmp/key",
			Privilege: "root", PersistKind: "cron", PersistPath: "/var/tmp/.cache-sync",
			PurgeScript:  "ssh -i /tmp/key ops@198.51.100.12 'crontab -l | grep -v cache-sync | crontab -' # deadbeefdeadbeefdeadbeefdeadbeef",
			MarkerToken:  "deadbeefdeadbeefdeadbeefdeadbeef",
			Reachable:    []string{"198.51.100.0/24"},
			Capabilities: []string{"lateral", "egress"},
			Identity:     map[string]any{"ua": "Mozilla/5.0"},
			BeatSeconds:  60,
		}, 8)
		if err != nil {
			t.Fatalf("register: %v", err)
		}
		id = f.ID
		if f.Status != FootholdPending || f.CompanyName != "" {
			t.Fatalf("unexpected row: status=%s company=%q", f.Status, f.CompanyName)
		}
		if len(f.Reachable) != 1 || f.Reachable[0] != "198.51.100.0/24" {
			t.Fatalf("reachable round-trip failed: %v", f.Reachable)
		}
		if _, err := d.RegisterFoothold(FootholdInput{
			TaskID: task.ID, AssetID: assetID, Label: "dup",
			Host: "198.51.100.12", AccessKind: "ssh",
		}, 8); err == nil {
			t.Fatal("duplicate host was registered twice")
		}

		if _, err := d.ClaimDueFootholds(4); err != nil {
			t.Fatalf("claim: %v", err)
		}
		beat, err := d.RecordFootholdBeat(id, true, 12, "ok")
		if err != nil || beat == nil || beat.Status != FootholdActive {
			t.Fatalf("first beat: %+v err=%v", beat, err)
		}
		for i := 0; i < 3; i++ {
			if _, err := d.RecordFootholdBeat(id, false, 0, "timeout"); err != nil {
				t.Fatal(err)
			}
		}
		after, err := d.GetFoothold(id)
		if err != nil || after == nil || after.Status != FootholdDormant {
			t.Fatalf("3 failures should be dormant: %+v err=%v", after, err)
		}
		for i := 0; i < 7; i++ {
			if _, err := d.RecordFootholdBeat(id, false, 0, "timeout"); err != nil {
				t.Fatal(err)
			}
		}
		after, _ = d.GetFoothold(id)
		if after == nil || after.Status != FootholdLost {
			t.Fatalf("10 failures should be lost: %+v", after)
		}
		beats, err := d.ListFootholdBeats(id, 20)
		if err != nil || len(beats) < 10 {
			t.Fatalf("beats: n=%d err=%v", len(beats), err)
		}
	})

	t.Run("metadata patch only touches supplied fields", func(t *testing.T) {
		patched, err := d.UpdateFoothold(id, FootholdInput{
			Privilege:    "domain_admin",
			Capabilities: []string{"lateral", "egress", "domain-admin-creds"},
			Note:         "dc reachable",
		})
		if err != nil || patched == nil {
			t.Fatalf("patch: %+v err=%v", patched, err)
		}
		if patched.Privilege != "domain_admin" || len(patched.Capabilities) != 3 || patched.Note != "dc reachable" {
			t.Fatalf("patch not applied: %+v", patched)
		}
		if patched.Host != "198.51.100.12" || len(patched.Reachable) != 1 {
			t.Fatalf("patch wiped untouched fields: %+v", patched)
		}
		// An empty patch must be a no-op, not a NULL overwrite.
		same, err := d.UpdateFoothold(id, FootholdInput{})
		if err != nil || same == nil {
			t.Fatalf("empty patch: %+v err=%v", same, err)
		}
		if same.Privilege != "domain_admin" || same.Host != "198.51.100.12" {
			t.Fatalf("empty patch changed the row: %+v", same)
		}
	})

	t.Run("update refuses a purge script that loses the marker", func(t *testing.T) {
		if _, err := d.UpdateFoothold(id, FootholdInput{PurgeScript: "rm -f /tmp/x"}); err == nil {
			t.Fatal("update accepted a script without the existing marker token")
		}
		patched, err := d.UpdateFoothold(id, FootholdInput{PurgeScript: "rm -f /tmp/x # deadbeefdeadbeefdeadbeefdeadbeef"})
		if err != nil || patched == nil {
			t.Fatalf("marker-preserving patch: %+v err=%v", patched, err)
		}
		if !strings.Contains(patched.PurgeScript, "deadbeefdeadbeefdeadbeefdeadbeef") {
			t.Fatalf("purge script not updated: %+v", patched)
		}
		if _, err := d.UpdateFoothold(id, FootholdInput{TTL: -time.Hour}); err == nil {
			t.Fatal("update accepted a negative TTL")
		}
	})

	t.Run("appraisal writes grade, techniques and history; operator override wins", func(t *testing.T) {
		entries := []TTPEntry{
			{ID: "T1021.004", Tactic: "lateral-movement", Name: "SSH", Source: "rules",
				Confidence: "high", Noise: "moderate", Evidence: "access_kind=ssh"},
			{ID: "T1090.001", Tactic: "command-and-control", Name: "Internal Proxy",
				Source: "rules", Confidence: "high", Noise: "quiet"},
		}
		graded, err := d.SetFootholdAppraisal(id, AppraisalUpdate{
			Tier: "T3", RedScore: 81, BlueScore: 42, Stage: "command-and-control",
			TTPs: entries, Appraisal: map[string]any{"verdict": "hub"},
			Source: "rules", RecordHistory: true,
		})
		if err != nil || graded == nil {
			t.Fatalf("appraise: %+v err=%v", graded, err)
		}
		if graded.Tier != "T3" || graded.RedScore != 81 || graded.BlueScore != 42 || len(graded.TTPs) != 2 {
			t.Fatalf("grade not stored: %+v", graded)
		}
		if graded.AppraisedAt == nil || graded.AppraiseSource != "rules" {
			t.Fatalf("appraisal metadata missing: %+v", graded)
		}
		hist, err := d.ListFootholdAppraisals(id, 10)
		if err != nil || len(hist) != 1 || hist[0].Tier != "T3" || len(hist[0].TTPs) != 2 {
			t.Fatalf("history: n=%d err=%v %+v", len(hist), err, hist)
		}

		// Technique / tactic filters go through JSONB containment.
		byTTP, err := d.ListFootholds(FootholdFilter{TTP: "t1090.001", Limit: 50})
		if err != nil || !containsFoothold(byTTP, id) {
			t.Fatalf("ttp filter missed the row: err=%v n=%d", err, len(byTTP))
		}
		byTactic, err := d.ListFootholds(FootholdFilter{Tactic: "lateral-movement", Limit: 50})
		if err != nil || !containsFoothold(byTactic, id) {
			t.Fatalf("tactic filter missed the row: err=%v", err)
		}

		// Operator override shadows the computed tier in filters and reads.
		ov, err := d.SetFootholdTierOverride(id, "T2")
		if err != nil || ov == nil || ov.TierOverride != "T2" || ov.Tier != "T3" {
			t.Fatalf("override: %+v err=%v", ov, err)
		}
		byTier, err := d.ListFootholds(FootholdFilter{Tier: "T2", Limit: 50})
		if err != nil || !containsFoothold(byTier, id) {
			t.Fatalf("override tier filter missed the row: err=%v", err)
		}
		computed, err := d.ListFootholds(FootholdFilter{Tier: "T3", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if containsFoothold(computed, id) {
			t.Fatal("an overridden row must not match its computed tier")
		}
		if cleared, err := d.SetFootholdTierOverride(id, ""); err != nil || cleared == nil || cleared.TierOverride != "" {
			t.Fatalf("clear override: %+v err=%v", cleared, err)
		}
		if _, err := d.SetFootholdTierOverride(id, "T9"); err == nil {
			t.Fatal("invalid tier accepted")
		}

		sum, err := d.SummaryFootholds()
		if err != nil || sum == nil || sum.Total < 1 || sum.ByTactic["lateral-movement"] < 1 {
			t.Fatalf("summary: %+v err=%v", sum, err)
		}
	})

	t.Run("purge ledger marks the row purged only on success", func(t *testing.T) {
		if err := d.RecordFootholdPurge(FootholdPurge{FootholdID: id, TaskID: task.ID, Scope: "single", OK: false, Residual: "boom"}); err != nil {
			t.Fatal(err)
		}
		row, _ := d.GetFoothold(id)
		if row == nil || row.Status == FootholdPurged {
			t.Fatalf("failed purge must not mark purged: %+v", row)
		}
		if err := d.RecordFootholdPurge(FootholdPurge{FootholdID: id, TaskID: task.ID, Scope: "single", OK: true}); err != nil {
			t.Fatal(err)
		}
		row, _ = d.GetFoothold(id)
		if row == nil || row.Status != FootholdPurged {
			t.Fatalf("successful purge should mark purged: %+v", row)
		}
		ledger, err := d.ListFootholdPurges(id, 10)
		if err != nil || len(ledger) != 2 {
			t.Fatalf("ledger: n=%d err=%v", len(ledger), err)
		}
	})

	t.Run("task override round-trips through TaskPatch", func(t *testing.T) {
		on := "on"
		updated, err := d.UpdateTask(task.ID, TaskPatch{AutoRedteam: &on})
		if err != nil || updated == nil || updated.AutoRedteam != "on" {
			t.Fatalf("set override: %+v err=%v", updated, err)
		}
		if _, err := NormalizeAutoRedteam("maybe"); err == nil {
			t.Fatal("invalid override accepted")
		}
		empty := ""
		updated, err = d.UpdateTask(task.ID, TaskPatch{AutoRedteam: &empty})
		if err != nil || updated == nil || updated.AutoRedteam != "" {
			t.Fatalf("clear override: %+v err=%v", updated, err)
		}
	})
}

func containsFoothold(rows []Foothold, id int64) bool {
	for _, f := range rows {
		if f.ID == id {
			return true
		}
	}
	return false
}
