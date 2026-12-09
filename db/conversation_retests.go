package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sebastianmkk/artifex/locale"
)

// MaxQueuedFindingRetests bounds one parent's pending+running retests.
const MaxQueuedFindingRetests = 5

// ConversationRetest is one entry of a chat's sequential retest queue. Status
// moves pending → running → completed/failed/stopped, or pending → skipped when
// an active retest already exists for the finding. Verdict/summary/evidence are
// read from the linked finding_retests row; the queue row owns scheduling state.
type ConversationRetest struct {
	ID                   int64  `json:"id"`
	ParentConversationID int64  `json:"parent_conversation_id"`
	FindingID            int64  `json:"finding_id,string"`
	FindingTitle         string `json:"finding_title,omitempty"`
	FindingSeverity      string `json:"finding_severity,omitempty"`
	Position             int    `json:"position"`
	Status               string `json:"status"`
	// RetestStatus is the linked finding_retests row status. A skipped queue
	// item is terminal, but its linked retest may still be pending/running.
	RetestStatus   string     `json:"retest_status,omitempty"`
	Verdict        string     `json:"verdict,omitempty"`
	Notes          string     `json:"notes,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	Evidence       string     `json:"evidence,omitempty"`
	Error          string     `json:"error,omitempty"`
	RetestID       *int64     `json:"retest_id,omitempty"`
	ConversationID *int64     `json:"conversation_id,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}

const queuedRetestCols = `q.id, q.parent_conversation_id, q.finding_id,
	COALESCE(NULLIF(f.name,''), f.vulnclass, ''), f.severity,
	q.position, q.status, COALESCE(r.status,''), COALESCE(r.verdict,''), q.notes, COALESCE(r.summary,''),
	COALESCE(r.evidence,''), q.error, q.retest_id, q.conversation_id,
	q.created_at, q.started_at, q.finished_at`

const queuedRetestFrom = ` FROM conversation_retest_queue q
	JOIN findings f ON f.id=q.finding_id
	LEFT JOIN finding_retests r ON r.id=q.retest_id`

func scanQueuedRetest(row interface{ Scan(...any) error }) (*ConversationRetest, error) {
	var r ConversationRetest
	err := row.Scan(&r.ID, &r.ParentConversationID, &r.FindingID, &r.FindingTitle, &r.FindingSeverity,
		&r.Position, &r.Status, &r.RetestStatus, &r.Verdict, &r.Notes, &r.Summary, &r.Evidence, &r.Error,
		&r.RetestID, &r.ConversationID, &r.CreatedAt, &r.StartedAt, &r.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func uniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// EnqueueConversationRetests appends finding IDs to a parent chat's queue in the
// given order. The parent row lock serializes concurrent queue calls, so the
// bound and the duplicate check cannot race. Unknown findings are returned in
// missing; IDs already pending/running for this parent are returned in duplicates.
func (d *DB) EnqueueConversationRetests(ctx context.Context, parentID int64, findingIDs []int64, notes string, max int) (queued []*ConversationRetest, duplicates, missing []int64, err error) {
	if max <= 0 {
		max = MaxQueuedFindingRetests
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback()
	var lockedID int64
	if err = tx.QueryRowContext(ctx, `SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, parentID).Scan(&lockedID); err != nil {
		return nil, nil, nil, err
	}
	var active int
	var maxPosition int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE status IN ('pending','running')), COALESCE(MAX(position),0)
		FROM conversation_retest_queue WHERE parent_conversation_id=$1`, parentID).Scan(&active, &maxPosition); err != nil {
		return nil, nil, nil, err
	}
	var ids []int64
	for _, findingID := range findingIDs {
		var exists bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM findings WHERE id=$1)`, findingID).Scan(&exists); err != nil {
			return nil, nil, nil, err
		}
		if !exists {
			missing = append(missing, findingID)
			continue
		}
		// Duplicates of a pending/running item are no-ops and never consume a slot.
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_retest_queue
			WHERE parent_conversation_id=$1 AND finding_id=$2 AND status IN ('pending','running'))`, parentID, findingID).Scan(&exists); err != nil {
			return nil, nil, nil, err
		}
		if exists {
			duplicates = append(duplicates, findingID)
			continue
		}
		if active >= max {
			return nil, nil, nil, locale.Errorf("The retest queue is full; at most %d retests can be pending or running", max)
		}
		var id int64
		err = tx.QueryRowContext(ctx, `INSERT INTO conversation_retest_queue(parent_conversation_id,finding_id,position,notes)
			VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING RETURNING id`, parentID, findingID, maxPosition+1, notes).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			duplicates = append(duplicates, findingID)
			continue
		}
		if err != nil {
			return nil, nil, nil, err
		}
		maxPosition++
		active++
		ids = append(ids, id)
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, nil, err
	}
	if len(ids) == 0 {
		return nil, duplicates, missing, nil
	}
	rows, err := d.QueryContext(ctx, `SELECT `+queuedRetestCols+queuedRetestFrom+` WHERE q.id = ANY($1::bigint[]) ORDER BY q.position, q.id`, ids)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanQueuedRetest(rows)
		if err != nil {
			return nil, nil, nil, err
		}
		queued = append(queued, r)
	}
	return queued, duplicates, missing, rows.Err()
}

// ListConversationRetests returns a parent's queue in request order.
func (d *DB) ListConversationRetests(ctx context.Context, parentID int64) ([]*ConversationRetest, error) {
	rows, err := d.QueryContext(ctx, `SELECT `+queuedRetestCols+queuedRetestFrom+`
		WHERE q.parent_conversation_id=$1 ORDER BY q.position, q.id`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ConversationRetest{}
	for rows.Next() {
		r, err := scanQueuedRetest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimNextConversationRetest atomically moves the earliest pending item to
// running. The partial unique index also allows at most one running item per
// parent, so a second worker (another process) gets no item at all.
func (d *DB) ClaimNextConversationRetest(ctx context.Context, parentID int64) (*ConversationRetest, error) {
	r := &ConversationRetest{}
	err := d.QueryRowContext(ctx, `WITH next AS (
		SELECT id FROM conversation_retest_queue
		WHERE parent_conversation_id=$1 AND status='pending'
		ORDER BY position, id LIMIT 1 FOR UPDATE SKIP LOCKED)
		UPDATE conversation_retest_queue q SET status='running', started_at=now()
		FROM next WHERE q.id=next.id
		RETURNING q.id, q.parent_conversation_id, q.finding_id, q.position, q.status, q.notes,
			q.retest_id, q.conversation_id, q.error, q.created_at, q.started_at, q.finished_at`, parentID).Scan(
		&r.ID, &r.ParentConversationID, &r.FindingID, &r.Position, &r.Status, &r.Notes,
		&r.RetestID, &r.ConversationID, &r.Error, &r.CreatedAt, &r.StartedAt, &r.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if uniqueViolation(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// PendingConversationRetest reports whether a parent still has queued work. The
// pump checks it after deregistering so an enqueue racing with the final claim
// cannot leave items stranded.
func (d *DB) PendingConversationRetest(parentID int64) (bool, error) {
	var pending bool
	err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM conversation_retest_queue WHERE parent_conversation_id=$1 AND status='pending')`, parentID).Scan(&pending)
	return pending, err
}

// ActiveConversationRetest reports whether a parent's queue still has pending or
// running work (guards workspace cleanup against a retest writing files).
func (d *DB) ActiveConversationRetest(parentID int64) (bool, error) {
	var active bool
	err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM conversation_retest_queue WHERE parent_conversation_id=$1 AND status IN ('pending','running'))`, parentID).Scan(&active)
	return active, err
}

// ConversationRetestStatus reads one queue item's scheduling status; a missing
// row returns "" so a runner can tell a deleted queue from a stopped one.
func (d *DB) ConversationRetestStatus(id int64) (string, error) {
	var status string
	err := d.QueryRow(`SELECT status FROM conversation_retest_queue WHERE id=$1`, id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return status, err
}

// LinkConversationRetest records the child retest and conversation created for
// a claimed queue item. A skipped item links the already-active retest instead.
// The update is conditional on the row still running so a stop that won in the
// meantime does not gain links to work it cancelled; the caller then seals the
// child it created itself.
func (d *DB) LinkConversationRetest(id, retestID int64, conversationID *int64) (bool, error) {
	res, err := d.Exec(`UPDATE conversation_retest_queue SET retest_id=$2, conversation_id=$3
		WHERE id=$1 AND status='running'`, id, retestID, conversationID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// FinishConversationRetest seals a queue item with the retest outcome. Terminal
// items release the queue slot; the status constraint rejects anything else.
// The update is conditional so a stop (or any earlier terminal write) wins over
// a late outcome from a runner that was cancelled mid-turn.
func (d *DB) FinishConversationRetest(id int64, status, reason string) error {
	switch status {
	case "completed", "failed", "stopped", "skipped":
	default:
		return locale.NewError("invalid terminal queued retest status")
	}
	_, err := d.Exec(`UPDATE conversation_retest_queue SET status=$2, error=$3, finished_at=now()
		WHERE id=$1 AND status IN ('pending','running')`, id, status, reason)
	return err
}

// StopQueuedConversationRetests stops every pending and running item for a
// parent. A claimed-but-unlinked item has no child conversation yet, so it is
// counted in running but contributes nothing to cancel; the creation path
// re-checks the row under lock and refuses to start after the stop. Run in one
// statement so a pending row claimed concurrently cannot escape the stop.
func (d *DB) StopQueuedConversationRetests(ctx context.Context, parentID int64, reason string) (pending, running int64, conversations []int64, err error) {
	rows, err := d.QueryContext(ctx, `UPDATE conversation_retest_queue
		SET status='stopped', error=$2, finished_at=now()
		WHERE parent_conversation_id=$1 AND status IN ('pending','running')
		RETURNING id, conversation_id, (started_at IS NOT NULL)`, parentID, reason)
	if err != nil {
		return 0, 0, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var conversationID *int64
		var claimed bool
		if err := rows.Scan(&id, &conversationID, &claimed); err != nil {
			return pending, running, nil, err
		}
		if !claimed {
			pending++
			continue
		}
		running++
		if conversationID != nil {
			conversations = append(conversations, *conversationID)
		}
	}
	return pending, running, conversations, rows.Err()
}

// ChildConversationIDs lists the child threads a parent owns. A conversation
// linked from a skipped queue row belongs to whoever started the retest that was
// already active (an operator's manual retest or another parent's child), so it
// is deliberately not included: deleting this parent must not abort it.
func (d *DB) ChildConversationIDs(parentID int64) ([]int64, error) {
	rows, err := d.Query(`SELECT id FROM conversations WHERE parent_conversation_id=$1 ORDER BY id`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// RecoverConversationRetests stops queues left unfinished by a previous process:
// their child runs are gone, so a pending item would block the parent forever.
func (d *DB) RecoverConversationRetests() error {
	_, err := d.Exec(`UPDATE conversation_retest_queue SET status='stopped', error=$1, finished_at=now()
		WHERE status IN ('pending','running')`,
		locale.Text(locale.ServerDefault(), "Service restarted; queued retest interrupted. Queue it again"))
	return err
}
