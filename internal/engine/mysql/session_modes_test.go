package mysql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"

	"github.com/anderson-0/qh/internal/catalog"
	"github.com/anderson-0/qh/internal/core"
	"github.com/anderson-0/qh/internal/engine"
	"github.com/anderson-0/qh/internal/pool"
	"github.com/anderson-0/qh/internal/qerr"
	"github.com/anderson-0/qh/internal/secret"
	"github.com/anderson-0/qh/internal/store"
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
// sql_mode hint does not change how its own statement is read. Its "engine"
// subtests then run qh's engine on sessions refused or accepted by the check
// (see testSessionRefusal).
//
// The bare-SQL subtests change no global state: every setting is
// session-level, on sessions that are closed after use instead of returned
// to the pool. The engine subtests that change global state restore it.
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
			t.Run("engine", func(t *testing.T) { testSessionRefusal(t, image, dsn, srv) })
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

// The tests below run qh's engine, not bare SQL, on sessions whose SQL mode
// or client character set comes from each place a server can take it: the
// connection string, the server default and init_connect. They run as
// subtests of TestSessionCheckOnServers so that each image starts one
// container (plus one with a refused server default).
//
// Open and Ping refuse such sessions, so the per-call check is reached
// through openProbed, which builds the conn without judging its probe.
//
// Subtests that change global state (init_connect, the general log) run in
// sequence and restore the previous value when they end.

// initUser is the fixture account init_connect applies to. It has no admin
// privilege, so the server runs init_connect when it logs in.
const (
	initUser     = "qh_init"
	initPassword = "init-fixture-pw-7731"
)

// callOpts are the limits every engine call in these tests uses.
var callOpts = engine.QueryOpts{MaxRows: 10, Timeout: 10 * time.Second}

// refusalFixture is one running server and what the engine-level tests use
// on it.
type refusalFixture struct {
	image    string
	engine   string // the engine name core uses: mysql or mariadb
	dsn      string // the container's application user
	password string // dsn's password, which no error may show
	srv      sessionServer
	// observer runs the test's own SQL: the canary row, global settings, the
	// general log and status counters. It is root on the main container.
	observer *sql.DB
	initDSN  string // initUser's connection string
	svc      *core.Service
	names    int // connections created in svc
}

func newRefusalFixture(t *testing.T, image, dsn string, srv sessionServer) *refusalFixture {
	t.Helper()
	cfg, err := gomysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("parse the container's connection string")
	}
	f := &refusalFixture{image: image, engine: "mysql", dsn: dsn, password: cfg.Passwd, srv: srv}
	if srv.flavor == flavorMariaDB {
		f.engine = "mariadb"
	}
	// The images give root the application user's password.
	root := cfg.Clone()
	root.User = "root"
	f.observer = openObserver(t, root.FormatDSN())
	ctx := context.Background()
	for _, s := range []string{
		"CREATE USER '" + initUser + "'@'%' IDENTIFIED BY '" + initPassword + "'",
		"GRANT ALL PRIVILEGES ON qh.* TO '" + initUser + "'@'%'",
	} {
		if _, err := f.observer.ExecContext(ctx, s); err != nil {
			t.Fatalf("create the init_connect user: %v", err)
		}
	}
	init := cfg.Clone()
	init.User, init.Passwd = initUser, initPassword
	f.initDSN = init.FormatDSN()
	createCanary(t, f.observer)
	f.svc = newService(t)
	return f
}

// openObserver opens a pool for the test's own SQL.
func openObserver(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("observer: %v", err)
	}
	return db
}

// createCanary creates qh.qh_canary with one row. A write that runs changes
// its value.
func createCanary(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, s := range []string{
		"CREATE TABLE qh.qh_canary (id INT PRIMARY KEY, v INT NOT NULL)",
		"INSERT INTO qh.qh_canary VALUES (1, 0)",
	} {
		if _, err := db.ExecContext(context.Background(), s); err != nil {
			t.Fatalf("canary: %v", err)
		}
	}
}

func canaryValue(t *testing.T, db *sql.DB) int {
	t.Helper()
	var v int
	if err := db.QueryRowContext(context.Background(), "SELECT v FROM qh.qh_canary WHERE id = 1").Scan(&v); err != nil {
		t.Fatalf("read the canary: %v", err)
	}
	return v
}

// withParams adds parameters to a go-sql-driver connection string.
func withParams(dsn string, params ...string) string {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + strings.Join(params, "&")
}

// urlDSN returns dsn as a mysql:// URL with the given query.
func urlDSN(t *testing.T, dsn, query string) string {
	t.Helper()
	cfg, err := gomysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("parse the container's connection string")
	}
	u := url.URL{Scheme: "mysql", User: url.UserPassword(cfg.User, cfg.Passwd), Host: cfg.Addr, Path: "/" + cfg.DBName, RawQuery: query}
	return u.String()
}

// modeParam is the connection string parameter that sets sql_mode.
func modeParam(mode string) string {
	return "sql_mode=" + url.QueryEscape("'"+mode+"'")
}

// sessionSpec returns a connection spec for dsn.
func sessionSpec(dsn string, mode engine.Mode, poolSize int) engine.ConnSpec {
	return engine.ConnSpec{ID: "session-check", Version: 1, Engine: "mysql", DSN: dsn, Mode: mode, PoolSize: poolSize}
}

// openProbedConn opens a conn without judging its session and closes it
// when the test ends.
func openProbedConn(t *testing.T, s engine.ConnSpec) (*conn, probeResult) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, p, err := openProbed(ctx, s)
	if err != nil {
		t.Fatalf("openProbed: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c, p
}

// refusalMismatch describes how err differs from the session refusal, or
// returns "" when it is exactly the refusal.
func refusalMismatch(err error) string {
	var e *qerr.Error
	switch {
	case err == nil:
		return "no error"
	case !errors.As(err, &e):
		return fmt.Sprintf("error %q is not classified", err)
	case errors.Unwrap(err) != nil:
		return fmt.Sprintf("error %q has a cause", err)
	case e.UnknownColumn != "" || e.UnknownTable != "":
		return fmt.Sprintf("error %q names an unknown column or table", err)
	case e.Category != qerr.ConnectionFailed || e.Message != refusalMessage || e.Hint != refusalHint:
		return fmt.Sprintf("error %q is not the session refusal", err)
	case err.Error() != "error[connection_failed]: "+refusalMessage+". "+refusalHint:
		return fmt.Sprintf("error text %q is not the session refusal", err)
	}
	return ""
}

// newMarker returns a unique comment text for one call's SQL.
func newMarker(t *testing.T) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return "qh_mark_" + hex.EncodeToString(b[:])
}

// sessionCall is one Query or Explain call.
type sessionCall struct {
	name    string
	sql     string
	explain bool
}

const canaryUpdate = "UPDATE qh_canary SET v = v + 1 WHERE id = 1"

// sessionCalls are the calls a conn can make: a read and its Explain, and on
// a read-write conn also a write and its Explain. On MySQL a read-write
// Query runs on the cancellable write path, and the Explain of a write on
// the plain read-write path.
func sessionCalls(readOnly bool) []sessionCall {
	calls := []sessionCall{
		{name: "query", sql: "SELECT id, email FROM users ORDER BY id"},
		{name: "explain", sql: "SELECT id FROM users WHERE id = 1", explain: true},
	}
	if !readOnly {
		calls = append(calls,
			sessionCall{name: "query write", sql: canaryUpdate},
			sessionCall{name: "explain write", sql: canaryUpdate, explain: true})
	}
	return calls
}

func (sc sessionCall) run(c engine.Conn, marker string) (*engine.Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	q := sc.sql + " /* " + marker + " */"
	if sc.explain {
		return c.Explain(ctx, q, callOpts)
	}
	return c.Query(ctx, q, callOpts)
}

// requireRefusedProbe fails the test when the probe shows a session qh
// supports: the source under test did not take effect.
func requireRefusedProbe(t *testing.T, p probeResult) {
	t.Helper()
	if supportedSession(p.mode, p.charset) {
		t.Fatalf("the session is supported (sql_mode %q, character_set_client %q); the source did not take effect", p.mode, p.charset)
	}
}

// refuseCalls makes every call on c and requires the session refusal from
// each. It returns the markers the calls carried. The canary must not change.
func refuseCalls(t *testing.T, c *conn, observer *sql.DB) []string {
	t.Helper()
	before := canaryValue(t, observer)
	var markers []string
	for _, call := range sessionCalls(c.readOnly) {
		marker := newMarker(t)
		markers = append(markers, marker)
		r, err := call.run(c, marker)
		if m := refusalMismatch(err); m != "" {
			t.Errorf("%s (read-only %v): %s (result %v)", call.name, c.readOnly, m, r != nil)
		}
	}
	if after := canaryValue(t, observer); after != before {
		t.Errorf("a refused call changed the canary from %d to %d", before, after)
	}
	if st := c.db.Stats(); st.InUse != 0 {
		t.Errorf("a refused call left %d sessions in use", st.InUse)
	}
	return markers
}

// checkRefusedSource requires the refusal from Open, from qh's connection
// test and from every call on a conn whose session dsn makes unsupported.
func (f *refusalFixture) checkRefusedSource(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
		c, err := Engine{}.Open(ctx, sessionSpec(dsn, mode, 2))
		if err == nil {
			c.Close()
		}
		if m := refusalMismatch(err); m != "" {
			t.Errorf("Open (%s): %s", mode, m)
		}
	}
	f.checkConnTest(t, dsn)
	for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
		c, p := openProbedConn(t, sessionSpec(dsn, mode, 2))
		requireRefusedProbe(t, p)
		refuseCalls(t, c, f.observer)
	}
}

// newService returns a core service on a private store, as the CLI uses.
func newService(t *testing.T) *core.Service {
	t.Helper()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "qh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	key := make([]byte, secret.KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	keys, err := secret.NewKeyring(key)
	if err != nil {
		t.Fatal(err)
	}
	pools := pool.New(core.OpenConn, pool.Options{})
	t.Cleanup(pools.Close)
	return core.New(st, keys, pools, catalog.New(10*time.Minute))
}

// checkConnTest requires the refusal from qh's connection checks: adding a
// connection (which tests it first) and testing a saved connection.
func (f *refusalFixture) checkConnTest(t *testing.T, dsn string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	svc := f.svc
	f.names++
	name := fmt.Sprintf("session-check-%d", f.names)
	in := core.ConnInput{Name: name, Engine: f.engine, DSN: dsn}
	if _, _, err := svc.CreateConnection(ctx, store.DefaultWorkspace, in, true); err == nil {
		t.Error("adding the connection succeeded")
	} else if m := refusalMismatch(err); m != "" {
		t.Errorf("adding the connection: %s", m)
	}
	if _, _, err := svc.CreateConnection(ctx, store.DefaultWorkspace, in, false); err != nil {
		t.Fatalf("save the connection without a test: %v", err)
	}
	_, err := svc.TestConnection(ctx, store.DefaultWorkspace, name)
	if m := refusalMismatch(err); m != "" {
		t.Errorf("testing the connection: %s", m)
	}
	if err != nil && strings.Contains(err.Error(), f.password) {
		t.Error("the connection test error shows the password")
	}
}

// initConnectSQL is the init_connect statement that puts initUser's sessions
// in mode. Other accounts keep their mode.
func initConnectSQL(mode string) string {
	return "SET SESSION sql_mode = IF(SUBSTRING_INDEX(CURRENT_USER(), '@', 1) = '" + initUser + "', '" + mode + "', @@SESSION.sql_mode)"
}

// sqlRunner runs statements: a *sql.DB or one *sql.Conn.
type sqlRunner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// setInitConnect sets the global init_connect through admin so that
// initUser's new sessions run in mode. The previous value is restored when t
// ends; the restore is registered first, so it runs even if the change fails
// part-way.
func setInitConnect(t *testing.T, admin sqlRunner, mode string) {
	t.Helper()
	ctx := context.Background()
	var previous string
	if err := admin.QueryRowContext(ctx, "SELECT @@GLOBAL.init_connect").Scan(&previous); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), "SET GLOBAL init_connect = ?", previous); err != nil {
			t.Errorf("restore init_connect: %v", err)
		}
	})
	if _, err := admin.ExecContext(ctx, "SET GLOBAL init_connect = ?", initConnectSQL(mode)); err != nil {
		t.Fatalf("set init_connect: %v", err)
	}
}

// testRefusalSources sets each refused mode the server supports through each
// source and requires the refusal from Open, the connection test and every
// call.
func testRefusalSources(t *testing.T, f *refusalFixture) {
	modes := refusedModes(f.srv.flavor)
	t.Run("native DSN", func(t *testing.T) {
		for _, m := range modes {
			t.Run(m, func(t *testing.T) { f.checkRefusedSource(t, withParams(f.dsn, modeParam(m))) })
		}
	})
	t.Run("URL DSN", func(t *testing.T) {
		for _, m := range modes {
			t.Run(m, func(t *testing.T) { f.checkRefusedSource(t, urlDSN(t, f.dsn, modeParam(m))) })
		}
	})
	t.Run("init_connect", func(t *testing.T) {
		for _, m := range modes {
			t.Run(m, func(t *testing.T) {
				setInitConnect(t, f.observer, m)
				f.checkRefusedSource(t, f.initDSN)
			})
		}
		// Accounts other than initUser keep a supported session.
		setInitConnect(t, f.observer, "ANSI_QUOTES")
		if _, p := openProbedConn(t, sessionSpec(f.dsn, engine.ModeRO, 1)); !supportedSession(p.mode, p.charset) {
			t.Errorf("the application user's session is refused: sql_mode %q", p.mode)
		}
	})
	t.Run("server default", func(t *testing.T) { testRefusedServerDefault(t, f) })
}

// testRefusedServerDefault starts a second container whose server default
// sql_mode is refused. Every source of a session without a sql_mode of its
// own is refused, and a supported sql_mode in the connection string is the
// remedy: it opens and runs every call normally. The other refused modes are
// then made the server default in turn with SET GLOBAL, and ANSI_QUOTES is
// restored when the test ends.
func testRefusedServerDefault(t *testing.T, f *refusalFixture) {
	start := time.Now()
	dsn := startDB(t, f.image, testcontainers.WithCmdArgs("--sql-mode=ANSI_QUOTES"))
	t.Logf("container with a refused default started in %s", time.Since(start).Round(time.Second))
	observer := openObserver(t, dsn)
	var global string
	if err := observer.QueryRowContext(context.Background(), "SELECT @@GLOBAL.sql_mode").Scan(&global); err != nil {
		t.Fatal(err)
	}
	if global != "ANSI_QUOTES" {
		t.Fatalf("server default sql_mode = %q; want ANSI_QUOTES", global)
	}
	createCanary(t, observer)
	d := &refusalFixture{image: f.image, engine: f.engine, dsn: dsn, password: f.password, srv: f.srv, observer: observer, svc: newService(t)}
	t.Run("native DSN", func(t *testing.T) { d.checkRefusedSource(t, dsn) })
	t.Run("URL DSN", func(t *testing.T) { d.checkRefusedSource(t, urlDSN(t, dsn, "")) })
	t.Run("supported mode in the DSN", func(t *testing.T) {
		checkAcceptedSession(t, observer, withParams(dsn, modeParam(f.srv.mode)), f.srv.mode)
	})
	cfg, err := gomysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("parse the container's connection string")
	}
	root := cfg.Clone()
	root.User = "root"
	admin := openObserver(t, root.FormatDSN())
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), "SET GLOBAL sql_mode = 'ANSI_QUOTES'"); err != nil {
			t.Errorf("restore the server default: %v", err)
		}
	})
	for _, m := range refusedModes(f.srv.flavor) {
		if m == "ANSI_QUOTES" {
			continue
		}
		t.Run("global "+m, func(t *testing.T) {
			if _, err := admin.ExecContext(context.Background(), "SET GLOBAL sql_mode = ?", m); err != nil {
				t.Fatalf("set the server default: %v", err)
			}
			d.checkRefusedSource(t, dsn)
		})
	}
}

// checkAcceptedSession opens dsn with Engine.Open, read-only and read-write,
// and runs a read, a write and an Explain of each. The session must report
// wantMode, unless it is "-", which only requires a supported mode that
// lists each name in names.
func checkAcceptedSession(t *testing.T, observer *sql.DB, dsn, wantMode string, names ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ro := openConn(t, sessionSpec(dsn, engine.ModeRO, 1))
	rw := openConn(t, sessionSpec(dsn, engine.ModeRW, 1))
	if v, err := ro.Ping(ctx); err != nil || v == "" {
		t.Fatalf("Ping = %q, %v", v, err)
	}
	r, err := ro.Query(ctx, "SELECT @@SESSION.sql_mode AS m, @@SESSION.character_set_client AS cs", callOpts)
	if err != nil || len(r.Rows) != 1 {
		t.Fatalf("read the session's mode: %v", err)
	}
	mode, charset := r.Rows[0][0].Text, r.Rows[0][1].Text
	if !supportedSession(mode, charset) {
		t.Fatalf("the call ran on an unsupported session: sql_mode %q, character_set_client %q", mode, charset)
	}
	if wantMode != "-" && mode != wantMode {
		t.Errorf("sql_mode = %q; want %q", mode, wantMode)
	}
	for _, n := range names {
		if !slices.Contains(strings.Split(mode, ","), n) {
			t.Errorf("sql_mode %q does not list %s", mode, n)
		}
	}
	r, err = ro.Query(ctx, "SELECT id, email FROM users ORDER BY id", callOpts)
	if err != nil || len(r.Rows) != 3 || r.Rows[0][1].Text != "alice@example.com" {
		rows := 0
		if r != nil {
			rows = len(r.Rows)
		}
		t.Errorf("read: %d rows, %v; want 3 rows starting with alice@example.com", rows, err)
	}
	for _, c := range []engine.Conn{ro, rw} {
		if r, err := c.Explain(ctx, "SELECT id FROM users WHERE id = 1", callOpts); err != nil || len(r.Rows) == 0 {
			t.Errorf("Explain of a read: %v", err)
		}
	}
	before := canaryValue(t, observer)
	if r, err := rw.Explain(ctx, canaryUpdate, callOpts); err != nil || len(r.Rows) == 0 {
		t.Errorf("Explain of a write: %v", err)
	}
	if r, err := rw.Query(ctx, canaryUpdate, callOpts); err != nil || r.RowsAffected != 1 {
		t.Errorf("write: %v", err)
	}
	if after := canaryValue(t, observer); after != before+1 {
		t.Errorf("canary went from %d to %d; want one write", before, after)
	}
}

// enableGeneralLog writes every statement the server receives to
// mysql.general_log until t ends, then restores the previous settings and
// empties the table.
func (f *refusalFixture) enableGeneralLog(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	var output string
	var enabled int
	if err := f.observer.QueryRowContext(ctx, "SELECT @@GLOBAL.log_output, @@GLOBAL.general_log").Scan(&output, &enabled); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		for _, s := range []string{"SET GLOBAL general_log = 0", "TRUNCATE TABLE mysql.general_log"} {
			if _, err := f.observer.ExecContext(ctx, s); err != nil {
				t.Errorf("restore the general log: %v", err)
			}
		}
		if _, err := f.observer.ExecContext(ctx, "SET GLOBAL log_output = ?", output); err != nil {
			t.Errorf("restore log_output: %v", err)
		}
		if _, err := f.observer.ExecContext(ctx, "SET GLOBAL general_log = ?", enabled); err != nil {
			t.Errorf("restore general_log: %v", err)
		}
	})
	for _, s := range []string{"TRUNCATE TABLE mysql.general_log", "SET GLOBAL log_output = 'TABLE'", "SET GLOBAL general_log = 1"} {
		if _, err := f.observer.ExecContext(ctx, s); err != nil {
			t.Fatalf("turn on the general log: %v", err)
		}
	}
}

// loggedStatements counts general log entries that contain marker. The
// marker is passed in two parts, so the counting statement's own log entry
// does not contain it.
func (f *refusalFixture) loggedStatements(t *testing.T, marker string) int {
	t.Helper()
	var n int
	half := len(marker) / 2
	err := f.observer.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM mysql.general_log WHERE CONVERT(argument USING utf8mb4) LIKE CONCAT('%', ?, ?, '%')",
		marker[:half], marker[half:]).Scan(&n)
	if err != nil {
		t.Fatalf("read the general log: %v", err)
	}
	return n
}

// testNoUserSQL shows that a refused call never sends the call's SQL: with
// the general log on, no logged statement carries a refused call's marker,
// while a supported call's marker is logged.
func testNoUserSQL(t *testing.T, f *refusalFixture) {
	f.enableGeneralLog(t)
	var refused []string
	for _, m := range []string{"ANSI_QUOTES", "NO_BACKSLASH_ESCAPES"} {
		t.Run("DSN "+m, func(t *testing.T) {
			for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
				c, p := openProbedConn(t, sessionSpec(withParams(f.dsn, modeParam(m)), mode, 1))
				requireRefusedProbe(t, p)
				refused = append(refused, refuseCalls(t, c, f.observer)...)
			}
		})
	}
	t.Run("init_connect ANSI_QUOTES", func(t *testing.T) {
		setInitConnect(t, f.observer, "ANSI_QUOTES")
		for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
			c, p := openProbedConn(t, sessionSpec(f.initDSN, mode, 1))
			requireRefusedProbe(t, p)
			refused = append(refused, refuseCalls(t, c, f.observer)...)
		}
	})
	if len(refused) == 0 {
		t.Fatal("no refused calls ran")
	}
	for _, marker := range refused {
		if n := f.loggedStatements(t, marker); n != 0 {
			t.Errorf("a refused call's SQL reached the server: %d logged statements carry its marker", n)
		}
	}
	// The same calls on a supported session are logged, so the log would
	// show a refused call's SQL had it been sent.
	t.Run("supported session", func(t *testing.T) {
		before := canaryValue(t, f.observer)
		c := openConn(t, sessionSpec(f.dsn, engine.ModeRW, 1))
		for _, call := range sessionCalls(false) {
			marker := newMarker(t)
			if _, err := call.run(c, marker); err != nil {
				t.Errorf("%s: %v", call.name, err)
			}
			if n := f.loggedStatements(t, marker); n == 0 {
				t.Errorf("%s: the general log does not show the call's SQL", call.name)
			}
		}
		if after := canaryValue(t, f.observer); after != before+1 {
			t.Errorf("canary went from %d to %d; want one write", before, after)
		}
	})
	t.Logf("%d refused calls, none logged", len(refused))
}

// comKill reads the server's count of KILL statements.
func (f *refusalFixture) comKill(t *testing.T) int64 {
	t.Helper()
	var name string
	var n int64
	if err := f.observer.QueryRowContext(context.Background(), "SHOW GLOBAL STATUS LIKE 'Com_kill'").Scan(&name, &n); err != nil {
		t.Fatalf("read Com_kill: %v", err)
	}
	return n
}

// testExactError makes three refused calls on each read-only and read-write
// conn with one session per pool. Each returns exactly the refusal. On MySQL
// the read-write calls take the cancellable write path: they send no KILL,
// and its control session goes back to its pool and is reused.
func testExactError(t *testing.T, f *refusalFixture) {
	run := func(t *testing.T, dsn string) {
		for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
			c, p := openProbedConn(t, sessionSpec(dsn, mode, 1))
			requireRefusedProbe(t, p)
			if (f.srv.flavor == flavorMySQL) != (c.writes != nil) {
				t.Fatalf("cancellable write path present = %v on %s", c.writes != nil, f.image)
			}
			// Only read-write calls use the control pool.
			wantControl := 0
			if mode == engine.ModeRW {
				wantControl = 1
			}
			kills := f.comKill(t)
			before := canaryValue(t, f.observer)
			var controlID int64
			for i := range 3 {
				q := "SELECT id FROM users"
				if mode == engine.ModeRW {
					q = canaryUpdate
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				_, err := c.Query(ctx, q+" /* "+newMarker(t)+" */", callOpts)
				cancel()
				if m := refusalMismatch(err); m != "" {
					t.Fatalf("%s call %d: %s", mode, i+1, m)
				}
				if strings.Contains(err.Error(), "could not prepare") || strings.Contains(err.Error(), f.password) {
					t.Fatalf("%s call %d: unexpected text %q", mode, i+1, err)
				}
				if st := c.db.Stats(); st.InUse != 0 {
					t.Errorf("%s call %d: %d query sessions in use", mode, i+1, st.InUse)
				}
				if c.writes != nil {
					st := c.writes.control.Stats()
					if st.OpenConnections != wantControl || st.InUse != 0 || st.MaxIdleClosed != 0 || st.MaxLifetimeClosed != 0 {
						t.Errorf("%s call %d: control pool %+v; want %d idle and none closed", mode, i+1, st, wantControl)
					}
					if wantControl == 1 {
						// The pool's one idle session is the control session
						// every call used. The same server connection ID after
						// each call shows it was kept, not replaced.
						var id int64
						if err := c.writes.control.QueryRowContext(context.Background(), "SELECT CONNECTION_ID()").Scan(&id); err != nil {
							t.Fatalf("%s call %d: control session ID: %v", mode, i+1, err)
						}
						if controlID == 0 {
							controlID = id
						} else if id != controlID {
							t.Errorf("%s call %d: control session %d replaced the first call's %d", mode, i+1, id, controlID)
						}
					}
				}
			}
			if d := f.comKill(t) - kills; d != 0 {
				t.Errorf("%s: %d KILL statements during refused calls", mode, d)
			}
			if after := canaryValue(t, f.observer); after != before {
				t.Errorf("%s: canary changed from %d to %d", mode, before, after)
			}
		}
	}
	t.Run("DSN ANSI_QUOTES", func(t *testing.T) { run(t, withParams(f.dsn, modeParam("ANSI_QUOTES"))) })
	t.Run("init_connect ANSI_QUOTES", func(t *testing.T) {
		setInitConnect(t, f.observer, "ANSI_QUOTES")
		run(t, f.initDSN)
	})
}

// testAcceptedModes runs a read, a write and an Explain under each image's
// default mode and each accepted mode that changes how expressions are read
// or evaluated.
func testAcceptedModes(t *testing.T, f *refusalFixture) {
	t.Run("default", func(t *testing.T) { checkAcceptedSession(t, f.observer, f.dsn, f.srv.mode) })
	t.Run("empty", func(t *testing.T) { checkAcceptedSession(t, f.observer, withParams(f.dsn, modeParam("")), "") })
	modes := []string{"TRADITIONAL", "PIPES_AS_CONCAT", "IGNORE_SPACE", "HIGH_NOT_PRECEDENCE"}
	if f.srv.flavor == flavorMariaDB {
		modes = append(modes, "EMPTY_STRING_IS_NULL", "SIMULTANEOUS_ASSIGNMENT", "TIME_ROUND_FRACTIONAL")
	}
	for _, m := range modes {
		t.Run(m, func(t *testing.T) { checkAcceptedSession(t, f.observer, withParams(f.dsn, modeParam(m)), "-", m) })
	}
}

// lexicalCases are statements whose strings, quoted identifiers and comments
// end where qh's lexer says they do under every accepted mode. Some are
// reads; the others contain a second statement or a write and are refused.
var lexicalCases = []string{
	"SELECT 1 AS `a``b`",
	"SELECT `#` FROM (SELECT 1 AS `#`) AS t",
	"SELECT `-- ` FROM (SELECT 1 AS `-- `) AS t",
	"SELECT 'a''b' AS v, '#' AS h, '-- ' AS d, '`' AS b",
	"SELECT 1 AS v # comment with ' \" and `",
	"SELECT 1 AS v -- comment with ' \" and `",
	"SELECT 1 AS v /* comment with ' \" and ` */",
	"SELECT 1--1 AS v",
	"SELECT `id` FROM `users` WHERE `email` = 'alice@example.com' # trailing",
	"SELECT 1 AS v#x",
	"DELETE FROM order_items # SELECT 1",
	"/* SELECT 1 */ DELETE FROM order_items",
	"SELECT 1 AS `x`; DELETE FROM order_items",
	"SELECT '`' AS v; DELETE FROM order_items",
	"SELECT 1 # '\n; DELETE FROM order_items",
	"SELECT 1 -- `\n; DELETE FROM order_items",
}

// outcome is a call's result or error as text, for comparing two sessions.
func outcome(c engine.Conn, q string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := c.Query(ctx, q, callOpts)
	if err != nil {
		return err.Error(), err
	}
	var b strings.Builder
	for _, col := range r.Columns {
		b.WriteString(col.Name + "\t")
	}
	for _, row := range r.Rows {
		b.WriteString("\n")
		for _, v := range row {
			if v.Null {
				b.WriteString("NULL\t")
			} else {
				b.WriteString(v.Text + "\t")
			}
		}
	}
	return b.String(), nil
}

// testLexicalEdgeCases runs the read-only refusals of the conformance suite
// and lexicalCases under each accepted mode that changes expressions, set in
// the connection string. Each statement has the same outcome as under the
// server's default mode, and no data changes.
func testLexicalEdgeCases(t *testing.T, f *refusalFixture) {
	statements := append(slices.Clone(readOnlyEscapes), lexicalCases...)
	base := openConn(t, sessionSpec(f.dsn, engine.ModeRO, 1))
	want := map[string]string{}
	var reads int
	for _, q := range statements {
		o, err := outcome(base, q)
		want[q] = o
		if err == nil {
			reads++
		}
	}
	for _, q := range readOnlyEscapes {
		if !strings.HasPrefix(want[q], "error[") {
			t.Errorf("%q succeeded on a read-only connection under the default mode", q)
		}
	}
	if reads == 0 || reads == len(statements) {
		t.Fatalf("%d of %d statements succeed under the default mode; want both outcomes", reads, len(statements))
	}
	for _, m := range []string{"PIPES_AS_CONCAT", "IGNORE_SPACE", "HIGH_NOT_PRECEDENCE"} {
		t.Run(m, func(t *testing.T) {
			c := openConn(t, sessionSpec(withParams(f.dsn, modeParam(m)), engine.ModeRO, 1))
			got, err := outcome(c, "SELECT @@SESSION.sql_mode")
			if err != nil || !slices.Contains(strings.Split(strings.TrimSpace(strings.SplitN(got, "\n", 2)[1]), ","), m) {
				t.Fatalf("session mode: %q, %v; want it to list %s", got, err, m)
			}
			for _, q := range statements {
				if o, _ := outcome(c, q); o != want[q] {
					t.Errorf("%q: %q; under the default mode %q", q, o, want[q])
				}
			}
		})
	}
	var counts string
	err := f.observer.QueryRowContext(context.Background(), `SELECT CONCAT((SELECT COUNT(*) FROM qh.users), ',',
		(SELECT COUNT(*) FROM qh.orders), ',', (SELECT COUNT(*) FROM qh.order_items), ',',
		(SELECT email FROM qh.users WHERE id = 1))`).Scan(&counts)
	if want := "3,250,20,alice@example.com"; err != nil || counts != want {
		t.Errorf("tables or rows the refused statements would change: %q, %v; want %q", counts, err, want)
	}
	t.Logf("%d statements, %d reads under the default mode", len(statements), reads)
}

// testCharsets sets each refused client character set the server supports
// through the DSN's charset, collation and character_set_client parameters,
// and requires the refusal. utf8mb4 and latin1 are accepted through the
// same parameters.
func testCharsets(t *testing.T, f *refusalFixture) {
	collation := func(t *testing.T, cs string) string {
		var c string
		if err := f.observer.QueryRowContext(context.Background(),
			"SELECT DEFAULT_COLLATE_NAME FROM information_schema.CHARACTER_SETS WHERE CHARACTER_SET_NAME = ?", cs).Scan(&c); err != nil {
			t.Fatalf("default collation of %s: %v", cs, err)
		}
		return c
	}
	params := func(t *testing.T, cs string) map[string]string {
		return map[string]string{
			"charset":              "charset=" + cs,
			"collation":            "collation=" + collation(t, cs),
			"character_set_client": "character_set_client=" + cs,
		}
	}
	var refused []string
	for _, cc := range sessionCharsetCases {
		if cc.ok || !f.srv.charsets[cc.charset] {
			continue
		}
		refused = append(refused, cc.charset)
		t.Run(cc.charset, func(t *testing.T) {
			for _, source := range []string{"charset", "collation", "character_set_client"} {
				t.Run(source, func(t *testing.T) {
					dsn := withParams(f.dsn, params(t, cc.charset)[source])
					c, err := Engine{}.Open(context.Background(), sessionSpec(dsn, engine.ModeRO, 1))
					if err == nil {
						c.Close()
					}
					if m := refusalMismatch(err); m != "" {
						t.Errorf("Open: %s", m)
					}
					for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
						pc, p := openProbedConn(t, sessionSpec(dsn, mode, 1))
						if p.charset != cc.charset {
							t.Fatalf("character_set_client = %q; want %s", p.charset, cc.charset)
						}
						requireRefusedProbe(t, p)
						refuseCalls(t, pc, f.observer)
					}
				})
			}
		})
	}
	if len(refused) == 0 {
		t.Fatalf("%s supports none of the refused character sets", f.srv.version)
	}
	t.Logf("refused character sets on %s: %s", f.srv.version, strings.Join(refused, ", "))
	for _, cs := range []string{"utf8mb4", "latin1"} {
		t.Run(cs, func(t *testing.T) {
			for _, source := range []string{"charset", "collation", "character_set_client"} {
				t.Run(source, func(t *testing.T) {
					dsn := withParams(f.dsn, params(t, cs)[source])
					c := openConn(t, sessionSpec(dsn, engine.ModeRO, 1))
					got, err := outcome(c, "SELECT @@SESSION.character_set_client")
					if err != nil || !strings.HasSuffix(got, "\n"+cs+"\t") {
						t.Errorf("character_set_client: %q, %v; want %s", got, err, cs)
					}
					checkAcceptedSession(t, f.observer, dsn, f.srv.mode)
				})
			}
		})
	}
}

// testSessionRefusal runs the engine-level tests on one image. mariadb:10.6
// runs only the sources and the mode change after Open.
func testSessionRefusal(t *testing.T, image, dsn string, srv sessionServer) {
	f := newRefusalFixture(t, image, dsn, srv)
	t.Run("sources", func(t *testing.T) { testRefusalSources(t, f) })
	if image != "mariadb:10.6" {
		t.Run("no user SQL", func(t *testing.T) { testNoUserSQL(t, f) })
		t.Run("exact error", func(t *testing.T) { testExactError(t, f) })
		t.Run("accepted modes", func(t *testing.T) { testAcceptedModes(t, f) })
		t.Run("lexical edge cases", func(t *testing.T) { testLexicalEdgeCases(t, f) })
		t.Run("character sets", func(t *testing.T) { testCharsets(t, f) })
	}
	t.Run("mode change after open", func(t *testing.T) { testModeChangeAfterOpen(t, f) })
}

// adminSession returns one observer session, opened now and closed when t
// ends. The test's global changes and KILLs run on it: a session opened
// while a refused mode is the server default would keep that mode.
func (f *refusalFixture) adminSession(t *testing.T) *sql.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, err := f.observer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

// userSessions returns the server connection IDs of user's sessions.
func userSessions(t *testing.T, admin *sql.Conn, user string) []int64 {
	t.Helper()
	rows, err := admin.QueryContext(context.Background(),
		"SELECT ID FROM information_schema.PROCESSLIST WHERE USER = ? AND ID <> CONNECTION_ID() ORDER BY ID", user)
	if err != nil {
		t.Fatalf("read the processlist: %v", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// killUserSessions kills every session of user and waits until the server
// lists none. It returns the killed connection IDs.
func killUserSessions(t *testing.T, admin *sql.Conn, user string) []int64 {
	t.Helper()
	ctx := context.Background()
	ids := userSessions(t, admin, user)
	for _, id := range ids {
		// 1094: the session ended on its own meanwhile.
		if _, err := admin.ExecContext(ctx, fmt.Sprintf("KILL %d", id)); err != nil && mysqlErrorNumber(err) != 1094 {
			t.Fatalf("kill session %d: %v", id, err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		left := userSessions(t, admin, user)
		if len(left) == 0 {
			return ids
		}
		if time.Now().After(deadline) {
			t.Fatalf("sessions %v of the user are still listed after KILL", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// catalogShape is the catalog as text without row estimates, which the
// server may update at any time. Column types pass through fieldType.
func catalogShape(cat *engine.Catalog, fieldType func(string) string) string {
	var b strings.Builder
	for _, ns := range cat.Namespaces {
		for _, o := range ns.Objects {
			c := *o
			c.RowEstimate = 0
			c.Fields = slices.Clone(c.Fields)
			for i := range c.Fields {
				c.Fields[i].Type = fieldType(c.Fields[i].Type)
			}
			fmt.Fprintf(&b, "%s %+v\n", ns.Name, c)
		}
	}
	return b.String()
}

// reportedType undoes the one known change in how a server reports column
// types under a refused sql_mode: in ORACLE mode MariaDB reports a blob
// column's COLUMN_TYPE as blob(65535). Every other type is kept as is.
func reportedType(f flavor, sqlMode string) func(string) string {
	return func(typ string) string {
		if f == flavorMariaDB && sqlMode == "ORACLE" && typ == "blob(65535)" {
			return "blob"
		}
		return typ
	}
}

// sameType keeps every column type.
func sameType(typ string) string { return typ }

// testModeChangeAfterOpen opens a conn on a supported session, then makes
// new sessions unsupported: by the server default sql_mode for the
// application user, and by init_connect for initUser. The observer kills
// the user's sessions, so none opened before the change remains. Every
// later Query and Explain and Ping return the refusal, and the schema is
// still read: introspection runs only qh's own SQL.
//
// The global settings are restored as each subtest ends, before any other
// subtest runs. The observer's pooled sessions are not used while they are
// changed, because one opened then would keep the refused mode.
func testModeChangeAfterOpen(t *testing.T, f *refusalFixture) {
	cfg, err := gomysql.ParseDSN(f.dsn)
	if err != nil {
		t.Fatal("parse the container's connection string")
	}
	type source struct {
		name, dsn, user string
		set             func(t *testing.T, admin *sql.Conn, mode string)
	}
	setGlobalMode := func(t *testing.T, admin *sql.Conn, mode string) {
		ctx := context.Background()
		var previous string
		if err := admin.QueryRowContext(ctx, "SELECT @@GLOBAL.sql_mode").Scan(&previous); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.ExecContext(context.Background(), "SET GLOBAL sql_mode = ?", previous); err != nil {
				t.Errorf("restore the server default sql_mode: %v", err)
			}
		})
		if _, err := admin.ExecContext(ctx, "SET GLOBAL sql_mode = ?", mode); err != nil {
			t.Fatalf("set the server default sql_mode: %v", err)
		}
	}
	sources := []source{
		{name: "server default", dsn: f.dsn, user: cfg.User, set: setGlobalMode},
		{name: "init_connect", dsn: f.initDSN, user: initUser, set: func(t *testing.T, admin *sql.Conn, mode string) { setInitConnect(t, admin, mode) }},
	}
	for _, src := range sources {
		t.Run(src.name, func(t *testing.T) {
			for _, m := range refusedModes(f.srv.flavor) {
				t.Run(m, func(t *testing.T) {
					for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
						t.Run(string(mode), func(t *testing.T) {
							checkModeChangeAfterOpen(t, f, sessionSpec(src.dsn, mode, 2), src.user, m, func(t *testing.T, admin *sql.Conn) { src.set(t, admin, m) })
						})
					}
				})
			}
		})
	}
	// The global settings are back: the application user and initUser get a
	// supported session again.
	for _, dsn := range []string{f.dsn, f.initDSN} {
		_, p := openProbedConn(t, sessionSpec(dsn, engine.ModeRO, 1))
		if !supportedSession(p.mode, p.charset) {
			t.Errorf("a new session after the test is unsupported: sql_mode %q", p.mode)
		}
	}
}

// checkModeChangeAfterOpen runs one mode change, to sqlMode, on a conn
// opened before it.
func checkModeChangeAfterOpen(t *testing.T, f *refusalFixture, s engine.ConnSpec, user, sqlMode string, change func(t *testing.T, admin *sql.Conn)) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin := f.adminSession(t)
	c := openConn(t, s).(*conn)
	if v, err := c.Ping(ctx); err != nil || v == "" {
		t.Fatalf("Ping before the change = %q, %v", v, err)
	}
	before, err := c.Introspect(ctx)
	if err != nil {
		t.Fatalf("schema before the change: %v", err)
	}
	if strings.Count(catalogShape(before, sameType), "\n") == 0 {
		t.Fatal("the schema before the change is empty")
	}
	// The conn's idle sessions, all opened before the change. Holding two at
	// once reads two different sessions; they go back to the pool after.
	var pooled []int64
	var held []*sql.Conn
	for range s.PoolSize {
		sc, err := c.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, sc)
		var id int64
		if err := sc.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id); err != nil {
			t.Fatal(err)
		}
		pooled = append(pooled, id)
	}
	for _, sc := range held {
		sc.Close()
	}
	listed := userSessions(t, admin, user)
	for _, id := range pooled {
		if !slices.Contains(listed, id) {
			t.Fatalf("pooled session %d is not listed for the user (%v)", id, listed)
		}
	}

	change(t, admin)
	// A call may still take a session opened before the change. It is judged
	// by that session's own mode: it succeeds on such a session and is
	// refused on a new one.
	var consumed int64
	r, err := c.Query(ctx, "SELECT CONNECTION_ID() AS id, @@SESSION.sql_mode AS m", callOpts)
	if err != nil {
		if m := refusalMismatch(err); m != "" {
			t.Errorf("call before the kill: %s", m)
		}
	} else {
		if len(r.Rows) != 1 {
			t.Fatalf("call before the kill returned %d rows", len(r.Rows))
		}
		consumed, err = strconv.ParseInt(r.Rows[0][0].Text, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if mode := r.Rows[0][1].Text; !slices.Contains(listed, consumed) || !supportedSession(mode, "utf8mb4") {
			t.Errorf("call before the kill succeeded on session %d with sql_mode %q; want one listed before the change (%v) in a supported mode", consumed, mode, listed)
		}
	}
	killed := killUserSessions(t, admin, user)
	for _, id := range pooled {
		if id != consumed && !slices.Contains(killed, id) {
			t.Errorf("pooled session %d from before the change was not killed (killed %v)", id, killed)
		}
	}

	for _, call := range sessionCalls(c.readOnly) {
		r, err := call.run(c, newMarker(t))
		if m := refusalMismatch(err); m != "" {
			t.Errorf("%s after the change: %s (result %v)", call.name, m, r != nil)
		}
	}
	v, err := c.Ping(ctx)
	if m := refusalMismatch(err); m != "" || v != "" {
		t.Errorf("Ping after the change = %q: %s", v, m)
	}
	after, err := c.Introspect(ctx)
	if err != nil {
		t.Fatalf("schema after the change: %v", err)
	}
	if a, b := catalogShape(after, reportedType(f.srv.flavor, sqlMode)), catalogShape(before, sameType); a != b {
		t.Errorf("the schema changed with the mode:\nbefore:\n%s\nafter:\n%s", b, a)
	}
	// The session now in the conn's pool is not one from before the change:
	// it was neither killed nor listed then, and it runs in the refused mode.
	var id int64
	var mode, charset string
	if err := c.db.QueryRowContext(ctx, "SELECT CONNECTION_ID(), @@SESSION.sql_mode, @@SESSION.character_set_client").Scan(&id, &mode, &charset); err != nil {
		t.Fatalf("read the pooled session: %v", err)
	}
	if slices.Contains(killed, id) || slices.Contains(listed, id) || supportedSession(mode, charset) {
		t.Errorf("pooled session %d (listed before %v, killed %v) has sql_mode %q; want a session from after the change in the refused mode", id, listed, killed, mode)
	}
}
