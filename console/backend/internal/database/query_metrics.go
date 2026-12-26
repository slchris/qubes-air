package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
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
		case query[i] == '\'' || query[i] == '"':
			end, replacement = skipQuoted(query, i, query[i]), '?'
		case query[i] == '`':
			end = skipQuoted(query, i, '`')
			b.WriteString(query[i:end])
			lastSpace = false
			i = end
			continue
		case query[i] == '[':
			end = skipBracketIdentifier(query, i)
			b.WriteString(query[i:end])
			lastSpace = false
			i = end
			continue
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

func skipBracketIdentifier(s string, i int) int {
	i++
	for i < len(s) && s[i] != ']' {
		i++
	}
	if i < len(s) {
		return i + 1
	}
	return i
}

func skipHexDigits(s string, i int) int {
	for i < len(s) {
		if isHexDigit(s[i]) {
			i++
			continue
		}
		if s[i] == '_' && i+1 < len(s) && isHexDigit(s[i+1]) {
			i++
			continue
		}
		break
	}
	return i
}

func skipDigits(s string, i int) int {
	for i < len(s) {
		if isDigit(s[i]) {
			i++
			continue
		}
		if s[i] == '_' && i+1 < len(s) && isDigit(s[i+1]) {
			i++
			continue
		}
		break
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

type sqlStatementSplitter struct {
	out            []string
	start          int
	word           strings.Builder
	lastByte       byte
	triggerWords   []string
	triggerChecked bool
	inTrigger      bool
	inTriggerBody  bool
	caseDepth      int
	blockDepth     int
}

func splitSQLStatements(query string) []string {
	splitter := &sqlStatementSplitter{triggerWords: make([]string, 0, 3)}
	for i := 0; i < len(query); {
		i = splitter.step(query, i)
	}
	splitter.flushWord(query, len(query))
	if splitter.start < len(query) {
		splitter.out = append(splitter.out, query[splitter.start:])
	}
	return splitter.out
}

func (s *sqlStatementSplitter) step(query string, i int) int {
	c := query[i]
	switch {
	case c == '\'' || c == '"' || c == '`':
		s.flushWord(query, i)
		s.lastByte = c
		return skipQuoted(query, i, c)
	case c == '[':
		s.flushWord(query, i)
		s.lastByte = c
		return skipBracketIdentifier(query, i)
	case hasSQLPrefix(query, i, "--"):
		s.flushWord(query, i)
		return skipLineComment(query, i)
	case hasSQLPrefix(query, i, "/*"):
		s.flushWord(query, i)
		return skipBlockComment(query, i)
	case isIdentifierByte(c):
		s.word.WriteByte(c)
		return i + 1
	case c == ';':
		s.onSemicolon(query, i)
		return i + 1
	default:
		s.flushWord(query, i)
		if c > ' ' {
			s.lastByte = c
		}
		return i + 1
	}
}

func (s *sqlStatementSplitter) onSemicolon(query string, i int) {
	s.flushWord(query, i)
	if s.inTriggerBody {
		s.lastByte = ';'
		return
	}
	s.out = append(s.out, query[s.start:i])
	s.start = i + 1
	s.triggerWords = s.triggerWords[:0]
	s.triggerChecked = false
	s.inTrigger = false
	s.inTriggerBody = false
	s.caseDepth = 0
	s.blockDepth = 0
	s.lastByte = 0
}

func (s *sqlStatementSplitter) flushWord(query string, pos int) {
	if s.word.Len() == 0 {
		return
	}
	upper := strings.ToUpper(s.word.String())
	s.word.Reset()
	switch {
	case s.inTriggerBody:
		s.handleTriggerBodyWord(upper, query, pos)
	case s.inTrigger:
		if upper == "BEGIN" {
			s.inTriggerBody = true
			s.blockDepth = 1
		}
	case !s.triggerChecked:
		s.handleTriggerPrefixWord(upper)
	}
}

func (s *sqlStatementSplitter) handleTriggerBodyWord(word, query string, pos int) {
	switch word {
	case "CASE":
		s.caseDepth++
	case "END":
		if s.caseDepth > 0 {
			s.caseDepth--
			return
		}
		if s.lastByte == '.' || !endsTrigger(query, pos) {
			return
		}
		if s.blockDepth > 0 {
			s.blockDepth--
			if s.blockDepth == 0 {
				s.inTriggerBody = false
				s.inTrigger = false
			}
		}
	}
}

func endsTrigger(query string, pos int) bool {
	for pos < len(query) {
		c := query[pos]
		if c <= ' ' {
			pos++
			continue
		}
		if hasSQLPrefix(query, pos, "--") {
			pos = skipLineComment(query, pos)
			continue
		}
		if hasSQLPrefix(query, pos, "/*") {
			pos = skipBlockComment(query, pos)
			continue
		}
		return c == ';'
	}
	return true
}

func (s *sqlStatementSplitter) handleTriggerPrefixWord(word string) {
	s.triggerWords = append(s.triggerWords, word)
	switch len(s.triggerWords) {
	case 1:
		if word != "CREATE" {
			s.triggerChecked = true
		}
	case 2:
		s.handleSecondTriggerWord(word)
	default:
		s.handleThirdTriggerWord(word)
	}
}

func (s *sqlStatementSplitter) handleSecondTriggerWord(word string) {
	switch word {
	case "TRIGGER":
		s.inTrigger = true
		s.triggerChecked = true
	case "TEMP", "TEMPORARY":
	default:
		s.triggerChecked = true
	}
}

func (s *sqlStatementSplitter) handleThirdTriggerWord(word string) {
	second := s.triggerWords[1]
	if (second == "TEMP" || second == "TEMPORARY") && word == "TRIGGER" {
		s.inTrigger = true
	}
	s.triggerChecked = true
}

func executableSQLStatements(query string) []string {
	statements := splitSQLStatements(query)
	out := statements[:0]
	for _, statement := range statements {
		trimmed := strings.TrimSpace(statement)
		if strings.TrimSpace(normalizeSQL(trimmed)) == "" {
			continue
		}
		out = append(out, trimmed)
	}
	return out
}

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

type busyWaiter struct {
	timeout  time.Duration
	deadline time.Time
	delay    time.Duration
	started  bool
}

func newBusyWaiter(timeout time.Duration) *busyWaiter {
	return &busyWaiter{timeout: timeout, delay: busyRetryInitialDelay}
}

func (w *busyWaiter) retry(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	now := time.Now()
	if !w.started {
		w.started = true
		w.deadline = now.Add(w.timeout)
	}
	remaining := time.Until(w.deadline)
	if w.timeout <= 0 || remaining <= 0 {
		return false, nil
	}
	timer := time.NewTimer(min(w.delay, remaining))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
	}
	w.delay = min(w.delay*2, busyRetryMaxDelay)
	return true, nil
}

func withBusyRetry[T any](ctx context.Context, timeout time.Duration, op func() (T, error)) (T, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, false, err
	}
	value, err := op()
	if err == nil || !isRetryableLockError(err) {
		return value, false, err
	}
	waited := true
	wait := newBusyWaiter(timeout)
	for {
		ok, ctxErr := wait.retry(ctx)
		if ctxErr != nil {
			return value, waited, ctxErr
		}
		if !ok {
			return value, waited, err
		}
		value, err = op()
		if err == nil || !isRetryableLockError(err) {
			return value, waited, err
		}
	}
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
	dsn         string
	m           *queryMetrics
	busyTimeout time.Duration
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

func (c *metricConn) prepareRaw(ctx context.Context, query string) (driver.Stmt, bool, error) {
	return withBusyRetry(ctx, c.busyTimeout, func() (driver.Stmt, error) {
		if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
			return pc.PrepareContext(ctx, query)
		}
		return c.Conn.Prepare(query)
	})
}

func (c *metricConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	storedArgs := append([]driver.NamedValue(nil), args...)
	queryFn := func(opCtx context.Context) (driver.Rows, error) {
		return q.QueryContext(opCtx, query, storedArgs)
	}
	rows, waited, err := withBusyRetry(ctx, c.busyTimeout, func() (driver.Rows, error) {
		return queryFn(ctx)
	})
	if err != nil {
		c.m.observeResult(query, time.Since(start), 0, err, waited)
		return nil, err
	}
	return &metricRows{
		Rows: rows, query: query, ctx: ctx, queryFn: queryFn,
		timeout: c.busyTimeout, m: c.m, start: start, waited: waited,
	}, nil
}

func (c *metricConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	statements := executableSQLStatements(query)
	var (
		res    driver.Result
		rows   int64
		waited bool
		err    error
	)
	if len(statements) <= 1 {
		res, waited, err = withBusyRetry(ctx, c.busyTimeout, func() (driver.Result, error) {
			return e.ExecContext(ctx, query, args)
		})
		rows = rowsAffected(query, res)
	} else {
		res, rows, waited, err = c.execStatements(ctx, statements, args)
	}
	c.m.observeResult(query, time.Since(start), rows, err, waited)
	return res, err
}

func (c *metricConn) execStatements(ctx context.Context, statements []string, args []driver.NamedValue) (driver.Result, int64, bool, error) {
	last := driver.Result(nil)
	var rows int64
	waited := false
	argStart := 0
	for _, statement := range statements {
		var (
			res        driver.Result
			stmtWaited bool
			err        error
		)
		if len(args) == 0 {
			e, ok := c.Conn.(driver.ExecerContext)
			if !ok {
				return nil, rows, waited, driver.ErrSkip
			}
			res, stmtWaited, err = withBusyRetry(ctx, c.busyTimeout, func() (driver.Result, error) {
				return e.ExecContext(ctx, statement, nil)
			})
		} else {
			var stmt driver.Stmt
			stmt, stmtWaited, err = c.prepareRaw(ctx, statement)
			if err != nil {
				return nil, rows, waited || stmtWaited, err
			}
			need := stmt.NumInput()
			stmtArgs, argErr := statementArgs(args, argStart, need)
			if argErr != nil {
				_ = stmt.Close()
				return nil, rows, waited || stmtWaited, argErr
			}
			argStart += need
			se, ok := stmt.(driver.StmtExecContext)
			if !ok {
				_ = stmt.Close()
				return nil, rows, waited || stmtWaited, driver.ErrSkip
			}
			var execWaited bool
			res, execWaited, err = withBusyRetry(ctx, c.busyTimeout, func() (driver.Result, error) {
				return se.ExecContext(ctx, stmtArgs)
			})
			stmtWaited = stmtWaited || execWaited
			_ = stmt.Close()
		}
		if stmtWaited {
			waited = true
		}
		if err != nil {
			return nil, rows, waited, err
		}
		rows += rowsAffected(statement, res)
		last = res
	}
	return last, rows, waited, nil
}

func statementArgs(args []driver.NamedValue, start, need int) ([]driver.NamedValue, error) {
	if need > len(args)-start {
		return nil, fmt.Errorf("not enough args to execute query: want %d got %d", need, len(args)-start)
	}
	if need == 0 {
		return nil, nil
	}
	end := start + need
	hasNamedOutside := false
	for i := range args {
		if args[i].Name != "" && (i < start || i >= end) {
			hasNamedOutside = true
			break
		}
	}
	if start == 0 && !hasNamedOutside {
		return args[start:end], nil
	}
	stmtArgs := make([]driver.NamedValue, 0, len(args))
	stmtArgs = append(stmtArgs, args[start:end]...)
	for i := range args {
		if args[i].Name != "" && (i < start || i >= end) {
			stmtArgs = append(stmtArgs, args[i])
		}
	}
	for i := range stmtArgs {
		stmtArgs[i].Ordinal = i + 1
	}
	return stmtArgs, nil
}

func (c *metricConn) Prepare(query string) (driver.Stmt, error) {
	stmt, waited, err := c.prepareRaw(context.Background(), query)
	_, lockWait := classifySQLiteError(err)
	if waited || lockWait {
		c.m.recordLockWait()
	}
	if err != nil {
		return nil, err
	}
	return &metricStmt{Stmt: stmt, query: query, m: c.m, timeout: c.busyTimeout}, nil
}

func (c *metricConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	stmt, waited, err := c.prepareRaw(ctx, query)
	_, lockWait := classifySQLiteError(err)
	if waited || lockWait {
		c.m.recordLockWait()
	}
	if err != nil {
		return nil, err
	}
	return &metricStmt{Stmt: stmt, query: query, m: c.m, timeout: c.busyTimeout}, nil
}

func (c *metricConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	bt, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, driver.ErrSkip
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, waited, err := withBusyRetry(ctx, c.busyTimeout, func() (driver.Tx, error) {
		return bt.BeginTx(ctx, opts)
	})
	_, lockWait := classifySQLiteError(err)
	if waited || lockWait {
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
	_, lockWait := classifySQLiteError(err)
	if waited || lockWait {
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
	_, lockWait := classifySQLiteError(err)
	if waited || lockWait {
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

type metricStmt struct {
	driver.Stmt
	query   string
	m       *queryMetrics
	timeout time.Duration
}

func (s *metricStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	se, ok := s.Stmt.(driver.StmtExecContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	res, waited, err := withBusyRetry(ctx, s.timeout, func() (driver.Result, error) {
		return se.ExecContext(ctx, args)
	})
	s.m.observeResult(s.query, time.Since(start), rowsAffected(s.query, res), err, waited)
	return res, err
}

func (s *metricStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	sq, ok := s.Stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	storedArgs := append([]driver.NamedValue(nil), args...)
	queryFn := func(opCtx context.Context) (driver.Rows, error) {
		return sq.QueryContext(opCtx, storedArgs)
	}
	rows, waited, err := withBusyRetry(ctx, s.timeout, func() (driver.Rows, error) {
		return queryFn(ctx)
	})
	if err != nil {
		s.m.observeResult(s.query, time.Since(start), 0, err, waited)
		return nil, err
	}
	return &metricRows{
		Rows: rows, query: s.query, ctx: ctx, queryFn: queryFn,
		timeout: s.timeout, m: s.m, start: start, waited: waited,
	}, nil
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
	query   string
	ctx     context.Context
	queryFn func(context.Context) (driver.Rows, error)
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
	case r.count == 0 && r.queryFn != nil && isRetryableLockError(err):
		return r.retryFirstStep(dest, err)
	default:
		r.finish(err)
		return err
	}
}

func (r *metricRows) retryFirstStep(dest []driver.Value, firstErr error) error {
	r.waited = true
	wait := newBusyWaiter(r.timeout)
	lastErr := firstErr
	for {
		ok, ctxErr := wait.retry(r.ctx)
		if ctxErr != nil {
			r.finish(ctxErr)
			return ctxErr
		}
		if !ok {
			r.finish(lastErr)
			return lastErr
		}
		_ = r.Rows.Close()
		rows, err := r.queryFn(r.ctx)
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
	statements := executableSQLStatements(query)
	for i := len(statements) - 1; i >= 0; i-- {
		shape := strings.TrimSpace(normalizeSQL(statements[i]))
		if shape == "" {
			continue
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
