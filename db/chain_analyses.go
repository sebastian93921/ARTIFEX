package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sebastianmkk/artifex/locale"
)

// ChainAnalystAgentKey is the seeded conversational agent that proposes and
// writes down an attack chain across existing findings.
const ChainAnalystAgentKey = "chain_analyst"

// MaxChainAnalysisFindings bounds one analysis: the source finding plus related
// findings an analyst can correlate without turning the snapshot into a scan.
const MaxChainAnalysisFindings = 10

// MaxChainAnalysisResultBytes bounds the stored structured conclusion.
const MaxChainAnalysisResultBytes = 128 << 10

// ChainLinkStatuses are the only link states a chain conclusion may use.
var ChainLinkStatuses = []string{"verified", "potential", "blocked"}

// ChainAnalysis is one linked conversation that correlates several existing
// findings. It is advisory: the row never changes finding severity or status.
type ChainAnalysis struct {
	ID             int64           `json:"id"`
	FindingID      int64           `json:"finding_id"`
	ConversationID *int64          `json:"conversation_id,omitempty"`
	FindingIDs     []int64         `json:"finding_ids"`
	Notes          string          `json:"notes"`
	Status         string          `json:"status"`
	Result         json.RawMessage `json:"result,omitempty"`
	Error          string          `json:"error"`
	// Initial is the rendered first-turn message, kept off the wire; it carries
	// the stored snapshots so a run never depends on a second read.
	Initial    string     `json:"-"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

const chainAnalysisCols = `id, finding_id, conversation_id, finding_ids, notes, status, result, error, created_at, started_at, finished_at`

func scanChainAnalysis(row interface{ Scan(...any) error }) (*ChainAnalysis, error) {
	var a ChainAnalysis
	var conversationID sql.NullInt64
	var findingIDs []byte
	var result []byte
	var startedAt, finishedAt sql.NullTime
	err := row.Scan(&a.ID, &a.FindingID, &conversationID, &findingIDs, &a.Notes, &a.Status, &result, &a.Error, &a.CreatedAt, &startedAt, &finishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if conversationID.Valid {
		a.ConversationID = &conversationID.Int64
	}
	if startedAt.Valid {
		a.StartedAt = &startedAt.Time
	}
	if finishedAt.Valid {
		a.FinishedAt = &finishedAt.Time
	}
	if len(findingIDs) > 0 {
		if err := json.Unmarshal(findingIDs, &a.FindingIDs); err != nil {
			return nil, err
		}
	}
	if len(result) > 0 && string(result) != "null" {
		a.Result = result
	}
	return &a, nil
}

// ChainFindingSnapshot is one finding's stored evidence: the finding row plus its
// assets and the originating task's constraints.
type ChainFindingSnapshot struct {
	Finding     map[string]any   `json:"finding"`
	Assets      []map[string]any `json:"assets"`
	Constraints []map[string]any `json:"constraints"`
}

// normalizeChainFindingIDs keeps the source finding first, drops duplicates and
// rejects IDs that do not exist.
func normalizeChainFindingIDs(ctx context.Context, tx *sql.Tx, sourceID int64, related []int64) ([]int64, error) {
	ids := make([]int64, 0, len(related)+1)
	seen := map[int64]bool{sourceID: true}
	ids = append(ids, sourceID)
	for _, id := range related {
		if id <= 0 {
			return nil, locale.NewError("Related finding IDs must be positive")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) > MaxChainAnalysisFindings {
		return nil, locale.Errorf("A chain analysis covers at most %d findings", MaxChainAnalysisFindings)
	}
	var found int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM findings WHERE id = ANY($1::bigint[])`, ids).Scan(&found); err != nil {
		return nil, err
	}
	if found != len(ids) {
		return nil, locale.NewError("One or more selected findings do not exist")
	}
	return ids, nil
}

// loadChainSnapshots loads the selected findings in the analysis order with
// their assets and task constraints.
func loadChainSnapshots(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, findingIDs []int64) ([]ChainFindingSnapshot, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `
SELECT COALESCE(jsonb_agg(jsonb_build_object(
 'finding', to_jsonb(f),
 'assets', COALESCE((SELECT jsonb_agg(to_jsonb(a)) FROM assets a WHERE f.asset_ids @> to_jsonb(ARRAY[a.id])), '[]'::jsonb),
 'constraints', COALESCE((SELECT jsonb_agg(to_jsonb(c)) FROM task_constraints c JOIN tasks t ON t.exploration_id=c.exploration_id WHERE t.id=f.task_id), '[]'::jsonb)
) ORDER BY array_position($1::bigint[], f.id)), '[]'::jsonb)
FROM findings f WHERE f.id = ANY($1::bigint[])`, findingIDs).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var snapshots []ChainFindingSnapshot
	if err := json.Unmarshal(raw, &snapshots); err != nil {
		return nil, err
	}
	return snapshots, nil
}

// CreateChainAnalysis atomically creates the chain-analysis row, its joint
// conversation and the initial snapshot message. An active analysis for the same
// source finding is returned without dispatching a second run.
func (d *DB) CreateChainAnalysis(ctx context.Context, sourceFindingID int64, related []int64, notes string, participants []string) (*ChainAnalysis, *Conversation, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, false, err
	}
	defer tx.Rollback()
	var title string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(f.name,''), NULLIF(f.vulnclass,''), $2) FROM findings f WHERE f.id=$1 FOR UPDATE OF f`,
		sourceFindingID, locale.Text(locale.FromContext(ctx), "Uncategorized")).Scan(&title)
	if err != nil {
		return nil, nil, false, err
	}
	existing, err := scanChainAnalysis(tx.QueryRowContext(ctx, `SELECT `+chainAnalysisCols+` FROM chain_analyses
		WHERE finding_id=$1 AND status IN ('pending','running')`, sourceFindingID))
	if err != nil {
		return nil, nil, false, err
	}
	if existing != nil {
		return existing, nil, false, nil
	}
	ids, err := normalizeChainFindingIDs(ctx, tx, sourceFindingID, related)
	if err != nil {
		return nil, nil, false, err
	}
	snapshots, err := loadChainSnapshots(ctx, tx, ids)
	if err != nil {
		return nil, nil, false, err
	}
	idsJSON, err := json.Marshal(ids)
	if err != nil {
		return nil, nil, false, err
	}
	if runes := []rune(title); len(runes) > 100 {
		title = string(runes[:100])
	}
	c, err := scanConv(tx.QueryRowContext(ctx, `INSERT INTO conversations(agent_key,title,participants) VALUES ($1,$2,$3::jsonb) RETURNING `+convCols,
		ChainAnalystAgentKey, locale.Text(locale.FromContext(ctx), "Chain analysis #%d · %s", sourceFindingID, title), participantsJSON(participants)))
	if err != nil {
		return nil, nil, false, err
	}
	a, err := scanChainAnalysis(tx.QueryRowContext(ctx, `INSERT INTO chain_analyses(finding_id,conversation_id,finding_ids,notes) VALUES ($1,$2,$3::jsonb,$4) RETURNING `+chainAnalysisCols,
		sourceFindingID, c.ID, string(idsJSON), strings.TrimSpace(notes)))
	if err != nil {
		return nil, nil, false, err
	}
	msg := chainInitialMessage(locale.FromContext(ctx), a, snapshots)
	a.Initial = msg
	if _, err = tx.ExecContext(ctx, `INSERT INTO conversation_activities(conversation_id,worker,kind,summary,detail) VALUES ($1,$2,'user',$3,$4)`,
		c.ID, ChainAnalystAgentKey, locale.Text(locale.FromContext(ctx), "Analyze the chain across findings %s", chainFindingRefList(ids)), msg); err != nil {
		return nil, nil, false, err
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, false, err
	}
	return a, &c, true, nil
}

// InitialMessageForLanguage returns the persisted first-turn snapshot message.
func (a *ChainAnalysis) InitialMessageForLanguage(lang locale.Lang) string {
	if a.Initial != "" {
		return a.Initial
	}
	return locale.Text(lang, "Correlate the findings selected for this chain analysis. Read them with get_chain_analysis_context, map the link preconditions, and save the advisory conclusion with save_chain_analysis_result. Do not probe new targets or change any finding.")
}

func chainFindingRefList(ids []int64) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("#%d", id))
	}
	return strings.Join(parts, ", ")
}

// chainInitialMessage renders only built-in instructions and stored finding
// snapshots; the operator's notes are appended verbatim.
func chainInitialMessage(lang locale.Lang, a *ChainAnalysis, snapshots []ChainFindingSnapshot) string {
	var b strings.Builder
	b.WriteString(locale.Text(lang, "Correlate the findings below into one attack chain. Use get_chain_analysis_context to reload the stored snapshots, and search_findings for related findings the selection missed. If the selection contains only the source finding, use search_findings and add the relevant existing findings with add_chain_findings before mapping links; never add findings when the operator selected related findings. Only existing in-scope findings and their stored evidence are in scope: never probe new targets, invent missing links, or change a finding's severity or status. Classify every proposed link as verified (evidence shows the precondition is met), potential (plausible but unconfirmed), or blocked (precondition unmet). Queue a retest only for findings selected for this analysis when a link needs live confirmation, then collect its verdict and evidence. Base the overall severity on the attack path's demonstrated end impact, not automatically on the highest individual severity."))
	if a.Notes != "" {
		b.WriteString(locale.Text(lang, "\n\nOperator notes for this analysis:\n") + a.Notes)
	}
	for i, snap := range snapshots {
		f := snap.Finding
		id := int64Field(f, "id")
		b.WriteString(fmt.Sprintf("\n\n── Finding #%d", id))
		if i == 0 {
			b.WriteString(locale.Text(lang, " (source)"))
		}
		b.WriteString(" ──\n")
		if name := firstNonEmptyString(f, "name", "vulnclass"); name != "" {
			b.WriteString(locale.Text(lang, "Title: ") + name + "\n")
		}
		b.WriteString(locale.Text(lang, "Severity / status: ") + firstNonEmptyString(f, "severity") + " / " + firstNonEmptyString(f, "status") + "\n")
		if taskID := int64Field(f, "task_id"); taskID > 0 {
			b.WriteString(locale.Text(lang, "Task: #%d", taskID) + "\n")
		}
		if summary := firstNonEmptyString(f, "summary"); summary != "" {
			b.WriteString(locale.Text(lang, "Summary: ") + boundChainRunes(summary, 2000, lang) + "\n")
		}
		if evidence := firstNonEmptyString(f, "evidence"); evidence != "" {
			b.WriteString(locale.Text(lang, "Evidence:\n") + boundChainRunes(evidence, 6000, lang) + "\n")
		}
		if len(snap.Assets) > 0 {
			labels := make([]string, 0, len(snap.Assets))
			for _, asset := range snap.Assets {
				if label := firstNonEmptyString(asset, "label", "value", "name"); label != "" {
					labels = append(labels, label)
				}
			}
			if len(labels) > 0 {
				b.WriteString(locale.Text(lang, "Assets: ") + strings.Join(labels, ", ") + "\n")
			}
		}
		if len(snap.Constraints) > 0 {
			notes := make([]string, 0, len(snap.Constraints))
			for _, c := range snap.Constraints {
				if note := firstNonEmptyString(c, "note", "value", "description"); note != "" {
					notes = append(notes, note)
				}
			}
			if len(notes) > 0 {
				b.WriteString(locale.Text(lang, "Task constraints: ") + strings.Join(notes, "; ") + "\n")
			}
		}
	}
	b.WriteString(locale.Text(lang, "\n\nWrite the chain report as Markdown, then call save_chain_analysis_result with the links, unresolved preconditions, severity rationale and summary. Publish the report with publish_artifact so the user can open it from the workspace preview."))
	return b.String()
}

func boundChainRunes(text string, max int, lang locale.Lang) string {
	runes := []rune(text)
	if len(runes) <= max {
		return text
	}
	return string(runes[:max]) + locale.Text(lang, "\n…(truncated; %d characters total)", len(runes))
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func int64Field(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case json.Number:
		n, _ := v.Int64()
		return n
	}
	return 0
}

// ChainAnalysisForConversation loads the analysis linked to a conversation,
// including its stored conclusion.
func (d *DB) ChainAnalysisForConversation(ctx context.Context, conversationID int64) (*ChainAnalysis, error) {
	return scanChainAnalysis(d.QueryRowContext(ctx, `SELECT `+chainAnalysisCols+` FROM chain_analyses WHERE conversation_id=$1`, conversationID))
}

// ChainAnalysisByID reads one analysis without a conversation join.
func (d *DB) ChainAnalysisByID(id int64) (*ChainAnalysis, error) {
	return scanChainAnalysis(d.QueryRow(`SELECT `+chainAnalysisCols+` FROM chain_analyses WHERE id=$1`, id))
}

// ListChainAnalyses returns a finding's analyses newest first.
func (d *DB) ListChainAnalyses(findingID int64) ([]*ChainAnalysis, error) {
	rows, err := d.Query(`SELECT `+chainAnalysisCols+` FROM chain_analyses WHERE finding_id=$1 ORDER BY id DESC`, findingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChainAnalysis{}
	for rows.Next() {
		a, err := scanChainAnalysis(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ChainAnalysisContext returns the analysis plus the stored finding snapshots in
// selection order.
func (d *DB) ChainAnalysisContext(ctx context.Context, conversationID int64) (*ChainAnalysis, []ChainFindingSnapshot, error) {
	a, err := d.ChainAnalysisForConversation(ctx, conversationID)
	if err != nil || a == nil {
		return a, nil, err
	}
	snapshots, err := loadChainSnapshots(ctx, d, a.FindingIDs)
	return a, snapshots, err
}

// AddChainFindings expands a source-only analysis with existing related
// findings. It is allowed only before any related finding was selected, so an
// operator selection is never silently widened.
func (d *DB) AddChainFindings(ctx context.Context, conversationID int64, findingIDs []int64) ([]int64, []int64, error) {
	if conversationID <= 0 {
		return nil, nil, locale.NewError("This conversation has no chain analysis; start one from finding details")
	}
	if len(findingIDs) == 0 {
		return nil, nil, locale.NewError("Select at least one existing finding to add")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	var raw []byte
	var status string
	var hasResult bool
	err = tx.QueryRowContext(ctx, `SELECT finding_ids, status, (result IS NOT NULL) FROM chain_analyses
		WHERE conversation_id=$1 FOR UPDATE`, conversationID).Scan(&raw, &status, &hasResult)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, locale.NewError("This conversation has no chain analysis; start one from finding details")
	}
	if err != nil {
		return nil, nil, err
	}
	if (status != "pending" && status != "running") || hasResult {
		return nil, nil, locale.NewError("This chain analysis has ended; start a new analysis from finding details")
	}
	var existing []int64
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &existing); err != nil {
			return nil, nil, err
		}
	}
	if len(existing) != 1 {
		return nil, nil, locale.NewError("Related findings were already selected for this analysis; start a new analysis to change the selection")
	}

	seen := map[int64]bool{existing[0]: true}
	added := make([]int64, 0, len(findingIDs))
	for _, id := range findingIDs {
		if id <= 0 {
			return nil, nil, locale.NewError("Finding IDs must be positive")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		added = append(added, id)
	}
	if len(added) == 0 {
		return nil, nil, locale.NewError("Select at least one existing finding to add")
	}
	if len(existing)+len(added) > MaxChainAnalysisFindings {
		return nil, nil, locale.Errorf("A chain analysis covers at most %d findings", MaxChainAnalysisFindings)
	}
	var found int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM findings WHERE id = ANY($1::bigint[])`, added).Scan(&found); err != nil {
		return nil, nil, err
	}
	if found != len(added) {
		return nil, nil, locale.NewError("One or more selected findings do not exist")
	}

	all := append(append([]int64{}, existing...), added...)
	raw, err = json.Marshal(all)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chain_analyses SET finding_ids=$2::jsonb WHERE conversation_id=$1`, conversationID, string(raw)); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return added, all, nil
}

// StartChainAnalysis moves a pending analysis to running. A replay returns false
// so the turn does not run twice.
func (d *DB) StartChainAnalysis(ctx context.Context, id int64) (bool, error) {
	res, err := d.ExecContext(ctx, `UPDATE chain_analyses SET status='running', started_at=now() WHERE id=$1 AND status='pending'`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SaveChainAnalysisResult stores the structured conclusion exactly once. An
// identical retry succeeds; a different second result is refused.
func (d *DB) SaveChainAnalysisResult(ctx context.Context, conversationID int64, result json.RawMessage) error {
	result = json.RawMessage(strings.TrimSpace(string(result)))
	if len(result) == 0 || string(result) == "null" {
		return locale.NewError("The chain result must not be empty")
	}
	if len(result) > MaxChainAnalysisResultBytes {
		return locale.Errorf("The chain result must not exceed %d bytes", MaxChainAnalysisResultBytes)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(result, &obj); err != nil || obj == nil {
		return locale.NewError("The chain result must be a JSON object")
	}
	res, err := d.ExecContext(ctx, `UPDATE chain_analyses SET result=$2::jsonb
		WHERE conversation_id=$1 AND status='running' AND (result IS NULL OR result=$2::jsonb)`, conversationID, string(result))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrChainAnalysisNotRunning
	}
	return nil
}

// ErrChainAnalysisNotRunning is returned when a conclusion is saved after the
// analysis ended (stopped/failed) or before it started.
var ErrChainAnalysisNotRunning = locale.NewError("This chain analysis has ended or has not started; start a new analysis from the finding details")

// FinishChainAnalysis seals the analysis. Cancellation/failure keeps a partial
// conclusion but never reports success; a completed run without a saved result
// is a failure.
func (d *DB) FinishChainAnalysis(id int64, status, reason string) error {
	if status != "completed" && status != "failed" && status != "stopped" {
		return locale.NewError("invalid terminal chain analysis status")
	}
	_, err := d.Exec(`UPDATE chain_analyses SET
		status=CASE WHEN $2='completed' AND result IS NULL THEN 'failed' ELSE $2 END,
		error=CASE WHEN $2='completed' AND result IS NULL THEN $4 ELSE $3 END,
		finished_at=now() WHERE id=$1 AND status IN ('pending','running')`,
		id, status, reason, locale.Text(locale.ServerDefault(), "The analyst did not save a chain conclusion; review the conversation and run the analysis again"))
	return err
}

// FailPendingChainAnalysisForConversation seals an unfinished analysis when the
// runner could not even load it, so it never blocks later analyses.
func (d *DB) FailPendingChainAnalysisForConversation(conversationID int64, reason string) error {
	_, err := d.Exec(`UPDATE chain_analyses SET status='failed', error=$2, finished_at=now()
		WHERE conversation_id=$1 AND status IN ('pending','running')`, conversationID, reason)
	return err
}

// RecoverChainAnalyses stops analyses left unfinished by a previous process.
func (d *DB) RecoverChainAnalyses() error {
	_, err := d.Exec(`UPDATE chain_analyses SET status='stopped', error=$1, finished_at=now()
		WHERE status IN ('pending','running')`,
		locale.Text(locale.ServerDefault(), "Service restarted; chain analysis interrupted. Start a new analysis"))
	return err
}
