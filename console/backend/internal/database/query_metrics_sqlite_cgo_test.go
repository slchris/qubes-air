//go:build cgo

package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryMetricsDoesNotRetryBusySnapshot(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "snapshot.db")
	dsn := "file:" + path + "?_foreign_keys=on&_busy_timeout=5000"
	m := newQueryMetrics()
	db := newQueryMetricsDB(dsn, m)
	defer db.Close()
	_, err := db.ExecContext(ctx, `PRAGMA journal_mode=WAL`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TABLE snapshots (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)

	other, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer other.Close()

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var count int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM snapshots`).Scan(&count))

	_, err = other.ExecContext(ctx, `INSERT INTO snapshots (value) VALUES ('committed')`)
	require.NoError(t, err)

	start := time.Now()
	_, err = tx.ExecContext(ctx, `INSERT INTO snapshots (value) VALUES ('stale')`)
	elapsed := time.Since(start)
	require.Error(t, err)
	var se sqlite3.Error
	require.ErrorAs(t, err, &se)
	assert.Equal(t, sqlite3.ErrBusySnapshot, se.ExtendedCode)
	assert.Less(t, elapsed, time.Second, "SQLITE_BUSY_SNAPSHOT cannot succeed on retry and must fail promptly")
}
