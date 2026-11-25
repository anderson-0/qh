package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/anderson-0/qh/internal/engine"
	"github.com/anderson-0/qh/internal/qerr"
	"github.com/anderson-0/qh/internal/sqlx"
)

func init() {
	engine.Register(Engine{})
	engine.Register(Engine{name: "mariadb"})
	// The driver prints connection noise to the process's stderr; qh reports
	// errors itself, and stderr must stay clean for the CLI.
	_ = gomysql.SetLogger(log.New(io.Discard, "", 0))
}

// slotWait is how long a query waits for a free pooled connection.
var slotWait = 10 * time.Second

// drainBudget is how many surplus rows are read past the cap before the
// connection is killed instead (see collect).
const drainBudget = 1000

// Open opens the pool and refuses a session whose SQL mode or client
// character set qh does not support. Each call checks its own session again
// in the setup statement, because the server's settings can change later.
func (Engine) Open(ctx context.Context, spec engine.ConnSpec) (engine.Conn, error) {
	c, p, err := openProbed(ctx, spec)
	if err != nil {
		return nil, err
	}
	if !supportedSession(p.mode, p.charset) {
		c.Close()
		return nil, sessionRefusal()
	}
	return c, nil
}

// openProbed builds the pool, runs the probe on one session and builds the
// conn. It does not judge the probed session; Open does. On success the
// caller owns the returned conn and must Close it.
func openProbed(ctx context.Context, spec engine.ConnSpec) (*conn, probeResult, error) {
	cfg, err := parseConfig(spec.DSN)
	if err != nil {
		return nil, probeResult{}, err
	}
	if spec.Dial != nil {
		cfg.DialFunc = spec.Dial
	}
	if spec.TLS != nil {
		host, _, err := net.SplitHostPort(cfg.Addr)
		if err != nil {
			host = cfg.Addr
		}
		c, err := spec.TLS.Config(host)
		if err != nil {
			return nil, probeResult{}, err
		}
		// cfg.TLS takes priority over the tls= setting; "false" keeps a nil
		// TLS from being re-derived from the connection string.
		cfg.TLS, cfg.AllowFallbackToPlaintext = c, false
		if c == nil {
			cfg.TLSConfig = "false"
		}
	}
	if spec.Password != "" {
		cfg.Passwd = spec.Password
	}
	connector, err := gomysql.NewConnector(cfg)
	if err != nil {
		return nil, probeResult{}, invalidDSN()
	}
	db := sql.OpenDB(connector)
	size := max(spec.PoolSize, 1)
	db.SetMaxOpenConns(size)
	db.SetMaxIdleConns(size)
	db.SetConnMaxIdleTime(10 * time.Minute)
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, err := probe(pctx, db)
	if err != nil {
		db.Close()
		return nil, probeResult{}, err
	}
	f, _ := parseVersion(p.version)
	c := &conn{db: db, readOnly: spec.Mode != engine.ModeRW, dbName: cfg.DBName, flavor: f, mariaDB111: atLeast(p.version, 11, 1)}
	if f == flavorMySQL {
		c.writes = newWriteCanceler(c, connector, size)
	}
	return c, p, nil
}

type conn struct {
	db       *sql.DB
	writes   *writeCanceler
	readOnly bool
	dbName   string
	flavor   flavor
	// mariaDB111: the server reports version 11.1 or later; it matters only
	// for MariaDB (see readOnlyVar).
	mariaDB111 bool
}

func (c *conn) Close() error {
	var err error
	if c.writes != nil {
		err = c.writes.Close()
	}
	return errors.Join(err, c.db.Close())
}

// Ping reads the server version and refuses a session whose SQL mode or
// client character set qh does not support, as Open does.
func (c *conn) Ping(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := probe(ctx, c.db)
	if err != nil {
		return "", err
	}
	if !supportedSession(p.mode, p.charset) {
		return "", sessionRefusal()
	}
	_, display := parseVersion(p.version)
	return display, nil
}

// Query runs one statement. The engine classifies statements itself because
// read-only transactions do not stop SELECT ... INTO OUTFILE or LOAD DATA.
func (c *conn) Query(ctx context.Context, q string, o engine.QueryOpts) (*engine.Result, error) {
	access, err := sqlx.Classify(q, sqlx.MySQL)
	if err != nil {
		return nil, err
	}
	readOnly := o.ReadOnly || c.readOnly
	if readOnly && access != sqlx.Read {
		return nil, readOnlyErr()
	}
	// Defence in depth: the lexer cannot model every quoting mode (sql_mode
	// ANSI_QUOTES and NO_BACKSLASH_ESCAPES change where strings end), so a
	// file-writing clause could be hidden inside what the lexer sees as a
	// string or comment. No read needs these words, so refuse them outright.
	if readOnly {
		if lq := strings.ToLower(q); strings.Contains(lq, "outfile") || strings.Contains(lq, "dumpfile") {
			return nil, readOnlyErr()
		}
	}
	return c.run(ctx, q, o, access, readOnly)
}

// Explain returns the plan for q. EXPLAIN does not execute the statement, but
// MySQL checks write permission (including read-only transactions) as if it
// did, so a statement that writes is explained on a read-write connection in
// a transaction that is always rolled back, and the connection is discarded.
func (c *conn) Explain(ctx context.Context, q string, o engine.QueryOpts) (*engine.Result, error) {
	access, err := sqlx.Classify(q, sqlx.MySQL)
	if err != nil {
		return nil, err
	}
	stmt := "EXPLAIN FORMAT=TREE " + q
	if c.flavor == flavorMariaDB {
		stmt = "EXPLAIN " + q
	}
	qo := engine.QueryOpts{MaxRows: 500, Timeout: o.Timeout}
	var r *engine.Result
	switch {
	case access == sqlx.Read:
		r, err = c.run(ctx, stmt, qo, sqlx.Read, true)
	case o.ReadOnly || c.readOnly:
		return nil, qerr.New(qerr.Invalid, "EXPLAIN of a statement that writes needs a read-write connection on MySQL/MariaDB").
			WithHint("Use a read-write connection, or explain a SELECT")
	default:
		r, err = c.exec(ctx, stmt, qo, access, false)
	}
	if err != nil {
		return nil, err
	}
	return planResult(r), nil
}

// setupSQL sets the per-call limits. A read-only call also makes the session
// read-only and autocommit, so the statement runs as its own read-only
// transaction without a START TRANSACTION/COMMIT round trip each. The
// time_zone assignment carries the session check (checkedTimeZone): on a
// session qh does not support, the whole statement fails with error 1231 and
// the call's SQL is never sent.
func (c *conn) setupSQL(rows int, timeout time.Duration, readOnly bool) string {
	var s string
	if c.flavor == flavorMariaDB {
		s = fmt.Sprintf("SET SESSION sql_select_limit = %d, max_statement_time = %.3f, ", rows, timeout.Seconds())
	} else {
		s = fmt.Sprintf("SET SESSION sql_select_limit = %d, max_execution_time = %d, ", rows, timeout.Milliseconds())
	}
	s += checkedTimeZone()
	if readOnly {
		s += ", autocommit = 1, " + c.readOnlyVar() + " = 1"
	}
	return s
}

// readOnlyVar is the session variable behind SET TRANSACTION READ ONLY.
// MySQL removed tx_read_only in 8.0.3. MariaDB added transaction_read_only in
// 11.1 and deprecated tx_read_only there; older versions have only the latter.
func (c *conn) readOnlyVar() string {
	if c.flavor == flavorMariaDB && !c.mariaDB111 {
		return "tx_read_only"
	}
	return "transaction_read_only"
}

func (c *conn) resetSQL() string {
	timeout := "max_execution_time"
	if c.flavor == flavorMariaDB {
		timeout = "max_statement_time"
	}
	return "SET @qh_released = RELEASE_ALL_LOCKS(), SESSION sql_select_limit = DEFAULT, " + timeout +
		" = DEFAULT, autocommit = DEFAULT, " + c.readOnlyVar() + " = DEFAULT"
}

// acquire reserves a session for one call. Call sessions are not pooled, so
// it usually connects a new one. Its errors are mapped as follows, in this
// order:
//  1. The caller's context is done: canceled or timed out, from ctx.Err()
//     alone, so no connect error text reaches the caller.
//  2. The slot wait expired: database/sql returns the bare context error
//     then. It is compared directly, because a dial timeout also matches
//     errors.Is(err, context.DeadlineExceeded) and is a connection failure.
//  3. Anything else goes through acquireErr.
func (c *conn) acquire(ctx context.Context) (*sql.Conn, error) {
	actx, cancel := context.WithTimeout(ctx, slotWait)
	defer cancel()
	sc, err := c.db.Conn(actx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, classify(ctx, ctx.Err())
		}
		if err == context.DeadlineExceeded && actx.Err() != nil {
			return nil, qerr.New(qerr.Busy, "all connections to this database are in use").WithHint("Retry shortly")
		}
		return nil, acquireErr(err)
	}
	return sc, nil
}

// discard closes sc instead of returning it to the pool.
func discard(sc *sql.Conn) { _ = sc.Raw(func(any) error { return driver.ErrBadConn }) }

// dispose closes a call session instead of returning it to the pool. read
// and exec defer it right after acquire, so it runs on every exit path after
// the path's last statement. Both steps are idempotent: Raw on a closed
// sql.Conn does nothing, and a second Close only reports that the conn is
// done. database/sql ignores the driver's Close error here, so disposal
// never changes a call's result.
func dispose(sc *sql.Conn) {
	discard(sc)
	_ = sc.Close()
}

// finish ends the call session's transaction (see endTransaction). It
// returns the failure of UNLOCK TABLES, COMMIT or ROLLBACK; after a
// successful COMMIT it returns nil. The session gets no reset, because the
// caller closes it.
func (c *conn) finish(sc *sql.Conn, commit, rw bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupWait)
	defer cancel()
	r := c.endTransaction(ctx, sc, commit, rw)
	if r.Committed {
		return nil
	}
	return r.Err
}

// endTransaction sends UNLOCK TABLES (when rw), then COMMIT or ROLLBACK, and
// records which one the server acknowledged. A failure discards sc.
func (c *conn) endTransaction(ctx context.Context, sc *sql.Conn, commit, rw bool) cleanupResult {
	r := cleanupResult{}
	fail := func(err error) cleanupResult { discard(sc); r.Err = err; return r }
	if rw {
		if _, err := sc.ExecContext(ctx, "UNLOCK TABLES"); err != nil {
			return fail(err)
		}
	}
	end := "ROLLBACK"
	if commit {
		end = "COMMIT"
	}
	if _, err := sc.ExecContext(ctx, end); err != nil {
		return fail(err)
	}
	r.Committed, r.RolledBack = commit, !commit
	return r
}

// finishContext ends the transaction and then resets session state, for a
// control session of the write canceller, which goes back to its pool. It
// records the transaction acknowledgement independently of the reset: a
// reset failure cannot erase a successful commit or rollback. A failure of
// either step discards sc.
func (c *conn) finishContext(ctx context.Context, sc *sql.Conn, commit, rw bool) cleanupResult {
	r := c.endTransaction(ctx, sc, commit, rw)
	if r.Err != nil {
		return r
	}
	if _, err := sc.ExecContext(ctx, c.resetSQL()); err != nil {
		discard(sc)
		r.Err = err
	}
	return r
}

func (c *conn) run(ctx context.Context, q string, o engine.QueryOpts, access sqlx.Access, readOnly bool) (*engine.Result, error) {
	if readOnly {
		return c.read(ctx, q, o)
	}
	return c.exec(ctx, q, o, access, true)
}

func callLimits(o engine.QueryOpts) (time.Duration, int) {
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	limit := o.MaxRows
	if limit <= 0 {
		limit = 100
	}
	return timeout, limit
}

// read runs a statement that only reads in two round trips: the session
// setup (read-only, autocommit) and the statement. The session is closed
// after the call instead of going back to the pool.
func (c *conn) read(ctx context.Context, q string, o engine.QueryOpts) (*engine.Result, error) {
	start := time.Now()
	timeout, limit := callLimits(o)
	// The server-side timeout fires first; this is a backstop.
	ctx, cancel := context.WithTimeout(ctx, timeout+2*time.Second)
	defer cancel()
	sc, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer dispose(sc)
	if _, err := sc.ExecContext(ctx, c.setupSQL(limit+1, timeout, true)); err != nil {
		return nil, setupErr(ctx, err)
	}
	qctx, qcancel := context.WithCancel(ctx)
	defer qcancel()
	res, killed, err := collect(qctx, qcancel, sc, q, limit, true)
	if killed {
		// The driver closed the connection when the query was cancelled.
		res.Duration = time.Since(start)
		return res, nil
	}
	if err == nil && len(res.Columns) == 0 {
		err = sc.QueryRowContext(ctx, "SELECT ROW_COUNT()").Scan(&res.RowsAffected)
	}
	if err != nil {
		return nil, classify(ctx, err)
	}
	res.Duration = time.Since(start)
	return res, nil
}

// exec is run with a choice of how the transaction ends: commit false always
// rolls back (used to explain a write without applying anything). The
// session is closed after the transaction ends instead of going back to the
// pool.
func (c *conn) exec(ctx context.Context, q string, o engine.QueryOpts, access sqlx.Access, commit bool) (*engine.Result, error) {
	if c.flavor == flavorMySQL && commit {
		return c.execProtected(ctx, q, o, access)
	}
	start := time.Now()
	timeout, limit := callLimits(o)
	// The server-side timeout fires first; this is a backstop.
	ctx, cancel := context.WithTimeout(ctx, timeout+2*time.Second)
	defer cancel()
	sc, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	// dispose closes sc, so no separate deferred Close: a Close deferred
	// after it would run first and return the used session to the pool.
	defer dispose(sc)
	if _, err := sc.ExecContext(ctx, c.setupSQL(limit+1, timeout, false)); err != nil {
		return nil, setupErr(ctx, err)
	}
	if _, err := sc.ExecContext(ctx, "START TRANSACTION"); err != nil {
		c.finish(sc, false, true)
		return nil, classify(ctx, err)
	}
	fail := func(err error) (*engine.Result, error) {
		c.finish(sc, false, true)
		return nil, classify(ctx, err)
	}
	qctx, qcancel := context.WithCancel(ctx)
	defer qcancel()
	res, killed, err := collect(qctx, qcancel, sc, q, limit, access == sqlx.Read)
	if killed {
		// The driver closed the connection when the query was cancelled; the
		// server rolls back the transaction.
		res.Duration = time.Since(start)
		return res, nil
	}
	if err != nil {
		return fail(err)
	}
	if len(res.Columns) == 0 {
		if err := sc.QueryRowContext(ctx, "SELECT ROW_COUNT()").Scan(&res.RowsAffected); err != nil {
			return fail(err)
		}
	}
	if err := c.finish(sc, commit, true); err != nil {
		return nil, classify(ctx, err)
	}
	res.Duration = time.Since(start)
	return res, nil
}

// collect runs q and reads at most limit rows. sql_select_limit already makes
// the server stop at limit+1 for plain SELECTs; an explicit LIMIT overrides
// it, so for reads collect drains up to drainBudget surplus rows and, if more
// remain, cancels the query (the driver then closes the connection) and
// reports killed. Writes (e.g. MariaDB's DELETE ... RETURNING) always drain,
// because cancelling them would roll the write back.
func collect(ctx context.Context, cancel context.CancelFunc, sc *sql.Conn, q string, limit int, read bool) (*engine.Result, bool, error) {
	return collectWithStop(ctx, cancel, sc, q, limit, read, false)
}

func collectWithStop(ctx context.Context, onCap func(), sc *sql.Conn, q string, limit int, read, drainAfterStop bool) (result *engine.Result, killed bool, err error) {
	rows, err := sc.QueryContext(ctx, q)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		closeErr := rows.Close()
		if drainAfterStop && err == nil {
			err = closeErr
		}
	}()
	terminal := func() error {
		if drainAfterStop {
			for rows.NextResultSet() {
				for rows.Next() {
				}
			}
		}
		return rows.Err()
	}
	cts, err := rows.ColumnTypes()
	if err != nil {
		return nil, false, err
	}
	res := &engine.Result{RowsAffected: -1}
	kinds := make([]colKind, len(cts))
	for i, ct := range cts {
		res.Columns = append(res.Columns, engine.Column{Name: ct.Name(), Type: strings.ToLower(ct.DatabaseTypeName())})
		kinds[i] = kindOf(ct.DatabaseTypeName())
	}
	raw := make([]sql.RawBytes, len(cts))
	ptrs := make([]any, len(cts))
	for i := range raw {
		ptrs[i] = &raw[i]
	}
	for rows.Next() {
		if len(res.Rows) == limit {
			res.Truncated = true
			if !read {
				for rows.Next() {
				}
				return res, false, terminal()
			}
			for n := 0; n < drainBudget; n++ {
				if !rows.Next() {
					return res, false, terminal()
				}
			}
			onCap()
			if drainAfterStop {
				for rows.Next() {
				}
				return res, true, terminal()
			}
			return res, true, nil
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, false, err
		}
		row := make([]engine.Value, len(raw))
		for i, b := range raw {
			row[i] = toValue(kinds[i], b)
		}
		res.Rows = append(res.Rows, row)
	}
	return res, false, terminal()
}

// execProtected preserves the query session while the guard attempts server-side
// interruption. Every return path releases registration and both reservations;
// Cleanup closes the query session and returns the control session to its
// pool unless it went bad.
func (c *conn) execProtected(ctx context.Context, q string, o engine.QueryOpts, access sqlx.Access) (*engine.Result, error) {
	start := time.Now()
	timeout, limit := callLimits(o)
	ctx, cancel := context.WithTimeout(ctx, timeout+2*time.Second)
	defer cancel()
	call, err := c.writes.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer call.Cleanup(false)
	sc, err := c.acquire(call.Context())
	if err != nil {
		return nil, err
	}
	if err = call.Prepare(sc, c.setupSQL(limit+1, timeout, false)); err != nil {
		return nil, err
	}
	qctx, err := call.Admit()
	if err != nil {
		return nil, err
	}
	res, _, statementErr := collectWithStop(qctx, call.RequestTruncation, sc, q, limit, access == sqlx.Read, true)
	stop := call.Complete(statementErr)
	if stop.Reason != stopNone || statementErr != nil || ctx.Err() != nil {
		cleanup := call.Cleanup(false)
		if err := interruptionError(ctx, stop, cleanup, statementErr); err != nil {
			return nil, err
		}
		res.Duration = time.Since(start)
		return res, nil
	}
	if len(res.Columns) == 0 {
		if err = sc.QueryRowContext(call.Context(), "SELECT ROW_COUNT()").Scan(&res.RowsAffected); err != nil {
			return nil, interruptionError(ctx, stop, call.Cleanup(false), err)
		}
	}
	if !call.CommitAllowed() {
		if errors.Is(call.Context().Err(), context.DeadlineExceeded) {
			stop.Reason = stopDeadline
		} else {
			stop.Reason = stopCallerCancel
		}
		return nil, interruptionError(ctx, stop, call.Cleanup(false), context.Canceled)
	}
	if err := interruptionError(ctx, stop, call.Cleanup(true), nil); err != nil {
		return nil, err
	}
	res.Duration = time.Since(start)
	return res, nil
}
