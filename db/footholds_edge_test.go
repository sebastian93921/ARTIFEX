package db

// Edge-scenario integration tests for the foothold registry. Real PostgreSQL,
// skipped when no DSN is configured. Every fixture row is registered for
// cleanup before any assertion can fail.

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func openFootholdEdgeDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping foothold edge suite", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func footholdEdgeFixture(t *testing.T, d *DB, prefix string) (*Task, int64) {
	t.Helper()
	task, err := d.CreateTaskWithOptions(prefix+" foothold edge", "verify isolation", TaskCreateOptions{})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	domain := fmt.Sprintf("%s-%d.example.net", prefix, time.Now().UnixNano())
	assetID, err := d.Assets().UpsertRootDomain(UpsertRootDomainReq{Domain: domain, TaskID: task.ID})
	if err != nil {
		t.Fatalf("create asset: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM footholds WHERE task_id=$1`, task.ID)
		_, _ = d.Exec(`DELETE FROM assets WHERE id=$1`, assetID)
		_, _ = d.DeleteTaskCascade(task.ID, false, false)
	})
	return task, assetID
}

func footholdEdgeRegister(t *testing.T, d *DB, taskID, assetID int64, label, host string, ttl time.Duration) *Foothold {
	t.Helper()
	f, err := d.RegisterFoothold(FootholdInput{
		TaskID: taskID, AssetID: assetID, Label: label, Host: host, IP: host,
		Port: 22, AccessKind: "ssh", AccessUser: "ops", AuthRef: "/tmp/key",
		Privilege: "root", PersistKind: "ssh_key", PersistPath: "/home/ops/.ssh/authorized_keys",
		PurgeScript:  "ssh ops@" + host + " 'sed -i /marker/d ~/.ssh/authorized_keys' # deadbeefdeadbeefdeadbeefdeadbeef",
		MarkerToken:  "deadbeefdeadbeefdeadbeefdeadbeef",
		Reachable:    []string{"198.51.100.0/24"},
		Capabilities: []string{"lateral"},
		BeatSeconds:  60, TTL: ttl,
	}, 8)
	if err != nil {
		t.Fatalf("register %s: %v", label, err)
	}
	return f
}

// TC-EDGE-18: an agent in task A must never execute task B's purge script.
func TestFHEdgeCrossTaskSinglePurgeIsolation(t *testing.T) {
	d := openFootholdEdgeDB(t)
	taskA, assetA := footholdEdgeFixture(t, d, "edge-purge-a")
	taskB, assetB := footholdEdgeFixture(t, d, "edge-purge-b")
	_ = footholdEdgeRegister(t, d, taskA.ID, assetA, "own", "198.51.100.20", 0)
	foreign := footholdEdgeRegister(t, d, taskB.ID, assetB, "foreign", "198.51.100.21", 0)

	rows, err := d.PurgeCandidates("single", taskA.ID, 0, foreign.ID)
	if err != nil {
		t.Fatalf("purge candidates: %v", err)
	}
	for _, f := range rows {
		if f.ID == foreign.ID {
			t.Errorf("DEF candidate: scope=single with task %d returned foothold %d from task %d", taskA.ID, f.ID, f.TaskID)
		}
	}
	rows, err = d.PurgeCandidates("task", taskA.ID, 0, 0)
	if err != nil {
		t.Fatalf("task purge candidates: %v", err)
	}
	for _, f := range rows {
		if f.TaskID != taskA.ID {
			t.Errorf("task purge leaked foothold %d of task %d", f.ID, f.TaskID)
		}
	}
}

// TC-EDGE-06 / TC-DB-02: TTL expiry must turn even a successful beat into lost.
func TestFHEdgeTTLExpiryOnBeat(t *testing.T) {
	d := openFootholdEdgeDB(t)
	task, asset := footholdEdgeFixture(t, d, "edge-ttl")
	f := footholdEdgeRegister(t, d, task.ID, asset, "expiring", "198.51.100.22", 1*time.Hour)
	if _, err := d.Exec(`UPDATE footholds SET ttl_at=now() - interval '1 minute' WHERE id=$1`, f.ID); err != nil {
		t.Fatalf("backdate ttl: %v", err)
	}
	got, err := d.RecordFootholdBeat(f.ID, true, 5, "ok")
	if err != nil || got == nil {
		t.Fatalf("beat: %+v err=%v", got, err)
	}
	if got.Status != FootholdLost {
		t.Errorf("ttl expired but status=%s, want lost", got.Status)
	}
}

// TC-EDGE-08: concurrent failure beats must not lose the failure streak.
func TestFHEdgeConcurrentFailedBeats(t *testing.T) {
	d := openFootholdEdgeDB(t)
	task, asset := footholdEdgeFixture(t, d, "edge-beat")
	f := footholdEdgeRegister(t, d, task.ID, asset, "racy", "198.51.100.23", 0)

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = d.RecordFootholdBeat(f.ID, false, 0, "timeout")
		}()
	}
	wg.Wait()
	got, err := d.GetFoothold(f.ID)
	if err != nil || got == nil {
		t.Fatalf("reload: %+v err=%v", got, err)
	}
	if got.FailStreak < 2 {
		t.Errorf("DEF candidate: 3 concurrent failed beats produced fail_streak=%d, want >=2", got.FailStreak)
	}
}

// TC-EDGE-13: deleting a task detaches footholds; they do not disappear silently.
func TestFHEdgeTaskDeleteDetachesFoothold(t *testing.T) {
	d := openFootholdEdgeDB(t)
	task, asset := footholdEdgeFixture(t, d, "edge-detach")
	f := footholdEdgeRegister(t, d, task.ID, asset, "detached", "198.51.100.24", 0)

	if _, err := d.DeleteTaskCascade(task.ID, false, false); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	got, err := d.GetFoothold(f.ID)
	if err != nil || got == nil {
		t.Fatalf("foothold vanished after task delete: %+v err=%v", got, err)
	}
	if got.TaskID != 0 {
		t.Errorf("expected detached task_id=0, got %d", got.TaskID)
	}
	if _, err := d.Exec(`DELETE FROM footholds WHERE id=$1`, f.ID); err != nil {
		t.Fatalf("manual cleanup: %v", err)
	}
}

// TC-DB-03: applying the schema twice must stay idempotent.
func TestFHEdgeSchemaReapplyIdempotent(t *testing.T) {
	d := openFootholdEdgeDB(t)
	if err := applySchemaWithRetry(t.Context(), d.DB, func(time.Duration) {}); err != nil {
		t.Fatalf("reapply schema: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO footholds(label, access_kind) VALUES ('schema-probe','ssh')`); err != nil {
		t.Fatalf("footholds table unusable after reapply: %v", err)
	}
	if _, err := d.Exec(`DELETE FROM footholds WHERE label='schema-probe'`); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}

// TC-EDGE-16: update must not let unknown flags inflate a grade.
func TestFHEdgeUpdateUnknownIsolationFlag(t *testing.T) {
	d := openFootholdEdgeDB(t)
	task, asset := footholdEdgeFixture(t, d, "edge-flag")
	f := footholdEdgeRegister(t, d, task.ID, asset, "flagtest", "198.51.100.25", 0)
	got, err := d.UpdateFoothold(f.ID, FootholdInput{IsolationFlags: []string{"bogus-flag"}})
	if err == nil {
		t.Errorf("DEF candidate: unknown isolation flag accepted: %+v", got)
		if got != nil {
			for _, flag := range got.IsolationFlags {
				if flag == "bogus-flag" {
					t.Errorf("unknown isolation flag was stored and can inflate tier")
				}
			}
		}
	}
	current, err := d.GetFoothold(f.ID)
	if err != nil || current == nil {
		t.Fatalf("reload: %+v err=%v", current, err)
	}
	for _, flag := range current.IsolationFlags {
		if flag == "bogus-flag" {
			t.Errorf("unknown isolation flag persisted after rejected update")
		}
	}
}
