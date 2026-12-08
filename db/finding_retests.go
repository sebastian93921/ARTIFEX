package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/sebastianmkk/artifex/locale"
	"strings"
	"time"
)

const FindingRetestAgentKey = "retester"

var ErrRetestNotRunning = locale.NewError("This retest has ended or has not started; start a new retest from the finding details")

// FindingRetest is an immutable historical test once its conversation turn ends.
// Snapshot is only loaded for the agent, never sent with the history list.
type FindingRetest struct {
	ID             int64           `json:"id"`
	FindingID      int64           `json:"finding_id"`
	ConversationID *int64          `json:"conversation_id"`
	Status         string          `json:"status"`
	Verdict        string          `json:"verdict"`
	Notes          string          `json:"notes"`
	Snapshot       json.RawMessage `json:"snapshot,omitempty"`
	Summary        string          `json:"summary"`
	Evidence       string          `json:"evidence"`
	Error          string          `json:"error"`
	CreatedAt      time.Time       `json:"created_at"`
	StartedAt      *time.Time      `json:"started_at"`
	FinishedAt     *time.Time      `json:"finished_at"`
}

const retestCols = `id, finding_id, conversation_id, status, verdict, notes, summary, evidence, error, created_at, started_at, finished_at`

// ActiveFindingRetest is the small status payload polled by the findings list.
// Finding IDs use the same string representation as the findings API.
type ActiveFindingRetest struct {
	ID             int64  `json:"id"`
	FindingID      int64  `json:"finding_id,string"`
	ConversationID int64  `json:"conversation_id"`
	Status         string `json:"status"`
}

func (d *DB) ListActiveFindingRetests(ctx context.Context) ([]ActiveFindingRetest, error) {
	rows, err := d.QueryContext(ctx, `SELECT id, finding_id, conversation_id, status FROM finding_retests
	WHERE status IN ('pending','running') AND conversation_id IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ActiveFindingRetest{}
	for rows.Next() {
		var item ActiveFindingRetest
		if err := rows.Scan(&item.ID, &item.FindingID, &item.ConversationID, &item.Status); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func scanRetest(row interface{ Scan(...any) error }) (*FindingRetest, error) {
	r := &FindingRetest{}
	err := row.Scan(&r.ID, &r.FindingID, &r.ConversationID, &r.Status, &r.Verdict, &r.Notes,
		&r.Summary, &r.Evidence, &r.Error, &r.CreatedAt, &r.StartedAt, &r.FinishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// CreateFindingRetest atomically snapshots the source, creates its conversation
// and persists the first message. A finding row lock deduplicates simultaneous
// clicks across clients; an existing active run is returned without dispatching.
func (d *DB) CreateFindingRetest(ctx context.Context, findingID int64, notes string) (*FindingRetest, *Conversation, bool, error) {
	return d.createFindingRetest(ctx, findingID, notes, nil, nil, nil)
}

// CreateFindingRetestWithParticipants is CreateFindingRetest for a joint retest:
// participants carries the agents taking part, retester first, so the joint
// conversation reuses the same retest lifecycle as the single-agent run.
func (d *DB) CreateFindingRetestWithParticipants(ctx context.Context, findingID int64, notes string, participants []string) (*FindingRetest, *Conversation, bool, error) {
	return d.createFindingRetest(ctx, findingID, notes, participants, nil, nil)
}

// ErrQueuedRetestStopped reports a queue item that stopped or vanished between
// the claim and child creation. Internal sentinel: the server seals the item
// with its own localized reason, so this text is never shown to a user.
var ErrQueuedRetestStopped = errors.New("queued retest stopped before it started")

// CreateQueuedFindingRetest starts one child retest for a claimed queue item.
// Creation takes the parent row, then the finding, then the queue row: that
// order matches enqueue (parent first) and finding deletion (finding, then its
// cascading queue row), so neither pair can deadlock. The queue row is
// re-checked under the same transaction, so a stop that won after the claim
// refuses creation instead of leaving an orphan child.
func (d *DB) CreateQueuedFindingRetest(ctx context.Context, queueID, findingID int64, notes string, parentConversationID int64) (*FindingRetest, *Conversation, bool, error) {
	return d.createFindingRetest(ctx, findingID, notes, nil, &parentConversationID, &queueID)
}

func (d *DB) createFindingRetest(ctx context.Context, findingID int64, notes string, participants []string, parentConversationID, queueID *int64) (*FindingRetest, *Conversation, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, false, err
	}
	defer tx.Rollback()
	// Lock order is parent → finding → queue item: enqueue takes the parent
	// first; deletion takes the finding then cascades the queue row.
	if parentConversationID != nil {
		var parentID int64
		if err = tx.QueryRowContext(ctx, `SELECT id FROM conversations WHERE id=$1 FOR UPDATE`, *parentConversationID).Scan(&parentID); err != nil {
			return nil, nil, false, err
		}
	}
	var title string
	var snapshot []byte
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(f.name,''), NULLIF(f.vulnclass,''), $2),
	jsonb_build_object('finding', to_jsonb(f),
	 'assets', COALESCE((SELECT jsonb_agg(to_jsonb(a)) FROM assets a WHERE f.asset_ids @> to_jsonb(ARRAY[a.id])), '[]'::jsonb),
	 'constraints', COALESCE((SELECT jsonb_agg(to_jsonb(c)) FROM task_constraints c JOIN tasks t ON t.exploration_id=c.exploration_id WHERE t.id=f.task_id), '[]'::jsonb))
	FROM findings f WHERE f.id=$1 FOR UPDATE OF f`, findingID, locale.Text(locale.FromContext(ctx), "Uncategorized")).Scan(&title, &snapshot)
	if errors.Is(err, sql.ErrNoRows) && queueID != nil {
		// The queued item vanished with its cascaded finding.
		return nil, nil, false, ErrQueuedRetestStopped
	}
	if err != nil {
		return nil, nil, false, err
	}
	if queueID != nil {
		var status string
		err = tx.QueryRowContext(ctx, `SELECT status FROM conversation_retest_queue WHERE id=$1 AND parent_conversation_id=$2 FOR UPDATE`, *queueID, *parentConversationID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && status != "running") {
			return nil, nil, false, ErrQueuedRetestStopped
		}
		if err != nil {
			return nil, nil, false, err
		}
	}
	r, err := scanRetest(tx.QueryRowContext(ctx, `SELECT `+retestCols+` FROM finding_retests WHERE finding_id=$1 AND status IN ('pending','running')`, findingID))
	if err != nil {
		return nil, nil, false, err
	}
	if r != nil {
		return r, nil, false, nil
	}
	// Keep the title within the same limit as ordinary conversations.
	if runes := []rune(title); len(runes) > 100 {
		title = string(runes[:100])
	}
	c, err := scanConv(tx.QueryRowContext(ctx, `INSERT INTO conversations(agent_key,title,participants,parent_conversation_id) VALUES ($1,$2,$3::jsonb,$4) RETURNING `+convCols,
		FindingRetestAgentKey, locale.Text(locale.FromContext(ctx), "Retest #%d · %s", findingID, title), participantsJSON(participants), parentConversationID))
	if err != nil {
		return nil, nil, false, err
	}
	r, err = scanRetest(tx.QueryRowContext(ctx, `INSERT INTO finding_retests(finding_id,conversation_id,notes,snapshot) VALUES ($1,$2,$3,$4) RETURNING `+retestCols,
		findingID, c.ID, strings.TrimSpace(notes), snapshot))
	if err != nil {
		return nil, nil, false, err
	}
	msg := r.InitialMessageForLanguage(locale.FromContext(ctx))
	_, err = tx.ExecContext(ctx, `INSERT INTO conversation_activities(conversation_id,worker,kind,summary,detail) VALUES ($1,$2,'user',$3,$4)`,
		c.ID, FindingRetestAgentKey, locale.Text(locale.FromContext(ctx), "Please retest finding #%d", findingID), msg)
	if err != nil {
		return nil, nil, false, err
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, false, err
	}
	return r, &c, true, nil
}

func (r *FindingRetest) InitialMessage() string {
	return r.InitialMessageForLanguage(locale.ServerDefault())
}

// InitialMessageForLanguage renders only built-in instructions, preserving notes verbatim.
func (r *FindingRetest) InitialMessageForLanguage(lang locale.Lang) string {
	msg := locale.Text(lang, "Please retest finding #%d. First call get_finding_retest_context to read the original evidence and constraints linked to this conversation, perform targeted verification, then call record_finding_retest_result to save the conclusion.", r.FindingID)
	if r.Notes != "" {
		msg += locale.Text(lang, "\n\nAdditional notes for this retest:\n") + r.Notes
	}
	return msg
}

func (d *DB) ListFindingRetests(findingID int64) ([]*FindingRetest, error) {
	rows, err := d.Query(`SELECT `+retestCols+` FROM finding_retests WHERE finding_id=$1 ORDER BY id DESC`, findingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*FindingRetest{}
	for rows.Next() {
		r, err := scanRetest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) FindingRetestForConversation(ctx context.Context, conversationID int64) (*FindingRetest, error) {
	r, err := scanRetest(d.QueryRowContext(ctx, `SELECT `+retestCols+` FROM finding_retests WHERE conversation_id=$1`, conversationID))
	if err != nil || r == nil {
		return r, err
	}
	err = d.QueryRowContext(ctx, `SELECT snapshot FROM finding_retests WHERE id=$1`, r.ID).Scan(&r.Snapshot)
	return r, err
}

// FindingRetestByID reads one retest without its snapshot; queue runners only
// need the sealed status/verdict after a child turn ends.
func (d *DB) FindingRetestByID(id int64) (*FindingRetest, error) {
	return scanRetest(d.QueryRow(`SELECT `+retestCols+` FROM finding_retests WHERE id=$1`, id))
}

// FailPendingRetestForConversation seals a conversation's unfinished retest when
// the runner could not even load it — the retest ID is unknown on that path, so
// the conversation ID is the only handle. Without it a transient read error
// leaves the row 'pending' forever: the findings list keeps showing "Retesting" and
// every later retest request is deduplicated against a run that is not happening, with only
// a process restart (RecoverFindingRetests) able to clear it.
func (d *DB) FailPendingRetestForConversation(conversationID int64, reason string) error {
	_, err := d.Exec(`UPDATE finding_retests SET status='failed', error=$2, finished_at=now()
		WHERE conversation_id=$1 AND status IN ('pending','running')`, conversationID, reason)
	return err
}

func (d *DB) StartFindingRetest(ctx context.Context, id int64) (bool, error) {
	res, err := d.ExecContext(ctx, `UPDATE finding_retests SET status='running', started_at=now() WHERE id=$1 AND status='pending'`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordFindingRetestResult never accepts a finding ID: ownership comes from the
// runtime conversation. Identical retries are safe; a second verdict is refused.
func (d *DB) RecordFindingRetestResult(ctx context.Context, conversationID int64, verdict, summary, evidence string) error {
	if verdict != "reproduced" && verdict != "fixed" && verdict != "inconclusive" {
		return locale.NewError("verdict must be reproduced / fixed / inconclusive")
	}
	summary, evidence = strings.TrimSpace(summary), strings.TrimSpace(evidence)
	if summary == "" || evidence == "" {
		return locale.NewError("summary and evidence must not be empty; if inconclusive, describe the checks performed and the blocking reason")
	}
	if len(summary) > 16000 || len(evidence) > 128000 {
		return locale.NewError("Retest result is too long (summary <= 16 KB, evidence <= 128 KB)")
	}
	res, err := d.ExecContext(ctx, `UPDATE finding_retests SET verdict=$2,summary=$3,evidence=$4
	WHERE conversation_id=$1 AND status='running' AND (verdict='' OR (verdict=$2 AND summary=$3 AND evidence=$4))`, conversationID, verdict, summary, evidence)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrRetestNotRunning
	}
	return nil
}

// FinishFindingRetest seals the result. Cancellation/failure takes precedence
// over a staged verdict so an interrupted test cannot appear successfully fixed.
// Only a newly completed fixed verdict updates triage, in the same transaction.
func (d *DB) FinishFindingRetest(id int64, status, reason string) error {
	if status != "completed" && status != "failed" && status != "stopped" {
		return locale.NewError("invalid terminal retest status")
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock the finding before the retest, matching creation and cascading deletion.
	var findingID int64
	err = tx.QueryRow(`SELECT f.id FROM findings f WHERE f.id=(SELECT finding_id FROM finding_retests WHERE id=$1) FOR UPDATE OF f`, id).Scan(&findingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // Finding/retest already deleted.
	}
	if err != nil {
		return err
	}
	var finalStatus, verdict string
	err = tx.QueryRow(`UPDATE finding_retests SET
	status=CASE WHEN $2='completed' AND verdict='' THEN 'failed' ELSE $2 END,
	error=CASE WHEN $2='completed' AND verdict='' THEN $4 ELSE $3 END,
	finished_at=now() WHERE id=$1 AND status IN ('pending','running') RETURNING status,verdict`, id, status, reason, locale.Text(locale.ServerDefault(), "The agent did not save a retest conclusion; review the conversation and retest")).Scan(&finalStatus, &verdict)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // A replay must not overwrite a later manual triage decision.
	}
	if err != nil {
		return err
	}
	if finalStatus == "completed" && verdict == "fixed" {
		// Use the notifying variant, sharing semantics with manual status edits in the details page.
		//
		// Previously a bare UPDATE changed status after a "fixed" retest, but channels with
		// on_status_change received no notification. The UI changed silently and operators
		// had to open the platform to notice. Persist the status and notification event together;
		// SetFindingStatusTx handles details such as skipping events when the status is unchanged.
		// Use context.Background(): this entire legacy function uses context-free d.Begin()/
		// tx.QueryRow/tx.Exec and has no cancellation signal to propagate. Adding a ctx argument
		// would affect server call sites and multiple tests, beyond this change's scope.
		if _, _, _, _, err := SetFindingStatusTx(context.Background(), tx, findingID, FindingFixed); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) RecoverFindingRetests() error {
	_, err := d.Exec(`UPDATE finding_retests SET status='stopped', error=$1, finished_at=now() WHERE status IN ('pending','running')`, locale.Text(locale.ServerDefault(), "Service restarted; retest interrupted. Start a new retest"))
	return err
}
