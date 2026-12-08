package db

import (
	"database/sql"
	"errors"
	"time"
)

// MaxConversationArtifacts bounds the artifacts one conversation may publish.
const MaxConversationArtifacts = 200

// ErrConversationArtifactLimit reports that a NEW path would exceed
// MaxConversationArtifacts. Refreshing an existing path is always allowed.
var ErrConversationArtifactLimit = errors.New("conversation artifact limit reached")

// ConversationArtifact is one file an agent explicitly published from its
// conversation workspace. Path is relative to that workspace and is the stable
// identity used by the download/preview endpoints.
type ConversationArtifact struct {
	ID             int64     `json:"id"`
	ConversationID int64     `json:"conversation_id"`
	Path           string    `json:"path"`
	Name           string    `json:"name"`
	Size           int64     `json:"size"`
	Mime           string    `json:"mime"`
	Title          string    `json:"title,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

const artifactCols = `id, conversation_id, path, name, size, mime, title, created_at, updated_at`

func scanArtifact(row interface{ Scan(...any) error }) (*ConversationArtifact, error) {
	var a ConversationArtifact
	err := row.Scan(&a.ID, &a.ConversationID, &a.Path, &a.Name, &a.Size, &a.Mime, &a.Title, &a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// UpsertConversationArtifact records (or refreshes) one published file. The unique
// (conversation_id, path) pair keeps a re-published report on the same card id.
// Counting, the new-path check and the upsert share one transaction with a
// per-conversation advisory lock, so concurrent publishers cannot overshoot
// MaxConversationArtifacts; a same-path refresh never consumes a slot.
func (d *DB) UpsertConversationArtifact(conversationID int64, path, name string, size int64, mime, title string) (*ConversationArtifact, error) {
	tx, err := d.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, conversationID); err != nil {
		return nil, err
	}
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM conversation_artifacts WHERE conversation_id=$1 AND path=$2)`,
		conversationID, path).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM conversation_artifacts WHERE conversation_id=$1`, conversationID).Scan(&n); err != nil {
			return nil, err
		}
		if n >= MaxConversationArtifacts {
			return nil, ErrConversationArtifactLimit
		}
	}
	row := tx.QueryRow(`
INSERT INTO conversation_artifacts(conversation_id, path, name, size, mime, title)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (conversation_id, path) DO UPDATE
SET name=EXCLUDED.name, size=EXCLUDED.size, mime=EXCLUDED.mime,
    title=EXCLUDED.title, updated_at=now()
RETURNING `+artifactCols, conversationID, path, name, size, mime, title)
	art, err := scanArtifact(row)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return art, nil
}

// ListConversationArtifacts returns a conversation's artifacts, newest first.
func (d *DB) ListConversationArtifacts(conversationID int64) ([]ConversationArtifact, error) {
	rows, err := d.Query(`SELECT `+artifactCols+` FROM conversation_artifacts
WHERE conversation_id=$1 ORDER BY id DESC`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConversationArtifact{}
	for rows.Next() {
		var a ConversationArtifact
		if err := rows.Scan(&a.ID, &a.ConversationID, &a.Path, &a.Name, &a.Size, &a.Mime, &a.Title, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetConversationArtifact looks one artifact up inside its owning conversation;
// an id from another thread is reported as not found.
func (d *DB) GetConversationArtifact(conversationID, id int64) (*ConversationArtifact, error) {
	row := d.QueryRow(`SELECT `+artifactCols+` FROM conversation_artifacts
WHERE conversation_id=$1 AND id=$2`, conversationID, id)
	return scanArtifact(row)
}

// CountConversationArtifacts counts the published artifacts of one conversation.
func (d *DB) CountConversationArtifacts(conversationID int64) (int, error) {
	var n int
	err := d.QueryRow(`SELECT count(*) FROM conversation_artifacts WHERE conversation_id=$1`, conversationID).Scan(&n)
	return n, err
}

// DeleteConversationArtifacts drops every published artifact of one conversation
// (workspace cleanup). Files are removed by the caller; rows are cascade-deleted
// with the conversation itself.
func (d *DB) DeleteConversationArtifacts(conversationID int64) (int64, error) {
	res, err := d.Exec(`DELETE FROM conversation_artifacts WHERE conversation_id=$1`, conversationID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
