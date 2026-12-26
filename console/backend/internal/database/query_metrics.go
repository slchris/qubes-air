package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math"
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
	lockWaitObservation      = 10 * time.Millisecond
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
	TopByTotalMS       []QueryStat `json:"top_by_total_ms"`
	TopByMeanMS        []QueryStat `json:"top_by_mean_ms"`
	TopByCalls         []QueryStat `json:"top_by_calls"`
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
	var b strings.Builder
	b.Grow(len(query))
	lastSpace := true
	for i := 0; i < len(query); {
		var end int
		var replacement byte
		switch {
		case query[i] == '\'':
			end, replacement = skipQuoted(query, i, '\''), '?'
		case hasSQLPrefix(query, i, "--"):
			end, replacement = skipLineComment(query, i), ' '
		case hasSQLPrefix(query, i, "/*"):
			end, replacement = skipBlockComment(query, i), ' '
		case isNumberStart(query, i):
			end, replacement = skipNumber(query, i), '?'
		case query[i] <= ' ':
			end, replacement = i+1, ' '
		default:
			b.WriteByte(query[i])
			lastSpace = false
			i++
			continue
		}
		i = end
		if replacement == '?' {
			b.WriteByte(replacement)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	q := strings.TrimSpace(b.String())
	if len(q) > maxNormalizedSQL {
		q = q[:maxNormalizedSQL] + "…"
	}
	return q
}

func hasSQLPrefix(query string, i int, prefix string) bool {
	return i+len(prefix) <= len(query) && query[i:i+len(prefix)] == prefix
}

func skipLineComment(query string, i int) int {
	i += 2
	for i < len(query) && query[i] != '\n' {
		i++
	}
	return i
}

func skipBlockComment(query string, i int) int {
	i += 2
	for i+1 < len(query) && (query[i] != '*' || query[i+1] != '/') {
		i++
	}
	if i+1 < len(query) {
		return i + 2
	}
	return len(query)
}

func isNumberStart(query string, i int) bool {
	c := query[i]
	prevIdent := i > 0 && isIdentifierByte(query[i-1])
	if prevIdent {
		return false
	}
	if isDigit(c) {
		return true
	}
	return c == '.' && i+1 < len(query) && isDigit(query[i+1])
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isIdentifierByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' ||
		c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func skipQuoted(s string, i int, quote byte) int {
	i++
	for i < len(s) {
		if s[i] == quote {
			if i+1 < len(s) && s[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return i
}

func skipNumber(s string, i int) int {
	if hasSQLPrefix(s, i, "0x") || hasSQLPrefix(s, i, "0X") {
		return skipHexDigits(s, i+2)
	}
	i = skipDigits(s, i)
	if i < len(s) && s[i] == '.' {
		i = skipDigits(s, i+1)
	}
	return skipExponent(s, i)
}

func skipHexDigits(s string, i int) int {
	for i < len(s) && isHexDigit(s[i]) {
		i++
	}
	return i
}

func skipDigits(s string, i int) int {
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	return i
}

func skipExponent(s string, i int) int {
	if i >= len(s) || (s[i] != 'e' && s[i] != 'E') {
		return i
	}
	j := i + 1
	if j < len(s) && (s[j] == '+' || s[j] == '-') {
		j++
	}
	end := skipDigits(s, j)
	if end == j {
		return i
	}
	return end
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

func (m *queryMetrics) snapshot() QueryMetricsSnapshot {
	m.mu.Lock()
	stats := make([]QueryStat, 0, len(m.stats))
	for shape, acc := range m.stats {
		stats = append(stats, acc.stat(shape))
	}
	busy, lockWait := m.busyErrors, m.lockWaitEvents
	m.mu.Unlock()
	byTotal := rankedTop(stats, func(a, b QueryStat) bool { return a.TotalMS > b.TotalMS })
	byMean := rankedTop(stats, func(a, b QueryStat) bool { return a.MeanMS > b.MeanMS })
	byCalls := rankedTop(stats, func(a, b QueryStat) bool { return a.Calls > b.Calls })
	return QueryMetricsSnapshot{
		SampleLimit: queryMetricsPerStatement, MaxStatementShapes: queryMetricsMaxShapes,
		BusyErrors: busy, LockWaitEvents: lockWait,
		Top: byTotal, TopByTotalMS: byTotal, TopByMeanMS: byMean, TopByCalls: byCalls,
	}
}

func rankedTop(stats []QueryStat, less func(a, b QueryStat) bool) []QueryStat {
	ranked := append([]QueryStat(nil), stats...)
	sort.Slice(ranked, func(i, j int) bool {
		if less(ranked[i], ranked[j]) {
			return true
		}
		if less(ranked[j], ranked[i]) {
			return false
		}
		return ranked[i].Statement < ranked[j].Statement
	})
	if len(ranked) > queryMetricsTop {
		ranked = ranked[:queryMetricsTop]
	}
	return ranked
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

func (c *metricConn) observe(query string, start time.Time, rows int64, err error) {
	elapsed := time.Since(start)
	c.m.observeResult(query, elapsed, rows, err, elapsed >= lockWaitObservation)
}

func (c *metricConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	rows, err := q.QueryContext(ctx, query, args)
	if err != nil {
		c.observe(query, start, 0, err)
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
	c.observe(query, start, rowsAffected(query, res), err)
	return res, err
}

func (c *metricConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &metricStmt{Stmt: stmt, query: query, m: c.m}, nil
}

func (c *metricConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		stmt, err := pc.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		return &metricStmt{Stmt: stmt, query: query, m: c.m}, nil
	}
	return c.Prepare(query)
}

func (c *metricConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	bt, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	tx, err := bt.BeginTx(ctx, opts)
	elapsed := time.Since(start)
	_, lockWait := classifySQLiteError(err)
	if lockWait || elapsed >= lockWaitObservation {
		c.m.recordLockWait()
	}
	if err != nil {
		return nil, err
	}
	return &metricTx{Tx: tx, m: c.m}, nil
}

type metricTx struct {
	driver.Tx
	m *queryMetrics
}

func (t *metricTx) Commit() error {
	start := time.Now()
	err := t.Tx.Commit()
	elapsed := time.Since(start)
	_, lockWait := classifySQLiteError(err)
	if lockWait || elapsed >= lockWaitObservation {
		t.m.recordLockWait()
	}
	return err
}

func (t *metricTx) Rollback() error {
	start := time.Now()
	err := t.Tx.Rollback()
	elapsed := time.Since(start)
	_, lockWait := classifySQLiteError(err)
	if lockWait || elapsed >= lockWaitObservation {
		t.m.recordLockWait()
	}
	return err
}

type metricStmt struct {
	driver.Stmt
	query string
	m     *queryMetrics
}

func (s *metricStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	se, ok := s.Stmt.(driver.StmtExecContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	res, err := se.ExecContext(ctx, args)
	elapsed := time.Since(start)
	s.m.observeResult(s.query, elapsed, rowsAffected(s.query, res), err, elapsed >= lockWaitObservation)
	return res, err
}

func (s *metricStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	sq, ok := s.Stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	rows, err := sq.QueryContext(ctx, args)
	if err != nil {
		elapsed := time.Since(start)
		s.m.observeResult(s.query, elapsed, 0, err, elapsed >= lockWaitObservation)
		return nil, err
	}
	return &metricRows{Rows: rows, query: s.query, m: s.m, start: start}, nil
}

func (s *metricStmt) CheckNamedValue(nv *driver.NamedValue) error {
	chk, ok := s.Stmt.(driver.NamedValueChecker)
	if !ok {
		return driver.ErrSkip
	}
	return chk.CheckNamedValue(nv)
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
		return nil
	case errors.Is(err, io.EOF):
		r.finish(nil)
		return err
	default:
		r.finish(err)
		return err
	}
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
	elapsed := time.Since(r.start)
	r.m.observeResult(r.query, elapsed, r.count, err, elapsed >= lockWaitObservation)
}

func rowsAffected(query string, res driver.Result) int64 {
	if res == nil || !statementChangesRows(query) {
		return 0
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0
	}
	return n
}

func statementChangesRows(query string) bool {
	shape := strings.TrimSpace(normalizeSQL(query))
	if shape == "" {
		return false
	}
	word := strings.ToUpper(firstWord(shape))
	switch word {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		return true
	case "WITH":
		upper := strings.ToUpper(shape)
		for _, kw := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE"} {
			if containsSQLWord(upper, kw) {
				return true
			}
		}
	}
	return false
}

func firstWord(shape string) string {
	i := 0
	for i < len(shape) && isIdentifierByte(shape[i]) {
		i++
	}
	return shape[:i]
}

func containsSQLWord(upper, word string) bool {
	for offset := 0; offset < len(upper); {
		idx := strings.Index(upper[offset:], word)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(word)
		leftOK := start == 0 || !isIdentifierByte(upper[start-1])
		rightOK := end == len(upper) || !isIdentifierByte(upper[end])
		if leftOK && rightOK {
			return true
		}
		offset = end
	}
	return false
}
