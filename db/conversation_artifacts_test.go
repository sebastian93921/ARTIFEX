package db

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// artifactTestDB opens the disposable PostgreSQL configured for retention-style
// tests. It never resolves the application database.
func artifactTestDB(t *testing.T) *DB {
	t.Helper()
	dsn := os.Getenv("ARTIFEX_RETENTION_TEST_DSN")
	if dsn == "" {
		t.Skip("ARTIFEX_RETENTION_TEST_DSN required (dedicated disposable loopback PostgreSQL)")
	}
	pg, err := Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	return pg
}

func artifactTestConversation(t *testing.T, d *DB) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRow(`INSERT INTO conversations(agent_key,title) VALUES('artifact-cap','cap') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM conversations WHERE id=$1`, id) })
	return id
}

func artifactLimitError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "artifact limit")
}

// TestUpsertConversationArtifactCapsNewPathsAtomically fills the store close to
// the cap, then publishes from concurrent goroutines. Only the free slots may be
// used, and no combination of count-then-upsert may overshoot.
func TestUpsertConversationArtifactCapsNewPathsAtomically(t *testing.T) {
	d := artifactTestDB(t)
	conv := artifactTestConversation(t, d)
	const prefill = MaxConversationArtifacts - 5
	for i := 0; i < prefill; i++ {
		if _, err := d.UpsertConversationArtifact(conv, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("f%d.txt", i), 1, "text/plain", ""); err != nil {
			t.Fatalf("prefill %d: %v", i, err)
		}
	}

	const publishers = 20
	var wg sync.WaitGroup
	var accepted, limited atomic.Int32
	failures := make([]error, publishers)
	for i := 0; i < publishers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := d.UpsertConversationArtifact(conv, fmt.Sprintf("new-%d.txt", i), fmt.Sprintf("new-%d.txt", i), 1, "text/plain", "")
			switch {
			case err == nil:
				accepted.Add(1)
			case artifactLimitError(err):
				limited.Add(1)
			default:
				failures[i] = err
			}
		}(i)
	}
	wg.Wait()
	for i, err := range failures {
		if err != nil {
			t.Fatalf("publisher %d: %v", i, err)
		}
	}
	if got := accepted.Load(); got != 5 {
		t.Fatalf("accepted = %d, want exactly the 5 free slots (limited=%d)", got, limited.Load())
	}
	if got := limited.Load(); got != publishers-5 {
		t.Fatalf("limited = %d, want %d", got, publishers-5)
	}
	if n, err := d.CountConversationArtifacts(conv); err != nil || n != MaxConversationArtifacts {
		t.Fatalf("count = %d (%v), want %d", n, err, MaxConversationArtifacts)
	}

	// Re-publishing an existing path refreshes its row even at the cap.
	updated, err := d.UpsertConversationArtifact(conv, "f0.txt", "f0.txt", 2, "text/plain", "v2")
	if err != nil {
		t.Fatalf("same-path refresh at cap: %v", err)
	}
	if updated == nil || updated.Size != 2 || updated.Title != "v2" {
		t.Fatalf("refresh = %+v", updated)
	}
	if n, err := d.CountConversationArtifacts(conv); err != nil || n != MaxConversationArtifacts {
		t.Fatalf("count after refresh = %d (%v)", n, err)
	}
}

// TestUpsertConversationArtifactRefreshesSamePath proves a refresh does not
// consume a second slot even when the conversation is otherwise full.
func TestUpsertConversationArtifactRefreshesSamePath(t *testing.T) {
	d := artifactTestDB(t)
	conv := artifactTestConversation(t, d)
	for i := 0; i < MaxConversationArtifacts; i++ {
		if _, err := d.UpsertConversationArtifact(conv, fmt.Sprintf("f%d.txt", i), fmt.Sprintf("f%d.txt", i), 1, "text/plain", ""); err != nil {
			t.Fatalf("prefill %d: %v", i, err)
		}
	}
	art, err := d.UpsertConversationArtifact(conv, "f0.txt", "f0.txt", 7, "text/plain", "refreshed")
	if err != nil || art == nil || art.Size != 7 || art.Title != "refreshed" {
		t.Fatalf("refresh at cap = %+v (%v)", art, err)
	}
	if n, err := d.CountConversationArtifacts(conv); err != nil || n != MaxConversationArtifacts {
		t.Fatalf("count = %d (%v)", n, err)
	}
}
