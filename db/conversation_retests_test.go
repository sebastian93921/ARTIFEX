package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sebastianmkk/artifex/locale"
)

// queuedRetestDB opens the disposable test database and creates a parent chat
// for queue rows. Cleanup removes children, the parent, and the findings.
func queuedRetestDB(t *testing.T) (*DB, int64) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	parent, err := d.CreateConversation("auto", "queue db parent", nil)
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM conversations WHERE parent_conversation_id=$1`, parent.ID)
		_, _ = d.Exec(`DELETE FROM conversations WHERE id=$1`, parent.ID)
		_, _ = d.Exec(`DELETE FROM findings WHERE worker='retest-queue-db-test'`)
		d.Close()
	})
	return d, parent.ID
}

func queuedTestFindings(t *testing.T, d *DB, n int) []int64 {
	t.Helper()
	ids := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		id, err := d.AddFinding(0, 0, "queue-db-test", "queued db finding", "high", "summary", "proof", "retest-queue-db-test", nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func queuedStatuses(t *testing.T, d *DB, parentID int64) []*ConversationRetest {
	t.Helper()
	items, err := d.ListConversationRetests(context.Background(), parentID)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func queuedByID(t *testing.T, d *DB, parentID int64, id int64) *ConversationRetest {
	t.Helper()
	for _, item := range queuedStatuses(t, d, parentID) {
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("queue row %d missing", id)
	return nil
}

// TestStopQueuedRetestsSealsPendingAndClaimedRunning pins H4: a stop must seal
// the claimed/running row too, and report it, otherwise the UI sees 0/0 and the
// runner starts a child after the user cancelled.
func TestStopQueuedRetestsSealsPendingAndClaimedRunning(t *testing.T) {
	d, parent := queuedRetestDB(t)
	ids := queuedTestFindings(t, d, 2)
	queued, _, _, err := d.EnqueueConversationRetests(t.Context(), parent, ids, "", MaxQueuedFindingRetests)
	if err != nil || len(queued) != 2 {
		t.Fatalf("enqueue: %v %v", queued, err)
	}
	claimed, err := d.ClaimNextConversationRetest(t.Context(), parent)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	// The claimed row is not linked yet: this is the claimed-unlinked gap.
	pending, running, conversations, err := d.StopQueuedConversationRetests(t.Context(), parent, "Queue stopped by the user")
	if err != nil {
		t.Fatal(err)
	}
	if pending != 1 || running != 1 || len(conversations) != 0 {
		t.Fatalf("stop reported pending=%d running=%d conversations=%v; want the claimed-unlinked row counted and nothing to cancel", pending, running, conversations)
	}
	for _, item := range queuedStatuses(t, d, parent) {
		if item.Status != "stopped" {
			t.Fatalf("row %d status=%s after stop; all rows must be terminal", item.ID, item.Status)
		}
		if !strings.Contains(item.Error, "Queue stopped") {
			t.Fatalf("row %d reason=%q", item.ID, item.Error)
		}
	}
	// A second stop is a no-op and must not rewrite the sealed reason.
	pending, running, conversations, err = d.StopQueuedConversationRetests(t.Context(), parent, "later stop")
	if err != nil || pending != 0 || running != 0 || len(conversations) != 0 {
		t.Fatalf("second stop: pending=%d running=%d conversations=%v err=%v", pending, running, conversations, err)
	}
}

// TestStopQueuedRetestsReturnsLinkedRunningChild pins the linked-running path:
// the child conversation is returned so the handler can abort it.
func TestStopQueuedRetestsReturnsLinkedRunningChild(t *testing.T) {
	d, parent := queuedRetestDB(t)
	ids := queuedTestFindings(t, d, 2)
	if _, _, _, err := d.EnqueueConversationRetests(t.Context(), parent, ids, "", MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	claimed, err := d.ClaimNextConversationRetest(t.Context(), parent)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	retest, conv, created, err := d.CreateFindingRetest(t.Context(), claimed.FindingID, "")
	if err != nil || !created {
		t.Fatalf("manual retest: %v created=%v", err, created)
	}
	if linked, err := d.LinkConversationRetest(claimed.ID, retest.ID, &conv.ID); err != nil || !linked {
		t.Fatal(err)
	}
	pending, running, conversations, err := d.StopQueuedConversationRetests(t.Context(), parent, "Queue stopped by the user")
	if err != nil {
		t.Fatal(err)
	}
	if pending != 1 || running != 1 || len(conversations) != 1 || conversations[0] != conv.ID {
		t.Fatalf("stop: pending=%d running=%d conversations=%v want 1/1/[%d]", pending, running, conversations, conv.ID)
	}
	item := queuedByID(t, d, parent, claimed.ID)
	if item.Status != "stopped" {
		t.Fatalf("claimed row after stop: %s", item.Status)
	}
}

// TestFinishQueuedRetestKeepsTerminalState pins the conditional terminal write:
// a late finish must never erase a stop (or any other terminal state).
func TestFinishQueuedRetestKeepsTerminalState(t *testing.T) {
	d, parent := queuedRetestDB(t)
	ids := queuedTestFindings(t, d, 3)
	if _, _, _, err := d.EnqueueConversationRetests(t.Context(), parent, ids[:2], "", MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	first, err := d.ClaimNextConversationRetest(t.Context(), parent)
	if err != nil || first == nil {
		t.Fatalf("claim: %v %v", first, err)
	}
	if _, _, _, err := d.StopQueuedConversationRetests(t.Context(), parent, "stop wins"); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishConversationRetest(first.ID, "completed", "late completion"); err != nil {
		t.Fatal(err)
	}
	item := queuedByID(t, d, parent, first.ID)
	if item.Status != "stopped" || item.Error != "stop wins" {
		t.Fatalf("late finish overwrote the stop: status=%s error=%q", item.Status, item.Error)
	}
	// A completed row must likewise never be rewritten by a late failure.
	if _, _, _, err := d.EnqueueConversationRetests(t.Context(), parent, ids[2:], "", MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	second, err := d.ClaimNextConversationRetest(t.Context(), parent)
	if err != nil || second == nil {
		t.Fatalf("second claim: %v %v", second, err)
	}
	if err := d.FinishConversationRetest(second.ID, "completed", ""); err != nil {
		t.Fatal(err)
	}
	if err := d.FinishConversationRetest(second.ID, "failed", locale.Text(locale.En, "late failure")); err != nil {
		t.Fatal(err)
	}
	if item = queuedByID(t, d, parent, second.ID); item.Status != "completed" {
		t.Fatalf("terminal row rewritten: %s", item.Status)
	}
}

// TestQueuedRetestCarriesLinkedRetestStatus pins M9: a skipped item whose
// linked retest is still pending/running is active work, so the DTO must expose
// the linked status instead of looking terminal.
func TestQueuedRetestCarriesLinkedRetestStatus(t *testing.T) {
	d, parent := queuedRetestDB(t)
	ids := queuedTestFindings(t, d, 1)
	manual, _, created, err := d.CreateFindingRetest(t.Context(), ids[0], "manual still active")
	if err != nil || !created || manual.ConversationID == nil {
		t.Fatalf("manual retest: %v created=%v", err, created)
	}
	queued, _, _, err := d.EnqueueConversationRetests(t.Context(), parent, ids, "", MaxQueuedFindingRetests)
	if err != nil || len(queued) != 1 {
		t.Fatalf("enqueue: %v %v", queued, err)
	}
	claimed, err := d.ClaimNextConversationRetest(t.Context(), parent)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if linked, err := d.LinkConversationRetest(claimed.ID, manual.ID, manual.ConversationID); err != nil || !linked {
		t.Fatal(err)
	}
	if err := d.FinishConversationRetest(claimed.ID, "skipped", "already active"); err != nil {
		t.Fatal(err)
	}
	item := queuedByID(t, d, parent, claimed.ID)
	if item.Status != "skipped" || item.RetestStatus != "pending" {
		t.Fatalf("queue status=%q linked retest status=%q; want skipped + pending", item.Status, item.RetestStatus)
	}
	// The list readback used by the panel and the collect wait must carry it too.
	items := queuedStatuses(t, d, parent)
	if len(items) != 1 || items[0].RetestStatus != "pending" {
		t.Fatalf("list linked status=%q", items[0].RetestStatus)
	}
}

func queuedSQLState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// TestQueuedRetestCreationLocksParentBeforeFinding pins M6: enqueue and child
// creation must take the parent row before the finding row, or the pair
// deadlocks with SQLSTATE 40P01 under the overlap a real queue produces.
func TestQueuedRetestCreationLocksParentBeforeFinding(t *testing.T) {
	d, parent := queuedRetestDB(t)
	ids := queuedTestFindings(t, d, 1)
	if _, _, _, err := d.EnqueueConversationRetests(t.Context(), parent, ids, "", MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	item, err := d.ClaimNextConversationRetest(t.Context(), parent)
	if err != nil || item == nil {
		t.Fatalf("claim: %v %v", item, err)
	}
	txA, err := d.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer txA.Rollback()
	var id int64
	if err := txA.QueryRow(`SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, parent).Scan(&id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, _, err := d.CreateQueuedFindingRetest(context.Background(), item.ID, ids[0], "", parent)
		done <- err
	}()
	// Give the creation enough time to reach its first lock statement; it must
	// be waiting on the parent row, never holding the finding row.
	time.Sleep(300 * time.Millisecond)
	lockErr := txA.QueryRow(`SELECT id FROM findings WHERE id=$1 FOR UPDATE`, ids[0]).Scan(&id)
	_ = txA.Rollback()
	createErr := <-done
	if state := queuedSQLState(lockErr); state == "40P01" {
		t.Fatalf("parent/finding lock inversion deadlocked the enqueue side (40P01)")
	}
	if state := queuedSQLState(createErr); state == "40P01" {
		t.Fatalf("parent/finding lock inversion deadlocked child creation (40P01)")
	}
	if lockErr != nil || createErr != nil {
		t.Fatalf("lock-order regression: finding lock=%v creation=%v", lockErr, createErr)
	}
}

// waitQueuedChildBlockedOnFinding polls pg_stat_activity until child creation
// is waiting on the findings row lock, instead of guessing with a fixed sleep.
func waitQueuedChildBlockedOnFinding(t *testing.T, d *DB) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var blocked bool
		if err := d.QueryRow(`SELECT EXISTS(
			SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND pid<>pg_backend_pid()
			  AND state='active' AND wait_event_type='Lock'
			  AND query LIKE '%FROM findings f WHERE f.id=$1 FOR UPDATE OF f%')`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("queued child creation never blocked on the finding row")
}

// TestQueuedRetestCreationSurvivesConcurrentFindingDelete pins the deletion
// lock order: deletion locks the finding and then cascades its queue row, so
// creation must take the finding before the queue row or the pair deadlocks.
func TestQueuedRetestCreationSurvivesConcurrentFindingDelete(t *testing.T) {
	d, parent := queuedRetestDB(t)
	ids := queuedTestFindings(t, d, 1)
	findingID := ids[0]
	if _, _, _, err := d.EnqueueConversationRetests(t.Context(), parent, ids, "", MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	item, err := d.ClaimNextConversationRetest(t.Context(), parent)
	if err != nil || item == nil {
		t.Fatalf("claim: %v %v", item, err)
	}
	tx, err := d.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRow(`SELECT id FROM findings WHERE id=$1 FOR UPDATE`, findingID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, _, err := d.CreateQueuedFindingRetest(context.Background(), item.ID, findingID, "", parent)
		done <- err
	}()
	waitQueuedChildBlockedOnFinding(t, d)
	_, delErr := tx.Exec(`DELETE FROM findings WHERE id=$1`, findingID)
	var commitErr error
	if delErr == nil {
		commitErr = tx.Commit()
	}
	createErr := <-done
	if state := queuedSQLState(delErr); state == "40P01" {
		t.Fatalf("finding deletion deadlocked against queued child creation (40P01)")
	}
	if state := queuedSQLState(commitErr); state == "40P01" {
		t.Fatalf("finding deletion commit deadlocked against queued child creation (40P01)")
	}
	if state := queuedSQLState(createErr); state == "40P01" {
		t.Fatalf("queued child creation deadlocked against finding deletion (40P01)")
	}
	if delErr != nil || commitErr != nil {
		t.Fatalf("delete finding: exec=%v commit=%v creation=%v", delErr, commitErr, createErr)
	}
	if !errors.Is(createErr, ErrQueuedRetestStopped) {
		t.Fatalf("creation after finding delete: %v; want ErrQueuedRetestStopped", createErr)
	}
	var children, queued int
	if err := d.QueryRow(`SELECT count(*) FROM conversations WHERE parent_conversation_id=$1`, parent).Scan(&children); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM finding_retests WHERE finding_id=$1`, findingID).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if children != 0 || queued != 0 {
		t.Fatalf("vanished item left children=%d retests=%d", children, queued)
	}
}

// TestQueuedRetestCreationRefusesStoppedItem pins the claim→create gap: a stop
// that wins after the claim must not leave a child retest or conversation.
func TestQueuedRetestCreationRefusesStoppedItem(t *testing.T) {
	d, parent := queuedRetestDB(t)
	ids := queuedTestFindings(t, d, 1)
	if _, _, _, err := d.EnqueueConversationRetests(t.Context(), parent, ids, "", MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	item, err := d.ClaimNextConversationRetest(t.Context(), parent)
	if err != nil || item == nil {
		t.Fatalf("claim: %v %v", item, err)
	}
	if _, _, _, err := d.StopQueuedConversationRetests(t.Context(), parent, "stop before create"); err != nil {
		t.Fatal(err)
	}
	_, conv, created, err := d.CreateQueuedFindingRetest(t.Context(), item.ID, ids[0], "", parent)
	if !errors.Is(err, ErrQueuedRetestStopped) {
		t.Fatalf("creation after stop: err=%v created=%v conv=%v", err, created, conv)
	}
	rows, err := d.ListFindingRetests(ids[0])
	if err != nil || len(rows) != 0 {
		t.Fatalf("stopped item still created a child retest: %+v err=%v", rows, err)
	}
}

// TestEnqueueKeepsQueuePositionAcrossCompletedBatches is the M3 regression: a
// later batch continues the position sequence instead of restarting at 1, so the
// API and the child-retest panel never render two items with the same badge.
func TestEnqueueKeepsQueuePositionAcrossCompletedBatches(t *testing.T) {
	d, parent := queuedRetestDB(t)
	ctx := t.Context()
	first := queuedTestFindings(t, d, 2)
	if _, _, _, err := d.EnqueueConversationRetests(ctx, parent, first, "", MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	for _, item := range queuedStatuses(t, d, parent) {
		if err := d.FinishConversationRetest(item.ID, "completed", ""); err != nil {
			t.Fatal(err)
		}
	}
	second := queuedTestFindings(t, d, 2)
	if _, _, _, err := d.EnqueueConversationRetests(ctx, parent, second, "", MaxQueuedFindingRetests); err != nil {
		t.Fatal(err)
	}
	items := queuedStatuses(t, d, parent)
	if len(items) != 4 {
		t.Fatalf("queue rows = %d, want 4", len(items))
	}
	for i, item := range items {
		if want := i + 1; item.Position != want {
			t.Fatalf("row %d position = %d, want %d (%v)", i, item.Position, want, item.FindingID)
		}
	}
}

// TestChildConversationIDsExcludesExternallyLinkedRetests is the M2 regression:
// only conversations the parent owns are returned, so deleting the parent cannot
// cancel a retest that another conversation or an operator already started.
func TestChildConversationIDsExcludesExternallyLinkedRetests(t *testing.T) {
	d, parent := queuedRetestDB(t)
	ctx := t.Context()
	owned, err := d.CreateConversation("auto", "owned child", nil)
	if err != nil {
		t.Fatal(err)
	}
	external, err := d.CreateConversation("auto", "external retest", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM conversations WHERE id=$1`, external.ID) })
	if _, err := d.Exec(`UPDATE conversations SET parent_conversation_id=$1 WHERE id=$2`, parent, owned.ID); err != nil {
		t.Fatal(err)
	}
	ids := queuedTestFindings(t, d, 1)
	queued, _, _, err := d.EnqueueConversationRetests(ctx, parent, ids, "", MaxQueuedFindingRetests)
	if err != nil || len(queued) != 1 {
		t.Fatalf("enqueue: %v %v", queued, err)
	}
	// A skipped row links the retest that was already active for the finding.
	if _, err := d.Exec(`UPDATE conversation_retest_queue SET status='skipped', conversation_id=$2, finished_at=now() WHERE id=$1`, queued[0].ID, external.ID); err != nil {
		t.Fatal(err)
	}
	children, err := d.ChildConversationIDs(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 1 || children[0] != owned.ID {
		t.Fatalf("child ids = %v, want only the owned child %d", children, owned.ID)
	}
}
