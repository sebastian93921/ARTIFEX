package server

import (
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/sebastian93921/artifex/db"
)

// TestMain acquires a PostgreSQL advisory lock (7337741002) for the entire
// server test suite so cross-package DELETE cleanup races with db/agent
// packages are avoided when running `go test ./...`.
func TestMain(m *testing.M) {
	previousSandbox, hadSandbox := os.LookupEnv("ARTIFEX_SANDBOX_EXEC")
	_ = os.Setenv("ARTIFEX_SANDBOX_EXEC", "host") // Integration tests opt in explicitly.
	defer func() {
		if hadSandbox {
			_ = os.Setenv("ARTIFEX_SANDBOX_EXEC", previousSandbox)
		} else {
			_ = os.Unsetenv("ARTIFEX_SANDBOX_EXEC")
		}
	}()
	dsn, _, err := db.DSN()
	if err != nil {
		os.Exit(m.Run())
	}
	conn, err := sql.Open("pgx", dsn)
	if err != nil || conn.Ping() != nil {
		os.Exit(m.Run())
	}
	defer conn.Close()
	if _, err := conn.Exec(`SELECT pg_advisory_lock(7337741002)`); err != nil {
		os.Exit(m.Run())
	}
	defer conn.Exec(`SELECT pg_advisory_unlock(7337741002)`) //nolint:errcheck
	os.Exit(m.Run())
}
