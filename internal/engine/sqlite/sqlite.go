// Package sqlite is the SQLite engine.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	msqlite "modernc.org/sqlite"
	sqlitelib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/engine"
	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs"
	"github.com/anderson-0/qh/internal/qerr"
	"github.com/anderson-0/qh/internal/sqliteuri"
	"github.com/anderson-0/qh/internal/sqlx"
)

func init() {
	msqlite.StrictPragmas(true)
	engine.Register(Engine{})
}

// slotWait is how long a query waits for a free connection.
var slotWait = 10 * time.Second

// idleTime is how long an idle physical connection stays open.
var idleTime = 10 * time.Minute

// Engine is the SQLite engine.
type Engine struct{}

func (Engine) Name() string                             { return "sqlite" }
func (Engine) Dialect() sqlx.Dialect                    { return sqlx.SQLite }
func (Engine) Classify(q string) (engine.Access, error) { return sqlx.Classify(q, sqlx.SQLite) }
func (Engine) ReferencedObjects(q string) []string      { return sqlx.ReferencedTables(q, sqlx.SQLite) }

// DisplayableDSN implements engine.DisplayableDSN: a SQLite connection
// string is a file path, which qh already displays.
func (Engine) DisplayableDSN() {}

// BuildDSN implements engine.DSNBuilder: a SQLite database is a file path.
func (Engine) BuildDSN(f engine.DSNFields) (string, error) {
	if f.Host != "" || f.Port != 0 || f.User != "" || f.Password != "" || len(f.Params) > 0 {
		return "", qerr.New(qerr.Invalid, "sqlite takes only database, the path of the database file")
	}
	if strings.TrimSpace(f.Database) == "" {
		return "", qerr.New(qerr.Invalid, "database (the file path) is required")
	}
	return f.Database, nil
}

var (
	scheme = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*)://`)
	// driverNet matches the network part of a go-sql-driver string.
	driverNet = regexp.MustCompile(`@(?:tcp|unix)\(`)
	// userinfo matches user:password@ at the start of a string, which a file
	// path does not have (a path with an @ in a directory name is fine).
	userinfo = regexp.MustCompile(`^[^/\\@:]+:[^/\\@]*@`)
)

// foreign reports whether p is a connection string for another engine: a URL
// whose scheme is not sqlite or file, or one with credentials in front of a
// host.
func foreign(p string) bool {
	if m := scheme.FindStringSubmatch(p); m != nil {
		if s := strings.ToLower(m[1]); s != "sqlite" && s != "file" {
			return true
		}
	}
	return driverNet.MatchString(stripPrefix(p)) || userinfo.MatchString(stripPrefix(p))
}

// stripPrefix removes a leading sqlite: or file: (any case) and a following //.
func stripPrefix(p string) string {
	for _, prefix := range []string{"sqlite:", "file:"} {
		if len(p) >= len(prefix) && strings.EqualFold(p[:len(prefix)], prefix) {
			return strings.TrimPrefix(p[len(prefix):], "//")
		}
	}
	return p
}

// notFound is the error for a database file that is missing. The path is not
// shown when it has an @ or =: it is then probably a connection string for
// another engine, may hold a password, and the error reaches the agent.
func notFound(path string, err error) error {
	if strings.ContainsAny(path, "@=") {
		return qerr.New(qerr.ConnectionFailed, "database file not found (the path is not shown because it contains @ or =)").
			WithHint("Check the engine: a SQLite connection string is a file path")
	}
	return qerr.Wrap(qerr.ConnectionFailed, "database file not found: "+path, err)
}

// Path returns the absolute database path in dsn: a file path, optionally
// prefixed with sqlite:// or file:. Query strings and fragments are rejected
// so driver parameters cannot be injected.
func Path(dsn string) (string, error) {
	p := strings.TrimSpace(dsn)
	if foreign(p) {
		// Fixed text: the string may hold a password, and errors reach agents.
		return "", qerr.New(qerr.Invalid, "not a SQLite database path; this looks like a connection string for another engine").
			WithHint("Check the engine: a SQLite connection string is a file path, optionally prefixed with sqlite: or file:")
	}
	p = stripPrefix(p)
	if p == "" {
		return "", qerr.New(qerr.Invalid, "sqlite connection string must be a file path")
	}
	if strings.ContainsAny(p, "?#") {
		return "", qerr.New(qerr.Invalid, "sqlite path must not contain ? or #")
	}
	return filepath.Abs(p)
}

func (Engine) Inspect(dsn string) (engine.DSNInfo, error) {
	p, err := Path(dsn)
	if err != nil {
		return engine.DSNInfo{}, err
	}
	return engine.DSNInfo{Database: p, Redacted: p}, nil
}

func (Engine) Open(ctx context.Context, spec engine.ConnSpec) (engine.Conn, error) {
	if spec.TLS != nil {
		return nil, qerr.New(qerr.Invalid, "tls applies only to network databases")
	}
	path, err := Path(spec.DSN)
	if err != nil {
		return nil, err
	}
	readOnly := spec.Mode != engine.ModeRW
	q := "mode=rw&_busy_timeout=5000"
	if readOnly {
		q = "mode=ro&_busy_timeout=5000&_query_only=1"
	}
	if spec.FileRoot != "" {
		if err := within(spec.FileRoot, path); err != nil {
			return nil, err
		}
		return openRooted(ctx, spec, path, q, readOnly)
	}
	if _, err := os.Stat(path); err != nil {
		return nil, notFound(path, err)
	}
	db, err := sql.Open("sqlite", sqliteuri.File(path, q))
	if err != nil {
		return nil, qerr.Wrap(qerr.ConnectionFailed, "cannot open database", err)
	}
	size := max(spec.PoolSize, 1)
	db.SetMaxOpenConns(size)
	db.SetMaxIdleConns(size)
	db.SetConnMaxIdleTime(idleTime)
	c := &conn{db: db, readOnly: readOnly}
	if _, err := c.Ping(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return c, nil
}

// openRooted opens path, which lies lexically inside spec.FileRoot, through a
// VFS that reaches files only through the workspace directory held for this
// pool generation. Closing the connection releases the generation.
func openRooted(ctx context.Context, spec engine.ConnSpec, path, q string, readOnly bool) (engine.Conn, error) {
	g, err := rootvfs.Open(rootvfs.Config{Root: spec.FileRoot, Path: path, ReadOnly: readOnly})
	switch {
	case errors.Is(err, rootvfs.ErrNoDir):
		return nil, notFound(path, nil)
	case errors.Is(err, rootvfs.ErrNotPlainDir):
		return nil, outsideErr()
	case errors.Is(err, rootvfs.ErrUnsupported):
		return nil, unsupportedErr()
	case err != nil:
		return nil, qerr.New(qerr.ConnectionFailed, "cannot open database")
	}
	cn, err := g.Connector(g.DSN(q))
	if err != nil {
		g.Close()
		return nil, qerr.New(qerr.ConnectionFailed, "cannot open database")
	}
	db := sql.OpenDB(cn)
	size := max(spec.PoolSize, 1)
	db.SetMaxOpenConns(size)
	db.SetMaxIdleConns(size)
	db.SetConnMaxIdleTime(idleTime)
	c := &conn{db: db, readOnly: readOnly, path: path, gen: g}
	if err := c.connect(ctx); err != nil {
		c.Close()
		return nil, err
	}
	if _, err := c.Ping(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// connect opens the pool's first physical connection and returns it to the
// pool. Opening it apart from Ping's statement, which reads the database and
// may open its journal or WAL file, keeps a missing database apart from a
// sidecar SQLite cannot open.
func (c *conn) connect(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	mark := c.kindMark()
	sc, err := c.db.Conn(ctx)
	if err != nil {
		if e := c.refusal(err, true, mark); e != nil {
			return e
		}
		return qerr.Wrap(qerr.ConnectionFailed, "cannot read database: "+cleanMessage(err.Error()), err)
	}
	return sc.Close()
}

type conn struct {
	db       *sql.DB
	readOnly bool
	// path is the database path, for errors at pool growth. gen is the pool
	// generation's VFS and workspace directory; both are set only under a
	// FileRoot.
	path string
	gen  *rootvfs.Gen
}

// Close closes the pool, then the generation's VFS and workspace directory.
func (c *conn) Close() error {
	err := c.db.Close()
	if c.gen != nil {
		if gerr := c.gen.Close(); err == nil {
			err = gerr
		}
	}
	return err
}

func (c *conn) Ping(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var v string
	mark := c.kindMark()
	if err := c.db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&v); err != nil {
		if e := c.refusal(err, false, mark); e != nil {
			return "", e
		}
		return "", qerr.Wrap(qerr.ConnectionFailed, "cannot read database: "+cleanMessage(err.Error()), err)
	}
	return "SQLite " + v, nil
}

func readOnlyErr() *qerr.Error {
	return qerr.New(qerr.ReadOnly, "connection is read-only; only statements that read data are allowed").
		WithHint("Use a read-write connection to change data")
}

// Query runs one statement. SQLite has file side effects a read-only open does
// not cover (ATTACH, VACUUM INTO), so the engine classifies statements too.
func (c *conn) Query(ctx context.Context, q string, o engine.QueryOpts) (*engine.Result, error) {
	access, err := sqlx.Classify(q, sqlx.SQLite)
	if err != nil {
		return nil, err
	}
	if (c.readOnly || o.ReadOnly) && access != sqlx.Read {
		return nil, readOnlyErr()
	}
	return c.run(ctx, q, o)
}

func (c *conn) Explain(ctx context.Context, q string, o engine.QueryOpts) (*engine.Result, error) {
	// Classify rejects pragma assignments, which SQLite applies while
	// preparing the statement, even under EXPLAIN.
	if _, err := sqlx.Classify(q, sqlx.SQLite); err != nil {
		return nil, err
	}
	r, err := c.run(ctx, "EXPLAIN QUERY PLAN "+q, engine.QueryOpts{MaxRows: 500, Timeout: o.Timeout})
	if err != nil {
		return nil, err
	}
	out := &engine.Result{Columns: []engine.Column{{Name: "plan", Type: "text"}}, RowsAffected: -1, Duration: r.Duration}
	depth := map[string]int{"0": -1}
	for _, row := range r.Rows { // columns: id, parent, notused, detail
		d := depth[row[1].Text] + 1
		depth[row[0].Text] = d
		out.Rows = append(out.Rows, []engine.Value{{Text: strings.Repeat("  ", d) + row[3].Text}})
	}
	return out, nil
}

func (c *conn) acquire(ctx context.Context) (*sql.Conn, error) {
	actx, cancel := context.WithTimeout(ctx, slotWait)
	defer cancel()
	mark := c.kindMark()
	sc, err := c.db.Conn(actx)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, qerr.New(qerr.Busy, "all connections to this database are in use").WithHint("Retry shortly")
		}
		return nil, c.connectErr(ctx, mark, err)
	}
	// No ATTACH: an attached file would sidestep the read-only open.
	if _, err := msqlite.Limit(sc, sqlitelib.SQLITE_LIMIT_ATTACHED, 0); err != nil {
		sc.Close()
		return nil, err
	}
	return sc, nil
}

func (c *conn) run(ctx context.Context, q string, o engine.QueryOpts) (*engine.Result, error) {
	start := time.Now()
	mark := c.kindMark()
	if o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Timeout)
		defer cancel()
	}
	sc, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer sc.Close()
	var before int64
	if err := sc.QueryRowContext(ctx, "SELECT total_changes()").Scan(&before); err != nil {
		return nil, c.classify(ctx, mark, err)
	}
	rows, err := sc.QueryContext(ctx, q)
	if err != nil {
		return nil, c.classify(ctx, mark, err)
	}
	defer rows.Close()
	cts, err := rows.ColumnTypes()
	if err != nil {
		return nil, c.classify(ctx, mark, err)
	}
	res := &engine.Result{RowsAffected: -1}
	for _, ct := range cts {
		res.Columns = append(res.Columns, engine.Column{Name: ct.Name(), Type: strings.ToLower(ct.DatabaseTypeName())})
	}
	limit := o.MaxRows
	if limit <= 0 {
		limit = 100
	}
	vals := make([]any, len(cts))
	ptrs := make([]any, len(cts))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if len(res.Rows) == limit {
			res.Truncated = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, c.classify(ctx, mark, err)
		}
		row := make([]engine.Value, len(vals))
		for i, v := range vals {
			row[i] = toValue(v)
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, c.classify(ctx, mark, err)
	}
	rows.Close()
	if len(cts) == 0 {
		// changes() keeps the last INSERT/UPDATE/DELETE count through other
		// statements, so only trust it when this statement changed rows.
		var after int64
		if err := sc.QueryRowContext(ctx, "SELECT total_changes()").Scan(&after); err != nil {
			return nil, c.classify(ctx, mark, err)
		}
		res.RowsAffected = 0
		if after != before {
			if err := sc.QueryRowContext(ctx, "SELECT changes()").Scan(&res.RowsAffected); err != nil {
				return nil, c.classify(ctx, mark, err)
			}
		}
	}
	res.Duration = time.Since(start)
	return res, nil
}

func toValue(v any) engine.Value {
	switch x := v.(type) {
	case nil:
		return engine.Value{Null: true}
	case int64:
		return engine.Value{Text: strconv.FormatInt(x, 10)}
	case float64:
		return engine.Value{Text: strconv.FormatFloat(x, 'g', -1, 64)}
	case bool:
		return engine.Value{Text: strconv.FormatBool(x)}
	case string:
		return engine.Value{Text: x}
	case []byte:
		return engine.Value{Binary: true, Size: len(x)}
	case time.Time:
		return engine.Value{Text: x.Format(time.RFC3339Nano)}
	}
	return engine.Value{Text: fmt.Sprint(v)}
}

var (
	noColumn  = regexp.MustCompile(`no such column: ([^\s()]+)`)
	noTable   = regexp.MustCompile(`no such table: ([^\s()]+)`)
	msgPrefix = regexp.MustCompile(`^SQL logic error: `)
	msgCode   = regexp.MustCompile(` \(\d+\)$`)
)

func cleanMessage(m string) string {
	return msgCode.ReplaceAllString(msgPrefix.ReplaceAllString(m, ""), "")
}

func classify(ctx context.Context, err error) error {
	var qe *qerr.Error
	if errors.As(err, &qe) {
		return qe
	}
	timeout := qerr.Wrap(qerr.Timeout, "query exceeded the connection timeout", err).
		WithHint("Add WHERE/LIMIT or narrow the range")
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return timeout
	}
	var se *msqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case sqlitelib.SQLITE_READONLY:
			return readOnlyErr()
		case sqlitelib.SQLITE_INTERRUPT:
			return timeout
		}
	}
	msg := cleanMessage(err.Error())
	e := qerr.Wrap(qerr.QueryError, msg, err)
	if m := noColumn.FindStringSubmatch(msg); m != nil {
		e.UnknownColumn = m[1]
	}
	if m := noTable.FindStringSubmatch(msg); m != nil {
		e.UnknownTable = strings.TrimPrefix(m[1], "main.")
	}
	return e
}

// within rejects path unless it lies inside root.
func within(root, path string) error {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return outsideErr()
	}
	return nil
}

// outsideErr is the error for a database path, or a file SQLite uses for it,
// outside the workspace directory. It is the same whatever lies outside, so
// it names no path and carries no cause.
func outsideErr() error {
	return qerr.New(qerr.Invalid, "sqlite path is outside the allowed directory").
		WithHint("This server only opens SQLite files under its --sqlite-root")
}

// fileKindErr is the error for a database, journal, WAL or shared-memory
// file that is not a regular file with a single link. Like outsideErr, it
// names no path and carries no cause.
func fileKindErr() error {
	return qerr.New(qerr.Invalid, "sqlite path is not a regular file with a single link").
		WithHint("This server only opens regular SQLite files under its --sqlite-root")
}

// unsupportedErr is the error for a database under a FileRoot on a platform
// where qh does not serve SQLite files in server mode.
func unsupportedErr() error {
	return qerr.New(qerr.Invalid, "SQLite files are not supported in server mode on this platform")
}

// kindMark returns the generation's count of file-kind refusals. An
// operation reads it first, so that refusal can tell whether an SQLITE_PERM
// came from one.
func (c *conn) kindMark() uint64 {
	if c.gen == nil {
		return 0
	}
	return c.gen.FileKindRefusals()
}

// refusal returns the fixed error for an SQLite error with which the
// workspace-directory VFS refused a file, or nil. SQLITE_AUTH means a name
// outside the workspace directory; qh installs no authorizer, so nothing
// else returns it. SQLITE_PERM means a file of the wrong kind only when the
// VFS refused one since mark was read; otherwise it is a lock the operating
// system refused, which keeps its usual classification. (A refusal on
// another connection of the same generation in that window also counts.)
// On the connect path (connect), SQLITE_CANTOPEN means the database is
// missing. Connections without a FileRoot never get these errors.
func (c *conn) refusal(err error, connect bool, mark uint64) error {
	if c.gen == nil {
		return nil
	}
	var se *msqlite.Error
	if !errors.As(err, &se) {
		return nil
	}
	switch se.Code() & 0xff {
	case sqlitelib.SQLITE_AUTH:
		return outsideErr()
	case sqlitelib.SQLITE_PERM:
		if c.gen.FileKindRefusals() != mark {
			return fileKindErr()
		}
	case sqlitelib.SQLITE_CANTOPEN:
		if connect {
			return notFound(c.path, nil)
		}
	}
	return nil
}

// connectErr classifies an error from opening a physical connection, for
// an operation that read mark from kindMark first.
func (c *conn) connectErr(ctx context.Context, mark uint64, err error) error {
	if e := c.refusal(err, true, mark); e != nil {
		return e
	}
	return classify(ctx, err)
}

// classify classifies an error from a statement, for an operation that read
// mark from kindMark first.
func (c *conn) classify(ctx context.Context, mark uint64, err error) error {
	if e := c.refusal(err, false, mark); e != nil {
		return e
	}
	return classify(ctx, err)
}
