package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
)

const (
	queryMetricsTop          = 10
	queryMetricsPerStatement = 1024
	queryMetricsMaxShapes    = 512
	maxNormalizedSQL         = 1024
	defaultBusyTimeout       = 5 * time.Second
	busyRetryInitialDelay    = time.Millisecond
	busyRetryMaxDelay        = 25 * time.Millisecond
)

var (
	sqlStringLiteral = regexp.MustCompile(`'(?:''|[^'])*'`)
	sqlBlockComment  = regexp.MustCompile(`(?s)/\*.*?\*/`)
	sqlLineComment   = regexp.MustCompile(`--[^\n]*`)
	sqlNumberLiteral = regexp.MustCompile(`\b(?:0x[0-9a-fA-F]+|\d+(?:\.\d+)?)\b`)
	sqlWhitespace    = regexp.MustCompile(`\s+`)
)

// QueryStat summarizes one normalized SQLite statement shape.
type QueryStat struct {
	Statement string  `json:"statement"`
	Calls     int     `json:"calls"`
	Errors    int     `json:"errors"`
	Rows      int64   `json:"rows"`
	TotalMS   float64 `json:"total_ms"`
	MeanMS    float64 `json:"mean_ms"`
	P50MS     float64 `json:"p50_ms"`
	P95MS     float64 `json:"p95_ms"`
}

// QueryMetricsSnapshot is the bounded in-process SQLite query view.
type QueryMetricsSnapshot struct {
	SampleLimit        int         `json:"sample_limit"`
	MaxStatementShapes int         `json:"max_statement_shapes"`
	BusyErrors         int64       `json:"busy_errors"`
	LockWaitEvents     int64       `json:"lock_wait_events"`
	Top                []QueryStat `json:"top"`
}

type queryMetrics struct {
	mu             sync.Mutex
	stats          map[string]*queryStatAccum
	busyErrors     int64
	lockWaitEvents int64
}

type queryStatAccum struct {
	calls     int
	total     time.Duration
	durations []time.Duration
	next      int
	rows      int64
	errors    int
}

func newQueryMetrics() *queryMetrics {
	return &queryMetrics{stats: make(map[string]*queryStatAccum)}
}

// normalizeSQL replaces literals and comments so only the statement shape is
// kept; parameter values and personal data never enter the metrics.
func normalizeSQL(query string) string {
	q := sqlStringLiteral.ReplaceAllString(query, "?")
	q = sqlBlockComment.ReplaceAllString(q, " ")
	q = sqlLineComment.ReplaceAllString(q, " ")
	q = sqlNumberLiteral.ReplaceAllString(q, "?")
	q = strings.TrimSpace(sqlWhitespace.ReplaceAllString(q, " "))
	if len(q) > maxNormalizedSQL {
		q = q[:maxNormalizedSQL] + "…"
	}
	return q
}

func (m *queryMetrics) observe(query string, duration time.Duration, rows int64, err error) {
	m.observeResult(query, duration, rows, err, false)
}

func (m *queryMetrics) observeResult(query string, duration time.Duration, rows int64, err error, waited bool) {
	shape := normalizeSQL(query)
	if shape == "" {
		return
	}
	busy, lockWait := classifySQLiteError(err)
	m.mu.Lock()
	defer m.mu.Unlock()
	if busy {
		m.busyErrors++
	}
	if lockWait || waited {
		m.lockWaitEvents++
	}
	acc := m.stats[shape]
	if acc == nil && len(m.stats) >= queryMetricsMaxShapes {
		shape = "OTHER"
		acc = m.stats[shape]
	}
	if acc == nil {
		acc = &queryStatAccum{durations: make([]time.Duration, 0, queryMetricsPerStatement)}
		m.stats[shape] = acc
	}
	acc.add(duration, rows, err != nil)
}

func (m *queryMetrics) recordLockWait() {
	m.mu.Lock()
	m.lockWaitEvents++
	m.mu.Unlock()
}

func (a *queryStatAccum) add(duration time.Duration, rows int64, failed bool) {
	a.calls++
	a.total += duration
	if failed {
		a.errors++
	}
	a.rows += rows
	if len(a.durations) < cap(a.durations) {
		a.durations = append(a.durations, duration)
		return
	}
	a.durations[a.next] = duration
	a.next = (a.next + 1) % len(a.durations)
}

func classifySQLiteError(err error) (busy, lockWait bool) {
	if err == nil {
		return false, false
	}
	var se sqlite3.Error
	if !errors.As(err, &se) {
		return false, false
	}
	switch se.Code {
	case sqlite3.ErrBusy:
		return true, true
	case sqlite3.ErrLocked:
		return false, true
	default:
		return false, false
	}
}

func (m *queryMetrics) snapshot() QueryMetricsSnapshot {
	m.mu.Lock()
	stats := make([]QueryStat, 0, len(m.stats))
	for shape, acc := range m.stats {
		stats = append(stats, acc.stat(shape))
	}
	busy, lockWait := m.busyErrors, m.lockWaitEvents
	m.mu.Unlock()
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].TotalMS != stats[j].TotalMS {
			return stats[i].TotalMS > stats[j].TotalMS
		}
		return stats[i].Statement < stats[j].Statement
	})
	if len(stats) > queryMetricsTop {
		stats = stats[:queryMetricsTop]
	}
	return QueryMetricsSnapshot{
		SampleLimit: queryMetricsPerStatement, MaxStatementShapes: queryMetricsMaxShapes,
		BusyErrors: busy, LockWaitEvents: lockWait, Top: stats,
	}
}

func (a *queryStatAccum) stat(shape string) QueryStat {
	durations := append([]time.Duration(nil), a.durations...)
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	stat := QueryStat{
		Statement: shape, Calls: a.calls, Errors: a.errors, Rows: a.rows,
		TotalMS: durationMS(a.total),
		P50MS:   durationMS(queryPercentile(durations, 0.50)),
		P95MS:   durationMS(queryPercentile(durations, 0.95)),
	}
	if a.calls > 0 {
		stat.MeanMS = stat.TotalMS / float64(a.calls)
	}
	return stat
}

func queryPercentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func durationMS(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

// QueryMetrics returns the in-process SQLite statement summary.
func (d *DB) QueryMetrics() QueryMetricsSnapshot {
	if d.metrics == nil {
		return QueryMetricsSnapshot{}
	}
	return d.metrics.snapshot()
}

type metricConnector struct {
	dsn         string
	m           *queryMetrics
	busyTimeout time.Duration
}

// stripBusyTimeout removes the driver's internal busy timeout so lock waits
// happen in the wrapper and can be counted even when the retried statement
// eventually succeeds. The configured timeout is preserved.
func stripBusyTimeout(dsn string) (string, time.Duration) {
	timeout := defaultBusyTimeout
	base, query, hasQuery := strings.Cut(dsn, "?")
	if !hasQuery {
		return dsn + "?_busy_timeout=0", timeout
	}
	parts := make([]string, 0, strings.Count(query, "&")+2)
	for _, part := range strings.Split(query, "&") {
		if part == "" {
			continue
		}
		key, value, _ := strings.Cut(part, "=")
		if key == "_busy_timeout" || key == "_timeout" {
			if ms, err := strconv.Atoi(value); err == nil && ms >= 0 {
				timeout = time.Duration(ms) * time.Millisecond
			}
			continue
		}
		parts = append(parts, part)
	}
	parts = append(parts, "_busy_timeout=0")
	return base + "?" + strings.Join(parts, "&"), timeout
}

func newQueryMetricsDB(dsn string, m *queryMetrics) *sql.DB {
	dsn, timeout := stripBusyTimeout(dsn)
	return sql.OpenDB(&metricConnector{dsn: dsn, m: m, busyTimeout: timeout})
}

func (c *metricConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite3.SQLiteDriver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &metricConn{Conn: conn, m: c.m, busyTimeout: c.busyTimeout}, nil
}

func (c *metricConnector) Driver() driver.Driver {
	return &sqlite3.SQLiteDriver{}
}

type metricConn struct {
	driver.Conn
	m           *queryMetrics
	busyTimeout time.Duration
}

func isRetryableLockError(err error) bool {
	var se sqlite3.Error
	if !errors.As(err, &se) {
		return false
	}
	return se.Code == sqlite3.ErrBusy && se.ExtendedCode != sqlite3.ErrBusySnapshot
}

type busyBackoff struct {
	deadline time.Time
	delay    time.Duration
	timeout  time.Duration
}

func newBusyBackoff(timeout time.Duration) busyBackoff {
	return busyBackoff{deadline: time.Now().Add(timeout), delay: busyRetryInitialDelay, timeout: timeout}
}

func (b *busyBackoff) retry(ctx context.Context) bool {
	remaining := time.Until(b.deadline)
	if b.timeout <= 0 || remaining <= 0 || ctx.Err() != nil {
		return false
	}
	timer := time.NewTimer(min(b.delay, remaining))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	}
	b.delay = min(b.delay*2, busyRetryMaxDelay)
	return true
}

func withBusyRetry[T any](ctx context.Context, timeout time.Duration, op func() (T, error)) (T, bool, error) {
	backoff := newBusyBackoff(timeout)
	waited := false
	for {
		value, err := op()
		if err == nil || !isRetryableLockError(err) {
			return value, waited, err
		}
		if !backoff.retry(ctx) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return value, waited, ctxErr
			}
			return value, waited, err
		}
		waited = true
	}
}

func (c *metricConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	rows, waited, err := withBusyRetry(ctx, c.busyTimeout, func() (driver.Rows, error) {
		return q.QueryContext(ctx, query, args)
	})
	if err != nil {
		c.m.observeResult(query, time.Since(start), 0, err, waited)
		return nil, err
	}
	return &metricRows{
		Rows: rows, query: query, args: append([]driver.NamedValue(nil), args...),
		ctx: ctx, queryer: q, timeout: c.busyTimeout,
		m: c.m, start: start, waited: waited,
	}, nil
}

func (c *metricConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	res, waited, err := withBusyRetry(ctx, c.busyTimeout, func() (driver.Result, error) {
		return e.ExecContext(ctx, query, args)
	})
	c.m.observeResult(query, time.Since(start), rowsAffected(res), err, waited)
	return res, err
}

func (c *metricConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	bt, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, driver.ErrSkip
	}
	_, waited, err := withBusyRetry(ctx, c.busyTimeout, func() (driver.Tx, error) {
		return bt.BeginTx(ctx, opts)
	})
	if waited {
		c.m.recordLockWait()
	}
	if err != nil {
		return nil, err
	}
	return &metricTx{conn: c, ctx: ctx, timeout: c.busyTimeout}, nil
}

type metricTx struct {
	conn    *metricConn
	ctx     context.Context
	timeout time.Duration
}

func (t *metricTx) Commit() error {
	ctx := context.WithoutCancel(t.ctx)
	_, waited, err := withBusyRetry(ctx, t.timeout, func() (struct{}, error) {
		return struct{}{}, t.conn.execRaw(ctx, "COMMIT")
	})
	if waited {
		t.conn.m.recordLockWait()
	}
	if err != nil {
		_ = t.conn.execRaw(ctx, "ROLLBACK")
	}
	return err
}

func (t *metricTx) Rollback() error {
	ctx := context.WithoutCancel(t.ctx)
	_, waited, err := withBusyRetry(ctx, t.timeout, func() (struct{}, error) {
		return struct{}{}, t.conn.execRaw(ctx, "ROLLBACK")
	})
	if waited {
		t.conn.m.recordLockWait()
	}
	return err
}

func (c *metricConn) execRaw(ctx context.Context, query string) error {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return driver.ErrSkip
	}
	_, err := e.ExecContext(ctx, query, nil)
	return err
}

func (c *metricConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *metricConn) CheckNamedValue(nv *driver.NamedValue) error {
	chk, ok := c.Conn.(driver.NamedValueChecker)
	if !ok {
		return driver.ErrSkip
	}
	return chk.CheckNamedValue(nv)
}

type metricRows struct {
	driver.Rows
	query   string
	args    []driver.NamedValue
	ctx     context.Context
	queryer driver.QueryerContext
	timeout time.Duration
	m       *queryMetrics
	start   time.Time
	waited  bool
	count   int64
	done    bool
}

func (r *metricRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	switch {
	case err == nil:
		r.count++
		return nil
	case errors.Is(err, io.EOF):
		r.finish(nil)
		return err
	case r.count == 0 && r.queryer != nil && isRetryableLockError(err):
		return r.retryFirstStep(dest, err)
	default:
		r.finish(err)
		return err
	}
}

// retryFirstStep re-runs a statement whose first sqlite3_step hit a lock. The
// driver resets the statement on SQLITE_BUSY, so the only way to preserve the
// configured busy timeout is to prepare and step it again.
func (r *metricRows) retryFirstStep(dest []driver.Value, initialErr error) error {
	backoff := newBusyBackoff(r.timeout)
	lastErr := initialErr
	for backoff.retry(r.ctx) {
		r.waited = true
		_ = r.Rows.Close()
		rows, err := r.queryer.QueryContext(r.ctx, r.query, r.args)
		if err != nil {
			if !isRetryableLockError(err) {
				r.finish(err)
				return err
			}
			lastErr = err
			continue
		}
		r.Rows = rows
		err = rows.Next(dest)
		switch {
		case err == nil:
			r.count++
			return nil
		case errors.Is(err, io.EOF):
			r.finish(nil)
			return err
		case isRetryableLockError(err):
			lastErr = err
		default:
			r.finish(err)
			return err
		}
	}
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		lastErr = ctxErr
	}
	r.finish(lastErr)
	return lastErr
}

func (r *metricRows) Close() error {
	err := r.Rows.Close()
	r.finish(err)
	return err
}

func (r *metricRows) finish(err error) {
	if r.done {
		return
	}
	r.done = true
	r.m.observeResult(r.query, time.Since(r.start), r.count, err, r.waited)
}

func rowsAffected(res driver.Result) int64 {
	if res == nil {
		return 0
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0
	}
	return n
}
