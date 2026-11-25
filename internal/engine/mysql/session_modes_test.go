package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/anderson-0/qh/internal/engine"
)

// sessionCheckImages are the servers the session check is evaluated on.
var sessionCheckImages = []string{"mysql:8.0", "mysql:8.4", "mariadb:10.6", "mariadb:10.11", "mariadb:11.4"}

// sessionServer describes one running server and a new session's settings.
type sessionServer struct {
	version  string
	flavor   flavor
	mode     string          // a new session's sql_mode
	charset  string          // a new session's character_set_client
	charsets map[string]bool // information_schema.CHARACTER_SETS
}

// sessionState is one sql_mode and client character set to put a session in.
type sessionState struct {
	name    string
	mode    string
	charset string
	// expect is what the test itself knows about the mode, independent of
	// supportedSession: modeRefused when it holds a refused name,
	// modeAccepted when it holds only accepted names.
	expect modeExpectation
}

type modeExpectation int

const (
	modeUnknown modeExpectation = iota
	modeAccepted
	modeRefused
)

// checkExpectation reports a state whose result contradicts what the test
// knows about its mode. A refused mode is never supported; an accepted mode
// is supported under an accepted client character set.
func checkExpectation(t *testing.T, s sessionState, o observedSession) {
	t.Helper()
	switch {
	case s.expect == modeRefused && o.supported():
		t.Errorf("%s: a mode with a refused name is supported (server reports sql_mode %q, character_set_client %q)", s, o.mode, o.charset)
	case s.expect == modeAccepted && slices.Contains(wantAcceptedCharsets, o.charset) && !o.supported():
		t.Errorf("%s: a mode of accepted names is refused (server reports sql_mode %q, character_set_client %q)", s, o.mode, o.charset)
	}
}

func (s sessionState) String() string {
	return fmt.Sprintf("%s (sql_mode %q, character_set_client %q)", s.name, s.mode, s.charset)
}

// observedSession is what the server reports for a session after a state is
// applied. The server normalizes what it is given (case, composites), so the
// Go rule is applied to these values, not to the state's own text.
type observedSession struct {
	mode, charset string
}

func (o observedSession) supported() bool { return supportedSession(o.mode, o.charset) }

// TestSessionCheckOnServers evaluates the generated session check and the
// setup statement that carries it on each server, and checks that a SET_VAR
// sql_mode hint does not change how its own statement is read.
//
// It changes no global state: every setting is session-level, on sessions
// that are closed after use instead of returned to the pool.
//
// Statement text. Every statement this test sends is ASCII, and every mode
// and character set name is sent as a prepared-statement parameter, never
// spliced into SQL. That matters while character_set_client is a multibyte
// set such as big5, gbk, sjis, cp932 or gb18030: in those sets a byte below
// 0x80 is a whole character unless it follows a lead byte of 0x81 or more,
// so ASCII text reads the same as under utf8mb4, while a non-ASCII byte
// could swallow the quote or backslash after it. Sending names as parameters
// also keeps them out of the lexer while the session itself runs under
// ANSI_QUOTES or NO_BACKSLASH_ESCAPES. Only character_set_client is changed,
// not SET NAMES, so results and error text still arrive as utf8mb4.
func TestSessionCheckOnServers(t *testing.T) {
	for _, image := range sessionCheckImages {
		t.Run(image, func(t *testing.T) {
			start := time.Now()
			dsn := startDB(t, image)
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			srv := inspectSessionServer(t, db)
			if (srv.flavor == flavorMySQL) != strings.HasPrefix(image, "mysql:") {
				t.Fatalf("%s reports version %q, detected as the wrong flavor", image, srv.version)
			}
			t.Logf("server %s: default sql_mode %q, character_set_client %q", srv.version, srv.mode, srv.charset)
			states := sessionStates(t, db, srv)
			t.Run("agreement", func(t *testing.T) { testSessionCheckAgreement(t, db, states) })
			t.Run("setup statement", func(t *testing.T) { testSessionSetupStatement(t, db, srv, states) })
			if srv.flavor == flavorMySQL {
				t.Run("set_var hint", func(t *testing.T) { testSetVarHint(t, db, dsn) })
			}
			t.Logf("%s took %s", image, time.Since(start).Round(time.Second))
		})
	}
}

// sessionConn returns a session that is closed, never pooled, when the test
// ends.
func sessionConn(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sc, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { discard(sc); sc.Close() })
	return sc
}

func inspectSessionServer(t *testing.T, db *sql.DB) sessionServer {
	t.Helper()
	ctx := context.Background()
	sc := sessionConn(t, db)
	var srv sessionServer
	if err := sc.QueryRowContext(ctx, probeSQL).Scan(&srv.version, &srv.mode, &srv.charset); err != nil {
		t.Fatal(err)
	}
	srv.flavor, _ = parseVersion(srv.version)
	if !supportedSession(srv.mode, srv.charset) {
		t.Fatalf("a new session on %s is not supported: sql_mode %q, character_set_client %q", srv.version, srv.mode, srv.charset)
	}
	rows, err := sc.QueryContext(ctx, "SELECT CHARACTER_SET_NAME FROM information_schema.CHARACTER_SETS")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	srv.charsets = map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		srv.charsets[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return srv
}

// expressionModes are the accepted modes that change how expressions are
// read or evaluated. The check must evaluate correctly under each of them.
// MYSQL323 and MYSQL40 set HIGH_NOT_PRECEDENCE on MariaDB; MySQL 8 removed
// them, and EMPTY_STRING_IS_NULL exists only on MariaDB.
func expressionModes(f flavor) []string {
	modes := []string{"HIGH_NOT_PRECEDENCE", "PIPES_AS_CONCAT", "IGNORE_SPACE"}
	if f == flavorMariaDB {
		modes = append(modes, "MYSQL40", "MYSQL323", "EMPTY_STRING_IS_NULL")
	}
	return modes
}

// refusedModes are the refused names the server accepts as sql_mode values.
// MySQL 8 removed DB2, MAXDB, MSSQL, ORACLE and POSTGRESQL.
func refusedModes(f flavor) []string {
	if f == flavorMariaDB {
		return refusedModeNames
	}
	return []string{"ANSI_QUOTES", "NO_BACKSLASH_ESCAPES", "ANSI"}
}

// setVariableError is a failed SET of one session variable.
type setVariableError struct {
	variable string
	err      error
}

func (e *setVariableError) Error() string { return "set " + e.variable + ": " + e.err.Error() }
func (e *setVariableError) Unwrap() error { return e.err }

// rejectedValue reports whether err is the server rejecting the value given
// to variable: error 1115 (unknown character set) for character_set_client,
// 1231 (wrong value) for sql_mode. Any other failure is not a rejection.
func rejectedValue(err error, variable string) bool {
	var se *setVariableError
	if !errors.As(err, &se) || se.variable != variable {
		return false
	}
	switch n := mysqlErrorNumber(err); variable {
	case "character_set_client":
		return n == 1115
	case "sql_mode":
		return n == 1231
	}
	return false
}

// applySessionState sets the state on sc and returns what the server reports.
func applySessionState(ctx context.Context, sc *sql.Conn, s sessionState) (observedSession, error) {
	if _, err := sc.ExecContext(ctx, "SET SESSION character_set_client = ?", s.charset); err != nil {
		return observedSession{}, &setVariableError{"character_set_client", err}
	}
	if _, err := sc.ExecContext(ctx, "SET SESSION sql_mode = ?", s.mode); err != nil {
		return observedSession{}, &setVariableError{"sql_mode", err}
	}
	var o observedSession
	if err := sc.QueryRowContext(ctx, "SELECT @@SESSION.sql_mode, @@SESSION.character_set_client").Scan(&o.mode, &o.charset); err != nil {
		return observedSession{}, fmt.Errorf("read back: %w", err)
	}
	return o, nil
}

// mysqlErrorNumber returns the server error number in err, or 0.
func mysqlErrorNumber(err error) uint16 {
	var me *gomysql.MySQLError
	if errors.As(err, &me) {
		return me.Number
	}
	return 0
}

// sessionStates returns every state the checks are evaluated in: the shared
// mode table and the expression-mode states, each under every client
// character set the server accepts. Entries the server rejects are logged
// and left out. A rejected expression-mode state, or a refused character
// set the server lists but does not accept for the client, fails the test.
func sessionStates(t *testing.T, db *sql.DB, srv sessionServer) []sessionState {
	t.Helper()
	ctx := context.Background()
	sc := sessionConn(t, db)

	var charsets, rejectedCharsets []string
	for _, cs := range sessionCharsetCases {
		_, err := applySessionState(ctx, sc, sessionState{name: "charset " + cs.charset, mode: srv.mode, charset: cs.charset})
		if err != nil {
			if !rejectedValue(err, "character_set_client") {
				t.Errorf("character set %q: %v", cs.charset, err)
				continue
			}
			rejectedCharsets = append(rejectedCharsets, fmt.Sprintf("%q (error %d)", cs.charset, mysqlErrorNumber(err)))
			if srv.charsets[cs.charset] {
				t.Errorf("%s lists character set %s but refuses it for the client: %v", srv.version, cs.charset, err)
			}
			continue
		}
		charsets = append(charsets, cs.charset)
	}
	for _, cs := range sessionCharsetCases {
		if !cs.ok && srv.charsets[cs.charset] && !slices.Contains(charsets, cs.charset) {
			t.Errorf("refused character set %s is supported by %s but was not evaluated", cs.charset, srv.version)
		}
	}
	for _, cs := range wantAcceptedCharsets {
		if !slices.Contains(charsets, cs) {
			t.Errorf("accepted character set %s was not evaluated on %s", cs, srv.version)
		}
	}
	t.Logf("client character sets evaluated: %s", strings.Join(charsets, ", "))
	t.Logf("client character sets the server rejects: %s", strings.Join(rejectedCharsets, ", "))

	modes := []sessionState{{name: "new session default", mode: srv.mode}}
	var rejectedModes, rewrittenModes, acceptedAlone []string
	for _, tc := range sessionModeCases {
		o, err := applySessionState(ctx, sc, sessionState{name: tc.name, mode: tc.mode, charset: srv.charset})
		if err != nil {
			if !rejectedValue(err, "sql_mode") {
				t.Errorf("%s %q: %v", tc.name, tc.mode, err)
				continue
			}
			rejectedModes = append(rejectedModes, fmt.Sprintf("%s %q (error %d)", tc.name, tc.mode, mysqlErrorNumber(err)))
			continue
		}
		if tc.ok && slices.Contains(wantAcceptedModes, tc.mode) {
			acceptedAlone = append(acceptedAlone, tc.mode)
		}
		if o.mode != tc.mode {
			rewrittenModes = append(rewrittenModes, fmt.Sprintf("%s %q reads back as %q", tc.name, tc.mode, o.mode))
		}
		modes = append(modes, sessionState{name: tc.name, mode: tc.mode})
	}
	t.Logf("mode table entries the server rejects (%d of %d):\n\t%s", len(rejectedModes), len(sessionModeCases), strings.Join(rejectedModes, "\n\t"))
	t.Logf("mode table entries the server rewrites (%d):\n\t%s", len(rewrittenModes), strings.Join(rewrittenModes, "\n\t"))

	exprs := expressionModes(srv.flavor)
	var required []sessionState
	add := func(name, mode string, expect modeExpectation) {
		required = append(required, sessionState{name: name, mode: mode, expect: expect})
	}
	// Every name this server accepts on its own, in one list: the longest
	// supported mode the server can report.
	t.Logf("accepted names this server takes on their own (%d of %d): %s", len(acceptedAlone), len(wantAcceptedModes), strings.Join(acceptedAlone, ","))
	if len(acceptedAlone) == 0 {
		t.Errorf("%s accepts none of the accepted names on its own", srv.version)
	} else {
		add("every accepted name this server takes", strings.Join(acceptedAlone, ","), modeAccepted)
	}
	add("all expression modes", strings.Join(exprs, ","), modeAccepted)
	for _, e := range exprs {
		add("expression mode "+e, e, modeAccepted)
	}
	for _, r := range refusedModes(srv.flavor) {
		add("all expression modes with "+r, strings.Join(exprs, ",")+","+r, modeRefused)
		for _, e := range exprs {
			add("expression mode "+e+" with "+r, e+","+r, modeRefused)
			add(r+" with expression mode "+e, r+","+e, modeRefused)
		}
	}
	for _, s := range required {
		s.charset = srv.charset
		o, err := applySessionState(ctx, sc, s)
		if err != nil {
			t.Errorf("%s rejects %s: %v", srv.version, s, err)
			continue
		}
		checkExpectation(t, s, o)
		if s.expect == modeAccepted && !o.supported() {
			t.Errorf("%s: not supported (server reports sql_mode %q, character_set_client %q)", s, o.mode, o.charset)
		}
	}
	modes = append(modes, required...)

	var states []sessionState
	for _, cs := range charsets {
		for _, m := range modes {
			states = append(states, sessionState{name: m.name, mode: m.mode, charset: cs, expect: m.expect})
		}
	}
	return states
}

// testSessionCheckAgreement evaluates the generated check in every state and
// compares it with supportedSession on the values the server reports.
func testSessionCheckAgreement(t *testing.T, db *sql.DB, states []sessionState) {
	ctx := context.Background()
	sc := sessionConn(t, db)
	check := "SELECT " + sessionCheckSQL()
	var accepted, refused, nulls int
	for _, s := range states {
		o, err := applySessionState(ctx, sc, s)
		if err != nil {
			t.Errorf("%s: %v", s, err)
			continue
		}
		var v sql.NullInt64
		if err := sc.QueryRowContext(ctx, check).Scan(&v); err != nil {
			t.Errorf("%s: the check failed with error %d: %v (server reports sql_mode %q, character_set_client %q)",
				s, mysqlErrorNumber(err), err, o.mode, o.charset)
			continue
		}
		checkExpectation(t, s, o)
		want := o.supported()
		switch {
		case want && !(v.Valid && v.Int64 == 1):
			t.Errorf("%s: the check = %v; supportedSession(%q, %q) = true", s, v, o.mode, o.charset)
		case !want && v.Valid && v.Int64 != 0:
			t.Errorf("%s: a refused session evaluates as %v; supportedSession(%q, %q) = false", s, v, o.mode, o.charset)
		}
		if want {
			accepted++
		} else {
			refused++
		}
		if !v.Valid {
			nulls++
		}
	}
	t.Logf("evaluated %d states: %d supported, %d refused (%d evaluated to NULL)", len(states), accepted, refused, nulls)
	if accepted == 0 || refused == 0 {
		t.Errorf("states cover only one outcome: %d supported, %d refused", accepted, refused)
	}
}

// checkedSetupSQL returns the setup statement a call sends, with the session
// check in its time_zone assignment.
func checkedSetupSQL(t *testing.T, c *conn, rows int, timeout time.Duration, readOnly bool) string {
	t.Helper()
	s := c.setupSQL(rows, timeout, readOnly)
	if strings.Contains(s, checkedTimeZone()) {
		return s
	}
	const plain = "time_zone = '+00:00'"
	if strings.Count(s, plain) != 1 {
		t.Fatalf("setup statement has no single %s: %s", plain, s)
	}
	return strings.Replace(s, plain, checkedTimeZone(), 1)
}

// setupVars are the session variables the setup statement assigns, in the
// order sessionVarsSQL reads them.
type setupVars [5]string

func sessionVarsSQL(c *conn) string {
	timeout := "max_execution_time"
	if c.flavor == flavorMariaDB {
		timeout = "max_statement_time"
	}
	return "SELECT @@SESSION.sql_select_limit, @@SESSION." + timeout + ", @@SESSION.time_zone, @@SESSION.autocommit, @@SESSION." + c.readOnlyVar()
}

// previousSQL puts every variable the setup statement assigns at a value the
// setup statement does not use, so any change is visible.
func previousSQL(c *conn) string {
	timeout := "max_execution_time = 1234"
	if c.flavor == flavorMariaDB {
		timeout = "max_statement_time = 1.234"
	}
	return "SET SESSION sql_select_limit = 7, " + timeout + ", time_zone = '+05:00', autocommit = 0, " + c.readOnlyVar() + " = 0"
}

func readSetupVars(ctx context.Context, sc *sql.Conn, c *conn) (setupVars, error) {
	var v setupVars
	if err := sc.QueryRowContext(ctx, sessionVarsSQL(c)).Scan(&v[0], &v[1], &v[2], &v[3], &v[4]); err != nil {
		return v, err
	}
	// The timeout is compared as a number: MariaDB's max_statement_time is a
	// double, and its text form is the server's choice.
	f, err := strconv.ParseFloat(v[1], 64)
	if err != nil {
		return v, fmt.Errorf("timeout %q: %w", v[1], err)
	}
	v[1] = strconv.FormatFloat(f, 'f', -1, 64)
	return v, nil
}

// testSessionSetupStatement runs the whole setup statement, read-only and
// read-write, in every state. On a refused session it must fail with error
// 1231 for time_zone and change no variable. On a supported session it must
// succeed and set every variable. The same statement without the check
// succeeds in every state, so error 1231 comes from the check alone.
func testSessionSetupStatement(t *testing.T, db *sql.DB, srv sessionServer, states []sessionState) {
	ctx := context.Background()
	sc := sessionConn(t, db)
	c := &conn{flavor: srv.flavor, mariaDB111: atLeast(srv.version, 11, 1)}
	const rows = 101
	const timeout = 30 * time.Second
	// In readSetupVars' numeric form: milliseconds on MySQL, seconds on
	// MariaDB.
	wantTimeout := strconv.FormatFloat(float64(timeout.Milliseconds()), 'f', -1, 64)
	if c.flavor == flavorMariaDB {
		wantTimeout = strconv.FormatFloat(timeout.Seconds(), 'f', -1, 64)
	}
	var refusedRuns, acceptedRuns int
	for _, readOnly := range []bool{true, false} {
		setup := checkedSetupSQL(t, c, rows, timeout, readOnly)
		// The same statement without the check, built from the checked one so
		// it stays right once setupSQL carries the check itself.
		if n := strings.Count(setup, checkedTimeZone()); n != 1 {
			t.Fatalf("setup statement holds the check %d times: %s", n, setup)
		}
		plain := strings.Replace(setup, checkedTimeZone(), "time_zone = '+00:00'", 1)
		if readOnly {
			t.Logf("read-only setup statement: %s", setup)
		}
		for _, s := range states {
			label := fmt.Sprintf("%s, read-only %v", s, readOnly)
			o, err := applySessionState(ctx, sc, s)
			if err != nil {
				t.Errorf("%s: %v", label, err)
				continue
			}
			if _, err := sc.ExecContext(ctx, previousSQL(c)); err != nil {
				t.Errorf("%s: set previous values: %v", label, err)
				continue
			}
			before, err := readSetupVars(ctx, sc, c)
			if err != nil {
				t.Errorf("%s: read previous values: %v", label, err)
				continue
			}
			if before[0] != "7" || before[1] == wantTimeout || before[2] != "+05:00" || before[3] != "0" || before[4] != "0" {
				t.Errorf("%s: previous values not in place: %v", label, before)
				continue
			}
			serr := func() error { _, err := sc.ExecContext(ctx, setup); return err }()
			after, err := readSetupVars(ctx, sc, c)
			if err != nil {
				t.Errorf("%s: read values after setup: %v", label, err)
				continue
			}
			checkExpectation(t, s, o)
			if o.supported() {
				acceptedRuns++
				if serr != nil {
					t.Errorf("%s: setup failed with error %d on a supported session: %v", label, mysqlErrorNumber(serr), serr)
					continue
				}
				// A read-write setup leaves autocommit and the read-only
				// variable alone.
				want := setupVars{fmt.Sprint(rows), wantTimeout, "+00:00", before[3], "0"}
				if readOnly {
					want[3], want[4] = "1", "1"
				}
				if after != want {
					t.Errorf("%s: after setup %v; want %v (before %v)", label, after, want, before)
				}
				continue
			}
			refusedRuns++
			var me *gomysql.MySQLError
			switch {
			case serr == nil:
				t.Errorf("%s: setup succeeded on a refused session (server reports sql_mode %q, character_set_client %q)", label, o.mode, o.charset)
			case !errors.As(serr, &me) || me.Number != 1231 || !strings.Contains(me.Message, "time_zone"):
				t.Errorf("%s: setup failed with error %d, want 1231 for time_zone: %v", label, mysqlErrorNumber(serr), serr)
			}
			if after != before {
				t.Errorf("%s: a refused setup changed session variables: before %v, after %v", label, before, after)
			}
			// The statement without the check succeeds in the same state.
			if _, err := sc.ExecContext(ctx, plain); err != nil {
				t.Errorf("%s: setup without the check failed with error %d: %v", label, mysqlErrorNumber(err), err)
			}
		}
	}
	t.Logf("setup statement: %d runs on supported sessions, %d on refused sessions", acceptedRuns, refusedRuns)
	if acceptedRuns == 0 || refusedRuns == 0 {
		t.Errorf("runs cover only one outcome: %d supported, %d refused", acceptedRuns, refusedRuns)
	}
}

// setVarStatement would assign @qh_x and return no rows if its own SET_VAR
// hint changed how it is read: without backslash escapes the string ends at
// a\ and INTO @qh_x follows it. Read with MySQL's default rules, it is one
// string literal and returns one row.
const (
	setVarStatement = `SELECT /*+ SET_VAR(sql_mode='NO_BACKSLASH_ESCAPES') */ 'a\' INTO @qh_x -- ' AS v`
	setVarLiteral   = `a' INTO @qh_x -- `
)

// testSetVarHint checks that a SET_VAR sql_mode hint does not change how its
// own statement is read on MySQL.
func testSetVarHint(t *testing.T, db *sql.DB, dsn string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	sc := sessionConn(t, db)
	var mode, charset string
	if err := sc.QueryRowContext(ctx, "SELECT @@SESSION.sql_mode, @@SESSION.character_set_client").Scan(&mode, &charset); err != nil {
		t.Fatal(err)
	}
	if !supportedSession(mode, charset) {
		t.Fatalf("session is not supported: sql_mode %q, character_set_client %q", mode, charset)
	}
	var v string
	if err := sc.QueryRowContext(ctx, `SELECT /*+ SET_VAR(sql_mode='ANSI_QUOTES') */ "qh" AS v`).Scan(&v); err != nil || v != "qh" {
		t.Errorf(`ANSI_QUOTES hint: v = %q, err = %v; want the string "qh"`, v, err)
	}
	// The hint is in force while each statement runs, so the checks below
	// show that it does not change how the statement is read.
	for _, mode := range []string{"ANSI_QUOTES", "NO_BACKSLASH_ESCAPES"} {
		var hinted string
		err := sc.QueryRowContext(ctx, "SELECT /*+ SET_VAR(sql_mode='"+mode+"') */ @@SESSION.sql_mode").Scan(&hinted)
		if err != nil || hinted != mode {
			t.Errorf("sql_mode under a %s hint = %q, err = %v; want %s", mode, hinted, err, mode)
		}
	}

	t.Run("engine query", func(t *testing.T) {
		ro, _ := specs(dsn)
		ro.PoolSize = 1
		c := openConn(t, ro)
		r, err := c.Query(ctx, setVarStatement, engine.QueryOpts{MaxRows: 10, Timeout: 10 * time.Second})
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		if len(r.Columns) != 1 || r.Columns[0].Name != "v" || len(r.Rows) != 1 || len(r.Rows[0]) != 1 ||
			r.Rows[0][0].Null || r.Rows[0][0].Text != setVarLiteral {
			t.Fatalf("Query = columns %+v, rows %+v; want one row, column v, %q", r.Columns, r.Rows, setVarLiteral)
		}
	})

	t.Run("one session", func(t *testing.T) {
		sc := sessionConn(t, db)
		rows, err := sc.QueryContext(ctx, setVarStatement)
		if err != nil {
			t.Fatalf("statement: %v", err)
		}
		var got []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		if len(got) != 1 || got[0] != setVarLiteral {
			t.Errorf("statement returned %q; want one row %q", got, setVarLiteral)
		}
		// The hint was applied without a warning, such as one for an
		// ignored or unknown hint.
		warnings, err := sc.QueryContext(ctx, "SHOW WARNINGS")
		if err != nil {
			t.Fatal(err)
		}
		for warnings.Next() {
			var level, message string
			var code int
			if err := warnings.Scan(&level, &code, &message); err != nil {
				t.Fatal(err)
			}
			t.Errorf("statement raised %s %d: %s", level, code, message)
		}
		if err := warnings.Err(); err != nil {
			t.Fatal(err)
		}
		warnings.Close()
		var x sql.NullString
		if err := sc.QueryRowContext(ctx, "SELECT @qh_x").Scan(&x); err != nil {
			t.Fatal(err)
		}
		if x.Valid {
			t.Fatalf("@qh_x = %q; want NULL", x.String)
		}
	})
}
