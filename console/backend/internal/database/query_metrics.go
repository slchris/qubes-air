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
	if lockWait {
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

func (a *queryStatAccum) add(duration time.Duration, rows int64, failed bool) {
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
	var total time.Duration
	for _, d := range durations {
		total += d
	}
	stat := QueryStat{
		Statement: shape, Calls: len(durations), Errors: a.errors, Rows: a.rows,
		TotalMS: durationMS(total),
		P50MS:   durationMS(queryPercentile(durations, 0.50)),
		P95MS:   durationMS(queryPercentile(durations, 0.95)),
	}
	if len(durations) > 0 {
		stat.MeanMS = stat.TotalMS / float64(len(durations))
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
	dsn string
	m   *queryMetrics
}

func newQueryMetricsDB(dsn string, m *queryMetrics) *sql.DB {
	return sql.OpenDB(&metricConnector{dsn: dsn, m: m})
}

func (c *metricConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite3.SQLiteDriver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &metricConn{Conn: conn, m: c.m}, nil
}

func (c *metricConnector) Driver() driver.Driver {
	return &sqlite3.SQLiteDriver{}
}

type metricConn struct {
	driver.Conn
	m *queryMetrics
}

func (c *metricConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	rows, err := q.QueryContext(ctx, query, args)
	if err != nil {
		c.m.observe(query, time.Since(start), 0, err)
		return nil, err
	}
	return &metricRows{Rows: rows, query: query, m: c.m, start: start}, nil
}

func (c *metricConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	res, err := e.ExecContext(ctx, query, args)
	c.m.observe(query, time.Since(start), rowsAffected(res), err)
	return res, err
}

func (c *metricConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	bt, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, driver.ErrSkip
	}
	return bt.BeginTx(ctx, opts)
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
	query string
	m     *queryMetrics
	start time.Time
	count int64
	done  bool
}

func (r *metricRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	switch {
	case err == nil:
		r.count++
	case errors.Is(err, io.EOF):
		r.finish(nil)
	default:
		r.finish(err)
	}
	return err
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
	r.m.observe(r.query, time.Since(r.start), r.count, err)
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
