package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeSQL(t *testing.T) {
	cases := map[string]string{
		"SELECT * FROM jobs WHERE id = 'secret value' AND attempt = 3": "SELECT * FROM jobs WHERE id = ? AND attempt = ?",
		"SELECT 1 /* comment 'x' */ -- trailing\nFROM zones":           "SELECT ? FROM zones",
		"INSERT INTO t (v) VALUES ('it''s private', 0x2a)":             "INSERT INTO t (v) VALUES (?, ?)",
		"  select   count(*)   from `t12` where n=-7  ":                "select count(*) from `t12` where n=-?",
	}
	for input, want := range cases {
		assert.Equal(t, want, normalizeSQL(input))
	}
}

func TestQueryMetricsRanksAndRedacts(t *testing.T) {
	m := newQueryMetrics()
	for i := 1; i <= 12; i++ {
		stmt := fmt.Sprintf("SELECT * FROM t%d WHERE id = ?", i)
		for j := 0; j < i; j++ {
			m.observe(stmt, time.Duration(i)*time.Millisecond, 2, nil)
		}
	}
	m.observe("SELECT * FROM t12 WHERE id = ?", 5*time.Millisecond, 0, errors.New("boom"))
	snap := m.snapshot()
	require.Len(t, snap.Top, 10)
	assert.Equal(t, "SELECT * FROM t12 WHERE id = ?", snap.Top[0].Statement)
	first := snap.Top[0]
	assert.Equal(t, 13, first.Calls)
	assert.Equal(t, 1, first.Errors)
	assert.Equal(t, int64(24), first.Rows)
	assert.InDelta(t, 12, first.P50MS, 0.001)
	assert.InDelta(t, 12, first.P95MS, 0.001)
	assert.InDelta(t, first.TotalMS/float64(first.Calls), first.MeanMS, 0.001)
	for i := 1; i < len(snap.Top); i++ {
		assert.GreaterOrEqual(t, snap.Top[i-1].TotalMS, snap.Top[i].TotalMS)
	}
}

func TestQueryMetricsBoundsStatementShapes(t *testing.T) {
	m := newQueryMetrics()
	for i := 0; i < queryMetricsMaxShapes+10; i++ {
		m.observe(fmt.Sprintf("SELECT * FROM shape_%d WHERE id = ?", i), time.Millisecond, 0, nil)
	}
	m.mu.Lock()
	shapes := len(m.stats)
	m.mu.Unlock()
	assert.LessOrEqual(t, shapes, queryMetricsMaxShapes+1)
	m.mu.Lock()
	_, hasOther := m.stats["OTHER"]
	m.mu.Unlock()
	assert.True(t, hasOther, "shapes beyond the cap must be collapsed into OTHER")
}

func TestQueryMetricsDriverRecordsShapeRowsAndErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.db")
	m := newQueryMetrics()
	db := newQueryMetricsDB(path, m)
	defer db.Close()
	ctx := context.Background()

	_, err := db.ExecContext(ctx, `CREATE TABLE secrets (id INTEGER PRIMARY KEY, value TEXT, n INTEGER)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO secrets (id, value, n) VALUES (1, 'hidden-value', 42)`)
	require.NoError(t, err)
	var value string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT value FROM secrets WHERE id = 1 AND value = 'hidden-value'`).Scan(&value))
	assert.Equal(t, "hidden-value", value)
	_, err = db.ExecContext(ctx, `INSERT INTO missing_table (value) VALUES ('x')`)
	require.Error(t, err)

	snap := m.snapshot()
	var inserted, selected, failed *QueryStat
	for i := range snap.Top {
		stat := &snap.Top[i]
		assert.NotContains(t, stat.Statement, "hidden-value")
		assert.NotContains(t, stat.Statement, "42")
		switch {
		case strings.HasPrefix(stat.Statement, "INSERT INTO secrets"):
			inserted = stat
		case strings.HasPrefix(stat.Statement, "SELECT value FROM secrets"):
			selected = stat
		case strings.HasPrefix(stat.Statement, "INSERT INTO missing_table"):
			failed = stat
		}
	}
	require.NotNil(t, inserted)
	require.NotNil(t, selected)
	require.NotNil(t, failed)
	assert.Contains(t, inserted.Statement, "VALUES (?, ?, ?)")
	assert.Equal(t, int64(1), inserted.Rows)
	assert.Contains(t, selected.Statement, "id = ? AND value = ?")
	assert.Equal(t, int64(1), selected.Rows)
	assert.Equal(t, 1, selected.Calls)
	assert.Equal(t, 1, failed.Errors)
}

func TestQueryMetricsKeepsCumulativeTotalsWithRecentPercentiles(t *testing.T) {
	m := newQueryMetrics()
	stmt := `SELECT * FROM jobs WHERE id = ?`
	for i := 0; i < queryMetricsPerStatement; i++ {
		m.observe(stmt, 100*time.Millisecond, 2, nil)
	}
	for i := 0; i < queryMetricsPerStatement; i++ {
		m.observe(stmt, time.Millisecond, 1, nil)
	}
	m.observe(stmt, time.Millisecond, 0, errors.New("boom"))

	snap := m.snapshot()
	require.Len(t, snap.Top, 1)
	stat := snap.Top[0]
	assert.Equal(t, 2*queryMetricsPerStatement+1, stat.Calls)
	assert.Equal(t, 1, stat.Errors)
	assert.Equal(t, int64(3*queryMetricsPerStatement), stat.Rows)
	wantTotal := float64(queryMetricsPerStatement)*100 + float64(queryMetricsPerStatement) + 1
	assert.InDelta(t, wantTotal, stat.TotalMS, 0.01)
	assert.InDelta(t, wantTotal/float64(stat.Calls), stat.MeanMS, 0.001)
	assert.InDelta(t, 1, stat.P50MS, 0.001, "percentiles come from the recent sample window")
	assert.InDelta(t, 1, stat.P95MS, 0.001, "percentiles come from the recent sample window")
}

func TestQueryMetricsRecordsSuccessfulWriteAfterLockWait(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "wait.db")
	dsn := "file:" + path + "?_foreign_keys=on&_busy_timeout=5000"
	m := newQueryMetrics()
	db := newQueryMetricsDB(dsn, m)
	defer db.Close()
	_, err := db.ExecContext(ctx, `CREATE TABLE waits (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)

	other, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer other.Close()
	tx, err := other.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO waits (value) VALUES ('held')`)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(ctx, `INSERT INTO waits (value) VALUES ('after wait')`)
		done <- err
	}()
	time.Sleep(150 * time.Millisecond)
	require.NoError(t, tx.Rollback())
	require.NoError(t, <-done)

	snap := m.snapshot()
	assert.Zero(t, snap.BusyErrors, "the successful retried write must not be an error")
	assert.GreaterOrEqual(t, snap.LockWaitEvents, int64(1))
	var inserted *QueryStat
	for i := range snap.Top {
		if strings.HasPrefix(snap.Top[i].Statement, "INSERT INTO waits") {
			inserted = &snap.Top[i]
		}
	}
	require.NotNil(t, inserted)
	assert.Equal(t, 1, inserted.Calls)
	assert.Equal(t, int64(1), inserted.Rows)
	assert.GreaterOrEqual(t, inserted.TotalMS, 100.0)
}

func TestQueryMetricsRecordsSuccessfulReturningWriteAfterLockWait(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "wait-returning.db")
	dsn := "file:" + path + "?_foreign_keys=on&_busy_timeout=5000"
	m := newQueryMetrics()
	db := newQueryMetricsDB(dsn, m)
	defer db.Close()
	_, err := db.ExecContext(ctx, `CREATE TABLE waits (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)

	other, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer other.Close()
	tx, err := other.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO waits (value) VALUES ('held')`)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		var id int
		done <- db.QueryRowContext(ctx, `INSERT INTO waits (value) VALUES ('after wait') RETURNING id`).Scan(&id)
	}()
	time.Sleep(150 * time.Millisecond)
	require.NoError(t, tx.Rollback())
	require.NoError(t, <-done)

	snap := m.snapshot()
	assert.Zero(t, snap.BusyErrors)
	assert.GreaterOrEqual(t, snap.LockWaitEvents, int64(1))
}

func TestQueryMetricsTransactionsCommitAndRollback(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tx.db")
	dsn := "file:" + path + "?_foreign_keys=on&_busy_timeout=5000"
	m := newQueryMetrics()
	db := newQueryMetricsDB(dsn, m)
	defer db.Close()
	_, err := db.ExecContext(ctx, `CREATE TABLE tx_rows (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO tx_rows (value) VALUES ('committed')`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	rolled, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = rolled.ExecContext(ctx, `INSERT INTO tx_rows (value) VALUES ('rolled back')`)
	require.NoError(t, err)
	require.NoError(t, rolled.Rollback())

	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tx_rows`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestStripBusyTimeout(t *testing.T) {
	dsn, timeout := stripBusyTimeout("file:/tmp/x.db?_foreign_keys=on&_busy_timeout=250")
	assert.Equal(t, "file:/tmp/x.db?_foreign_keys=on&_busy_timeout=0", dsn)
	assert.Equal(t, 250*time.Millisecond, timeout)
	dsn, timeout = stripBusyTimeout("/tmp/x.db")
	assert.Equal(t, "/tmp/x.db?_busy_timeout=0", dsn)
	assert.Equal(t, defaultBusyTimeout, timeout)
}

func TestQueryMetricsHonorsContextWhileWaitingForLock(t *testing.T) {
	cases := []struct {
		name    string
		newCtx  func(context.Context) (context.Context, context.CancelFunc)
		wantErr error
	}{
		{
			name: "deadline",
			newCtx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 150*time.Millisecond)
			},
			wantErr: context.DeadlineExceeded,
		},
		{
			name: "cancel",
			newCtx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				time.AfterFunc(150*time.Millisecond, cancel)
				return ctx, cancel
			},
			wantErr: context.Canceled,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "ctx-lock.db")
			dsn := "file:" + path + "?_foreign_keys=on&_busy_timeout=5000"
			m := newQueryMetrics()
			db := newQueryMetricsDB(dsn, m)
			defer db.Close()
			_, err := db.ExecContext(ctx, `CREATE TABLE ctx_locks (id INTEGER PRIMARY KEY, value TEXT)`)
			require.NoError(t, err)

			other, err := sql.Open("sqlite3", dsn)
			require.NoError(t, err)
			defer other.Close()
			tx, err := other.BeginTx(ctx, nil)
			require.NoError(t, err)
			_, err = tx.ExecContext(ctx, `INSERT INTO ctx_locks (value) VALUES ('held')`)
			require.NoError(t, err)

			waitCtx, cancel := tc.newCtx(ctx)
			defer cancel()
			start := time.Now()
			_, err = db.ExecContext(waitCtx, `INSERT INTO ctx_locks (value) VALUES ('blocked')`)
			elapsed := time.Since(start)
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.wantErr)
			assert.Less(t, elapsed, time.Second, "context cancellation must not wait out the busy timeout")
			require.NoError(t, tx.Rollback())
		})
	}
}

func TestQueryMetricsCountsOnlyRealLockWaits(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "real-waits.db")
	dsn := "file:" + path + "?_foreign_keys=on&_busy_timeout=5000"
	m := newQueryMetrics()
	db := newQueryMetricsDB(dsn, m)
	defer db.Close()

	var count int
	slow := `WITH RECURSIVE c(x) AS (VALUES (0) UNION ALL SELECT x + 1 FROM c WHERE x < 600000) SELECT COUNT(*) FROM c`
	require.NoError(t, db.QueryRowContext(ctx, slow).Scan(&count))
	assert.Equal(t, 600001, count)
	snap := m.snapshot()
	assert.Zero(t, snap.LockWaitEvents, "a slow query without lock contention is not a lock wait")
	assert.Zero(t, snap.BusyErrors)

	_, err := db.ExecContext(ctx, `CREATE TABLE short_wait (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	other, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer other.Close()
	tx, err := other.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO short_wait (value) VALUES ('held')`)
	require.NoError(t, err)

	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		_, err := db.ExecContext(ctx, `INSERT INTO short_wait (value) VALUES ('after short wait')`)
		done <- err
	}()
	<-started
	time.Sleep(2 * time.Millisecond)
	require.NoError(t, tx.Rollback())
	require.NoError(t, <-done)

	snap = m.snapshot()
	assert.GreaterOrEqual(t, snap.LockWaitEvents, int64(1), "a short successful lock wait is still a real busy event")
	assert.Zero(t, snap.BusyErrors)
}

func TestNormalizeSQLQuotedIdentifiersAndSeparatedNumbers(t *testing.T) {
	cases := map[string]string{
		`SELECT "it's" FROM t WHERE x = 'secret'`: `SELECT ? FROM t WHERE x = ?`,
		"SELECT `it's` FROM t WHERE x = 'secret'": "SELECT `it's` FROM t WHERE x = ?",
		`SELECT [it's] FROM t WHERE x = 'secret'`: `SELECT [it's] FROM t WHERE x = ?`,
		`SELECT 98_765_432 FROM t`:                `SELECT ? FROM t`,
		`SELECT 0xFF_FF, 1_000.5e2 FROM t`:        `SELECT ?, ? FROM t`,
	}
	for input, want := range cases {
		assert.Equal(t, want, normalizeSQL(input))
		assert.NotContains(t, normalizeSQL(input), "secret")
	}
}

func TestQueryMetricsMultiStatementExecReportsInsertedRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "multi-rows.db")
	m := newQueryMetrics()
	db := newQueryMetricsDB(path, m)
	defer db.Close()

	_, err := db.ExecContext(ctx,
		`CREATE TABLE fresh (id INTEGER PRIMARY KEY, value TEXT); INSERT INTO fresh (value) VALUES ('a'), ('b'), ('c')`)
	require.NoError(t, err)

	snap := m.snapshot()
	var stat *QueryStat
	for i := range snap.Top {
		if strings.HasPrefix(snap.Top[i].Statement, "CREATE TABLE fresh") {
			stat = &snap.Top[i]
		}
	}
	require.NotNil(t, stat)
	assert.Equal(t, 1, stat.Calls)
	assert.Zero(t, stat.Errors)
	assert.Equal(t, int64(3), stat.Rows)
}

func TestSplitSQLStatementsKeepsTriggerBodiesTogether(t *testing.T) {
	query := `CREATE TABLE t (id INTEGER);
CREATE TRIGGER tr AFTER INSERT ON t
BEGIN
	INSERT INTO t (id) VALUES (CASE WHEN 1 THEN 2 ELSE 3 END);
	UPDATE t SET id = id + 1;
END;
INSERT INTO t (id) VALUES (4)`
	statements := executableSQLStatements(query)
	require.Len(t, statements, 3)
	assert.Contains(t, statements[1], "CASE WHEN 1 THEN 2 ELSE 3 END")
	assert.Contains(t, statements[1], "UPDATE t SET id = id + 1")
}

func TestQueryMetricsRecordsBusyAndLockWait(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	dsn := "file:" + path + "?_foreign_keys=on&_busy_timeout=0"
	m := newQueryMetrics()
	db := newQueryMetricsDB(dsn, m)
	defer db.Close()
	ctx := context.Background()

	_, err := db.ExecContext(ctx, `CREATE TABLE locks (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	other, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer other.Close()
	tx, err := other.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO locks (value) VALUES ('held')`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO locks (value) VALUES ('blocked')`)
	require.Error(t, err)
	require.NoError(t, tx.Rollback())

	snap := m.snapshot()
	assert.GreaterOrEqual(t, snap.BusyErrors, int64(1))
	assert.GreaterOrEqual(t, snap.LockWaitEvents, int64(1))
}

func explainStatement(ctx context.Context, db *sql.DB, statement string) ([]string, error) {
	args := make([]any, strings.Count(statement, "?"))
	for i := range args {
		args[i] = nil
	}
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			return nil, err
		}
		plan = append(plan, detail)
	}
	return plan, rows.Err()
}

func TestQueryMetricsRepresentativeDatasetAndPlans(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "representative.db")
	cfg := DefaultConfig()
	cfg.DSN = path

	seed, err := New(cfg)
	require.NoError(t, err)
	require.NoError(t, seed.Close())

	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	tx, err := raw.Begin()
	require.NoError(t, err)
	now := time.Now().UTC()
	for i := 0; i < 100; i++ {
		_, err = tx.Exec(`INSERT INTO zones (id, name, type, status, config, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("zone-%d", i), fmt.Sprintf("zone-name-%d", i), "proxmox", "connected", "{}", now, now)
		require.NoError(t, err)
	}
	for i := 0; i < 1000; i++ {
		_, err = tx.Exec(`INSERT INTO qubes (id, name, type, zone_id, status, spec, ip_address, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("qube-%d", i), fmt.Sprintf("qube-name-%d", i), "app", fmt.Sprintf("zone-%d", i%100), "running", "{}", "10.0.0.2", now, now)
		require.NoError(t, err)
	}
	for i := 0; i < 4000; i++ {
		_, err = tx.Exec(`INSERT INTO jobs (id, qube_id, qube_name, action, state, error, enqueued_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("job-%d", i), fmt.Sprintf("qube-%d", i%1000), fmt.Sprintf("qube-name-%d", i%1000), "start", "queued", "", now)
		require.NoError(t, err)
	}
	for i := 0; i < 1000; i++ {
		_, err = tx.Exec(`INSERT INTO audit_events (occurred_at, request_id, authenticated, auth_disabled, subject, source, method, route, object, object_truncated, status, outcome, latency_ms, zone_scope, persist_class, auth_method) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			now.UnixNano()+int64(i), fmt.Sprintf("req-%d", i), 1, 0, "token-a", "127.0.0.1", "GET", "/api/v1/zones", "", 0, 200, "success", 1, "", "full", "bearer")
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	require.NoError(t, raw.Close())

	db, err := New(cfg)
	require.NoError(t, err)
	defer db.Close()

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				_, err := db.DB().ExecContext(ctx,
					`INSERT INTO jobs (id, qube_id, qube_name, action, state, error, enqueued_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
					fmt.Sprintf("concurrent-%d-%d", w, i), "qube-0", "qube-name-0", "start", "queued", "", time.Now().UTC())
				if err != nil {
					t.Errorf("concurrent job insert: %v", err)
				}
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				var count int
				if err := db.DB().QueryRowContext(ctx,
					`SELECT COUNT(*) FROM jobs WHERE state = ?`, "queued").Scan(&count); err != nil {
					t.Errorf("job count: %v", err)
				}
				zones, err := db.DB().QueryContext(ctx,
					`SELECT id, name FROM zones WHERE status = ? ORDER BY created_at DESC LIMIT ?`, "connected", 20)
				if err != nil {
					t.Errorf("zone list: %v", err)
					continue
				}
				for zones.Next() {
					var id, name string
					if err := zones.Scan(&id, &name); err != nil {
						t.Errorf("zone scan: %v", err)
					}
				}
				_ = zones.Close()
				audits, err := db.DB().QueryContext(ctx,
					`SELECT id, route, status FROM audit_events WHERE persist_class = ? ORDER BY id DESC LIMIT ?`, "full", 20)
				if err != nil {
					t.Errorf("audit list: %v", err)
					continue
				}
				for audits.Next() {
					var id, status int
					var route string
					if err := audits.Scan(&id, &route, &status); err != nil {
						t.Errorf("audit scan: %v", err)
					}
				}
				_ = audits.Close()
				jobs, err := db.DB().QueryContext(ctx,
					`SELECT id, state FROM jobs WHERE qube_id = ? ORDER BY enqueued_at DESC LIMIT ?`, "qube-0", 20)
				if err != nil {
					t.Errorf("job list: %v", err)
					continue
				}
				for jobs.Next() {
					var id, state string
					if err := jobs.Scan(&id, &state); err != nil {
						t.Errorf("job scan: %v", err)
					}
				}
				_ = jobs.Close()
			}
		}()
	}
	wg.Wait()

	var total int
	require.NoError(t, db.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&total))
	assert.Equal(t, 4100, total)

	snap := db.QueryMetrics()
	assert.Equal(t, queryMetricsPerStatement, snap.SampleLimit)
	assert.Equal(t, queryMetricsMaxShapes, snap.MaxStatementShapes)
	require.NotEmpty(t, snap.Top)
	assert.LessOrEqual(t, len(snap.Top), queryMetricsTop)
	explained := 0
	for _, stat := range snap.Top {
		assert.Greater(t, stat.Calls, 0)
		assert.GreaterOrEqual(t, stat.P95MS, stat.P50MS)
		assert.NotContains(t, stat.Statement, "concurrent-")
		assert.NotContains(t, stat.Statement, "zone-name-")
		if strings.HasSuffix(stat.Statement, "…") ||
			!strings.HasPrefix(strings.ToUpper(stat.Statement), "SELECT") {
			continue
		}
		plan, err := explainStatement(ctx, db.DB(), stat.Statement)
		require.NoError(t, err, stat.Statement)
		require.NotEmpty(t, plan, stat.Statement)
		explained++
		t.Logf("EXPLAIN QUERY PLAN %s => %s", stat.Statement, strings.Join(plan, "; "))
	}
	require.Greater(t, explained, 0, "top SQLite statements must include an explainable SELECT")
}

func TestNormalizeSQLDoesNotLeakCommentAndExponentLiterals(t *testing.T) {
	got := normalizeSQL("SELECT /* it's private */ * FROM t WHERE x = 'hunter2'")
	assert.Equal(t, "SELECT * FROM t WHERE x = ?", got)
	assert.NotContains(t, got, "hunter2")

	got = normalizeSQL("SELECT 1 -- don't leak\nFROM t WHERE x = 'secret'")
	assert.Equal(t, "SELECT ? FROM t WHERE x = ?", got)
	assert.NotContains(t, got, "secret")

	assert.Equal(t, "SELECT ?, ?", normalizeSQL("SELECT 98765.4321e2, 1.5E-3"))
	assert.Equal(t, "SELECT ? FROM t", normalizeSQL("SELECT '/* not a comment */' FROM t"))
}

func TestQueryMetricsDoesNotReplayStatementOnLockWait(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "replay.db")
	dsn := "file:" + path + "?_foreign_keys=on&_busy_timeout=5000"
	m := newQueryMetrics()
	db := newQueryMetricsDB(dsn, m)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err := db.ExecContext(ctx, `CREATE TABLE main_rows (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TEMP TABLE temp_rows (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)

	other, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer other.Close()
	tx, err := other.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO main_rows (value) VALUES ('held')`)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(ctx,
			`INSERT INTO temp_rows (value) VALUES ('once'); INSERT INTO main_rows (value) VALUES ('after wait')`)
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	require.NoError(t, tx.Rollback())
	require.NoError(t, <-done)

	var tempCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM temp_rows`).Scan(&tempCount))
	assert.Equal(t, 1, tempCount, "the first statement must not be replayed while waiting for a lock")
	var mainCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM main_rows`).Scan(&mainCount))
	assert.Equal(t, 1, mainCount)
}

func TestQueryMetricsPreparedWriteWaitsForLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "prepared.db")
	dsn := "file:" + path + "?_foreign_keys=on&_busy_timeout=5000"
	m := newQueryMetrics()
	db := newQueryMetricsDB(dsn, m)
	defer db.Close()
	_, err := db.ExecContext(ctx, `CREATE TABLE waits (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)

	other, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer other.Close()
	tx, err := other.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO waits (value) VALUES ('held')`)
	require.NoError(t, err)

	stmt, err := db.PrepareContext(ctx, `INSERT INTO waits (value) VALUES (?)`)
	require.NoError(t, err)
	defer stmt.Close()
	done := make(chan error, 1)
	go func() {
		_, err := stmt.ExecContext(ctx, "prepared")
		done <- err
	}()
	time.Sleep(150 * time.Millisecond)
	require.NoError(t, tx.Rollback())
	require.NoError(t, <-done)

	snap := m.snapshot()
	assert.Zero(t, snap.BusyErrors)
	assert.GreaterOrEqual(t, snap.LockWaitEvents, int64(1))
	var inserted *QueryStat
	for i := range snap.Top {
		if strings.HasPrefix(snap.Top[i].Statement, "INSERT INTO waits") {
			inserted = &snap.Top[i]
		}
	}
	require.NotNil(t, inserted, "prepared statements must be recorded")
	assert.Equal(t, 1, inserted.Calls)
	assert.Equal(t, int64(1), inserted.Rows)
}

func TestQueryMetricsDDLRecordsZeroRows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ddl.db")
	m := newQueryMetrics()
	db := newQueryMetricsDB(path, m)
	defer db.Close()
	_, err := db.ExecContext(ctx, `CREATE TABLE first (id INTEGER PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO first (value) VALUES ('x')`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TABLE second (id INTEGER PRIMARY KEY)`)
	require.NoError(t, err)

	snap := m.snapshot()
	var createStat *QueryStat
	for i := range snap.Top {
		if strings.HasPrefix(snap.Top[i].Statement, "CREATE TABLE second") {
			createStat = &snap.Top[i]
		}
	}
	require.NotNil(t, createStat)
	assert.Zero(t, createStat.Rows, "DDL does not report rows changed by an earlier write")
}

func TestQueryMetricsRanksByTotalMeanAndCalls(t *testing.T) {
	m := newQueryMetrics()
	const (
		stmtA = "SELECT * FROM alpha WHERE id = ?"
		stmtB = "SELECT * FROM beta WHERE id = ?"
		stmtC = "SELECT * FROM gamma WHERE id = ?"
	)
	for i := 0; i < 10; i++ {
		m.observe(stmtA, 10*time.Millisecond, 0, nil)
	}
	for i := 0; i < 100; i++ {
		m.observe(stmtB, 2*time.Millisecond, 0, nil)
	}
	m.observe(stmtC, 150*time.Millisecond, 0, nil)

	snap := m.snapshot()
	assert.Equal(t, []string{stmtB, stmtC, stmtA}, statementsOf(snap.TopByTotalMS))
	assert.Equal(t, []string{stmtC, stmtA, stmtB}, statementsOf(snap.TopByMeanMS))
	assert.Equal(t, []string{stmtB, stmtA, stmtC}, statementsOf(snap.TopByCalls))
	assert.Equal(t, statementsOf(snap.TopByTotalMS), statementsOf(snap.Top))
}

func statementsOf(stats []QueryStat) []string {
	out := make([]string, len(stats))
	for i := range stats {
		out[i] = stats[i].Statement
	}
	return out
}

func TestNormalizeSQLRedactsDoubleQuotedValues(t *testing.T) {
	got := normalizeSQL(`SELECT id FROM u WHERE phone = "13800138000"`)
	assert.NotContains(t, got, "13800138000")
	got = normalizeSQL(`INSERT INTO u (email) VALUES ("alice@example.org")`)
	assert.NotContains(t, got, "alice@example.org")
}

func TestQueryMetricsRedactsDoubleQuotedDriverValues(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "double-quoted.db")
	m := newQueryMetrics()
	db := newQueryMetricsDB(path, m)
	defer db.Close()
	_, err := db.ExecContext(ctx, `CREATE TABLE u (id INTEGER PRIMARY KEY, email TEXT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO u (email) VALUES ("alice@example.org")`)
	require.NoError(t, err)
	var got string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT email FROM u WHERE email = "alice@example.org"`).Scan(&got))
	assert.Equal(t, "alice@example.org", got)
	for _, stat := range m.snapshot().Top {
		assert.NotContains(t, stat.Statement, "alice@example.org")
	}
}

func TestSplitSQLStatementsKeepsTriggerWithEndColumn(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "trigger-end.db")
	m := newQueryMetrics()
	db := newQueryMetricsDB(path, m)
	defer db.Close()
	_, err := db.ExecContext(ctx, `CREATE TABLE w (id INTEGER PRIMARY KEY, end TEXT); CREATE TABLE l (v TEXT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TRIGGER tr AFTER INSERT ON w BEGIN INSERT INTO l (v) VALUES (NEW.end); END`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO w (id, end) VALUES (1, 'done')`)
	require.NoError(t, err)
	var v string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT v FROM l`).Scan(&v))
	assert.Equal(t, "done", v)
}

func TestQueryMetricsMultiStatementExecSumsRowsAcrossWrites(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "multi-sum.db")
	m := newQueryMetrics()
	db := newQueryMetricsDB(path, m)
	defer db.Close()
	_, err := db.ExecContext(ctx, `CREATE TABLE r (v TEXT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO r VALUES ('a'),('b'),('c'); CREATE INDEX ri ON r(v)`)
	require.NoError(t, err)

	var stat *QueryStat
	for i := range m.snapshot().Top {
		if strings.HasPrefix(m.snapshot().Top[i].Statement, "INSERT INTO r") {
			stat = &m.snapshot().Top[i]
		}
	}
	require.NotNil(t, stat)
	assert.Equal(t, int64(3), stat.Rows)
}
