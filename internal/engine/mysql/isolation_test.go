package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"

	"github.com/anderson-0/qh/internal/engine"
	"github.com/anderson-0/qh/internal/qerr"
)

// These tests run against real servers and check that every Query and
// Explain call runs on its own session, which is closed when the call ends,
// while sessions that run only qh's own SQL stay pooled. The engine dials
// through a socketCounter (engine.ConnSpec.Dial), which records each socket,
// the server session it carries and whether the engine has closed it.

// handshakeBytes is how much of what the server sends first a countedSocket
// keeps: enough for the handshake packet up to the connection ID.
const handshakeBytes = 128

// socketCounter is a dialer for engine.ConnSpec.Dial that counts sockets.
type socketCounter struct {
	mu      sync.Mutex
	sockets []*countedSocket
	live    int
	peak    int
}

type countedSocket struct {
	net.Conn
	owner *socketCounter
	// closed is guarded by owner.mu.
	closed bool
	mu     sync.Mutex
	head   []byte // the first bytes read from the server
}

func (d *socketCounter) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var nd net.Dialer
	c, err := nd.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	s := &countedSocket{Conn: c, owner: d}
	d.mu.Lock()
	d.sockets = append(d.sockets, s)
	d.live++
	d.peak = max(d.peak, d.live)
	d.mu.Unlock()
	return s, nil
}

func (s *countedSocket) Read(p []byte) (int, error) {
	n, err := s.Conn.Read(p)
	s.mu.Lock()
	if room := handshakeBytes - len(s.head); room > 0 && n > 0 {
		s.head = append(s.head, p[:min(n, room)]...)
	}
	s.mu.Unlock()
	return n, err
}

func (s *countedSocket) Close() error {
	s.owner.mu.Lock()
	if !s.closed {
		s.closed = true
		s.owner.live--
	}
	s.owner.mu.Unlock()
	return s.Conn.Close()
}

func (s *countedSocket) isClosed() bool {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	return s.closed
}

// session returns the server's connection ID for this socket, read from the
// handshake packet: a 4-byte packet header, protocol version 10, the
// NUL-terminated server version, then the ID as a little-endian uint32.
func (s *countedSocket) session() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.head
	if len(h) < 5 || h[4] != 10 {
		return 0, false
	}
	end := bytes.IndexByte(h[5:], 0)
	if end < 0 || 5+end+1+4 > len(h) {
		return 0, false
	}
	i := 5 + end + 1
	return uint64(binary.LittleEndian.Uint32(h[i : i+4])), true
}

// mark returns a position for since.
func (d *socketCounter) mark() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.sockets)
}

// since returns the sockets dialed after mark.
func (d *socketCounter) since(mark int) []*countedSocket {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.sockets[mark:])
}

// counts returns the sockets dialed so far, those still open and the most
// that were open at once.
func (d *socketCounter) counts() (dials, live, peak int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.sockets), d.live, d.peak
}

// open returns the sockets the engine has not closed.
func (d *socketCounter) open() []*countedSocket {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*countedSocket
	for _, s := range d.sockets {
		if !s.closed {
			out = append(out, s)
		}
	}
	return out
}

// callServer is one running server shared by the subtests for its image.
type callServer struct {
	image  string
	flavor flavor
	dsn    string // the application user, qh
	user   string
	// observer is root. It created the stored routines and reads server
	// state; the subtests use it from one goroutine at a time.
	observer *sql.DB
}

// callRoutines are the stored routines the state checks call. The
// application user can execute them but the engine cannot create them,
// because their bodies contain semicolons.
var callRoutines = []string{
	`CREATE FUNCTION qh_iso_set_var() RETURNS INT NOT DETERMINISTIC NO SQL
	BEGIN SET @qh_iso_fn = 7; RETURN 1; END`,
	`CREATE FUNCTION qh_iso_tmp_create() RETURNS INT NOT DETERMINISTIC MODIFIES SQL DATA
	BEGIN CREATE TEMPORARY TABLE qh_iso_fn_tmp (x INT); RETURN 1; END`,
	`CREATE FUNCTION qh_iso_tmp_change() RETURNS INT NOT DETERMINISTIC MODIFIES SQL DATA
	BEGIN CREATE TEMPORARY TABLE IF NOT EXISTS qh_iso_fn_tmp2 (x INT); INSERT INTO qh_iso_fn_tmp2 VALUES (1);
	RETURN (SELECT COUNT(*) FROM qh_iso_fn_tmp2); END`,
	`CREATE PROCEDURE qh_iso_out(OUT o INT)
	BEGIN SELECT CONNECTION_ID() AS id; SELECT 2 AS b; SET o = 42; SET @qh_iso_proc = 9; END`,
	// The UPDATE completes as its own statement inside the procedure, so
	// the server does not undo it when SIGNAL fails the CALL; only the
	// call's transaction ending without a commit does.
	`CREATE PROCEDURE qh_iso_fail()
	BEGIN UPDATE qh_iso_rows SET v = v + 1 WHERE id = 2; SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'qh_iso_fail'; END`,
	"CREATE TABLE qh_iso_rows (id INT PRIMARY KEY, v INT NOT NULL)",
	"INSERT INTO qh_iso_rows VALUES (1, 0), (2, 0), (3, 0), (4, 0)",
}

func newCallServer(t *testing.T, image string) *callServer {
	t.Helper()
	s := &callServer{image: image, flavor: flavorMySQL}
	var options []testcontainers.ContainerCustomizer
	if strings.HasPrefix(image, "mariadb") {
		s.flavor = flavorMariaDB
	} else {
		// MySQL logs binary changes by default; without this setting it
		// refuses stored functions that are not declared deterministic.
		options = append(options, testcontainers.WithCmdArgs("--log-bin-trust-function-creators=1"))
	}
	s.dsn = startDB(t, image, options...)
	cfg, err := gomysql.ParseDSN(s.dsn)
	if err != nil {
		t.Fatal("parse the container's connection string")
	}
	s.user = cfg.User
	// The images give root the application user's password.
	root := cfg.Clone()
	root.User = "root"
	s.observer = openObserver(t, root.FormatDSN())
	for _, q := range callRoutines {
		if _, err := s.observer.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("fixture: %v\n%s", err, q)
		}
	}
	return s
}

// callConn is an engine conn opened through a socketCounter.
type callConn struct {
	*conn
	sockets *socketCounter
	opts    engine.QueryOpts
}

// open opens an engine conn through a new socketCounter and closes it when
// the test ends.
func (s *callServer) open(t *testing.T, mode engine.Mode, poolSize int) callConn {
	t.Helper()
	d := &socketCounter{}
	spec := engine.ConnSpec{ID: "calls", Version: 1, Engine: "mysql", DSN: s.dsn, Mode: mode, PoolSize: poolSize, Dial: d.dial}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ec, err := Engine{}.Open(ctx, spec)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { ec.Close() })
	return callConn{conn: ec.(*conn), sockets: d, opts: engine.QueryOpts{MaxRows: 10, Timeout: 5 * time.Second}}
}

// controlSessions reports whether calls on c also use a control session.
func (c callConn) controlSessions() bool { return c.writes != nil && !c.readOnly }

// callResult is one Query call and the sockets dialed while it ran.
type callResult struct {
	q      string
	res    *engine.Result
	err    error
	dialed []*countedSocket
}

func (c callConn) call(ctx context.Context, q string) callResult {
	mark := c.sockets.mark()
	res, err := c.Query(ctx, q, c.opts)
	return callResult{q: q, res: res, err: err, dialed: c.sockets.since(mark)}
}

// explain runs Explain like call runs Query.
func (c callConn) explain(ctx context.Context, q string) callResult {
	mark := c.sockets.mark()
	res, err := c.Explain(ctx, q, c.opts)
	return callResult{q: "EXPLAIN " + q, res: res, err: err, dialed: c.sockets.since(mark)}
}

// session returns the server session the call ran on: the one socket it
// dialed, which the engine has closed by the time the call returns. When
// the result has a column named id, it must hold the same connection ID.
func (r callResult) session(t *testing.T) uint64 {
	t.Helper()
	if len(r.dialed) != 1 {
		t.Fatalf("%s: dialed %d sockets, want 1", r.q, len(r.dialed))
	}
	s := r.dialed[0]
	if !s.isClosed() {
		t.Fatalf("%s: the call's socket is still open after the call", r.q)
	}
	id, ok := s.session()
	if !ok {
		t.Fatalf("%s: no connection ID in the server's handshake", r.q)
	}
	if r.res != nil {
		for i, col := range r.res.Columns {
			if col.Name == "id" && len(r.res.Rows) > 0 && r.res.Rows[0][i].Text != fmt.Sprint(id) {
				t.Fatalf("%s: CONNECTION_ID() = %s, handshake ID %d", r.q, r.res.Rows[0][i].Text, id)
			}
		}
	}
	return id
}

// callErr is qerr.From for a call's error. A nil error gives an empty
// Error, whose category matches none, so the check fails instead of the
// test panicking.
func callErr(err error) *qerr.Error {
	if err == nil {
		return &qerr.Error{}
	}
	return qerr.From(err)
}

// value returns the first column of the only row.
func (r callResult) value(t *testing.T) engine.Value {
	t.Helper()
	if r.err != nil {
		t.Fatalf("%s: %v", r.q, r.err)
	}
	if len(r.res.Rows) != 1 || len(r.res.Rows[0]) == 0 {
		t.Fatalf("%s: rows %+v", r.q, r.res.Rows)
	}
	return r.res.Rows[0][0]
}

// warmUp runs one call, which uses up the session Open's probe left in the
// pool and, on MySQL read-write, dials the control session. After it, each
// call dials exactly one socket.
func (c callConn) warmUp(t *testing.T) {
	t.Helper()
	if r := c.call(context.Background(), "SELECT 1"); r.err != nil {
		t.Fatalf("warm-up: %v", r.err)
	}
}

// waitFor calls check every 50 ms until it reports true or limit passes,
// then fails with check's last description.
func waitFor(t *testing.T, limit time.Duration, what string, check func() (bool, string)) {
	t.Helper()
	start := time.Now()
	deadline := start.Add(limit)
	for {
		ok, last := check()
		if ok {
			if d := time.Since(start); d > time.Second {
				t.Logf("%s after %v", what, d.Round(time.Millisecond))
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached within %v; last seen: %s", what, limit, last)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestCallSessionsOnServers(t *testing.T) {
	for _, image := range []string{"mysql:8.0", "mysql:8.4", "mariadb:10.11", "mariadb:11.4"} {
		t.Run(image, func(t *testing.T) {
			s := newCallServer(t, image)
			t.Run("state", s.testState)
			t.Run("outcomes", s.testOutcomes)
			t.Run("interruption", s.testInterruption)
			t.Run("saturation", s.testSaturation)
			t.Run("shutdown", s.testShutdown)
			t.Run("pooled", s.testPooled)
			t.Run("session_state", s.testSessionState)
		})
	}
}

// stateCase sets session state in one call; observe, run in the next call,
// must find none of it.
type stateCase struct {
	name string
	set  string
	// writes: the classifier refuses set on a read-only connection.
	writes  bool
	observe string
	// empty returns "" when the observing call found no state.
	empty func(r callResult) string
}

func nullValue(r callResult) string {
	if r.err != nil {
		return r.err.Error()
	}
	if len(r.res.Rows) != 1 || !r.res.Rows[0][0].Null {
		return fmt.Sprintf("rows %+v", r.res.Rows)
	}
	return ""
}

func unknownTable(name string) func(callResult) string {
	return func(r callResult) string {
		if callErr(r.err).UnknownTable != name {
			return fmt.Sprintf("result %+v, error %v", r.res, r.err)
		}
		return ""
	}
}

var stateCases = []stateCase{
	{name: "select assignment", set: "SELECT @qh_iso_a := 1 AS v, CONNECTION_ID() AS id",
		observe: "SELECT @qh_iso_a AS v, CONNECTION_ID() AS id", empty: nullValue},
	{name: "function assignment", set: "SELECT qh_iso_set_var() AS v, CONNECTION_ID() AS id",
		observe: "SELECT @qh_iso_fn AS v, CONNECTION_ID() AS id", empty: nullValue},
	{name: "last insert id", set: "SELECT LAST_INSERT_ID(42) AS v, CONNECTION_ID() AS id",
		observe: "SELECT LAST_INSERT_ID() AS v, CONNECTION_ID() AS id", empty: func(r callResult) string {
			if r.err != nil || len(r.res.Rows) != 1 || r.res.Rows[0][0].Text != "0" {
				return fmt.Sprintf("result %+v, error %v", r.res, r.err)
			}
			return ""
		}},
	{name: "temporary table", set: "CREATE TEMPORARY TABLE qh_iso_tmp (x INT)", writes: true,
		observe: "SELECT COUNT(*) FROM qh_iso_tmp", empty: unknownTable("qh_iso_tmp")},
	{name: "handler", set: "HANDLER orders OPEN AS qh_iso_h", writes: true,
		observe: "HANDLER qh_iso_h READ FIRST", empty: func(r callResult) string {
			var me *gomysql.MySQLError
			if !errors.As(r.err, &me) || me.Number != 1109 { // unknown table in HANDLER
				return fmt.Sprintf("result %+v, error %v", r.res, r.err)
			}
			return ""
		}},
	{name: "procedure out variable", set: "CALL qh_iso_out(@qh_iso_out)", writes: true,
		observe: "SELECT @qh_iso_out AS o, @qh_iso_proc AS p, CONNECTION_ID() AS id", empty: func(r callResult) string {
			if r.err != nil || len(r.res.Rows) != 1 || !r.res.Rows[0][0].Null || !r.res.Rows[0][1].Null {
				return fmt.Sprintf("result %+v, error %v", r.res, r.err)
			}
			return ""
		}},
}

// testState: state a call leaves in its session is gone in the next call,
// which runs on a different session.
func (s *callServer) testState(t *testing.T) {
	for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
		t.Run(string(mode), func(t *testing.T) {
			c := s.open(t, mode, 1)
			c.warmUp(t)
			ctx := context.Background()
			for _, sc := range stateCases {
				t.Run(sc.name, func(t *testing.T) {
					set := c.call(ctx, sc.set)
					var setID uint64
					if sc.writes && mode == engine.ModeRO {
						if callErr(set.err).Category != qerr.ReadOnly || len(set.dialed) != 0 {
							t.Fatalf("%s on a read-only connection: %v, dialed %d", sc.set, set.err, len(set.dialed))
						}
					} else {
						if set.err != nil {
							t.Fatalf("%s: %v", sc.set, set.err)
						}
						setID = set.session(t)
					}
					got := c.call(ctx, sc.observe)
					if sc.writes && mode == engine.ModeRO && len(got.dialed) == 0 {
						// The classifier refuses the observing statement too.
						if callErr(got.err).Category != qerr.ReadOnly {
							t.Fatalf("%s on a read-only connection: %v", sc.observe, got.err)
						}
						return
					}
					if id := got.session(t); id == setID {
						t.Fatalf("%s ran on the session of %s (%d)", sc.observe, sc.set, id)
					}
					if why := sc.empty(got); why != "" {
						t.Fatalf("%s after %s: %s", sc.observe, sc.set, why)
					}
				})
			}
			t.Run("explain", func(t *testing.T) {
				r := c.explain(ctx, "SELECT * FROM orders WHERE id = 1")
				if r.err != nil || len(r.res.Rows) == 0 {
					t.Fatalf("explain: %+v %v", r.res, r.err)
				}
				r.session(t)
			})
			t.Run("named lock", func(t *testing.T) { s.checkNamedLock(t, c) })
			t.Run("function temporary table", func(t *testing.T) {
				s.checkFunctionTable(t, c, "qh_iso_tmp_create", "qh_iso_fn_tmp")
				s.checkFunctionTable(t, c, "qh_iso_tmp_change", "qh_iso_fn_tmp2")
			})
		})
	}
}

// checkNamedLock: a lock taken by one call is released when its session
// ends. The server processes the disconnect after the client closes the
// socket, so later calls poll until the lock is free; until then it can
// only belong to the closed session.
func (s *callServer) checkNamedLock(t *testing.T, c callConn) {
	ctx := context.Background()
	set := c.call(ctx, "SELECT GET_LOCK('qh_iso', 0) AS v, CONNECTION_ID() AS id")
	if v := set.value(t); v.Text != "1" {
		t.Fatalf("GET_LOCK = %+v", v)
	}
	setID := set.session(t)
	waitFor(t, 10*time.Second, "lock released", func() (bool, string) {
		got := c.call(ctx, "SELECT IS_USED_LOCK('qh_iso') AS v, CONNECTION_ID() AS id")
		if id := got.session(t); id == setID {
			t.Fatalf("IS_USED_LOCK ran on the locking session %d", id)
		}
		v := got.value(t)
		if v.Null {
			return true, ""
		}
		if v.Text != fmt.Sprint(setID) {
			t.Fatalf("lock held by session %s, want the closed session %d or none", v.Text, setID)
		}
		return false, "held by session " + v.Text
	})
}

// checkFunctionTable: a temporary table that a stored function called from
// SELECT creates (fn qh_iso_tmp_create) or creates and changes
// (qh_iso_tmp_change) does not reach the next call. Whether the server
// lets the function create the table is recorded in the test log.
func (s *callServer) checkFunctionTable(t *testing.T, c callConn, fn, table string) {
	ctx := context.Background()
	q := "SELECT " + fn + "() AS v, CONNECTION_ID() AS id"
	set := c.call(ctx, q)
	setID := set.session(t)
	if set.err != nil {
		// set.session found the call's socket, so the server, not the
		// classifier, refused the statement.
		t.Logf("%s %s: the server refused %s: %v", s.image, c.mode(), q, set.err)
	} else {
		t.Logf("%s %s: %s returned %s", s.image, c.mode(), q, set.value(t).Text)
		if v := set.value(t).Text; v != "1" {
			t.Fatalf("%s = %s, want 1", q, v)
		}
	}
	got := c.call(ctx, "SELECT COUNT(*) FROM "+table)
	if id := got.session(t); id == setID {
		t.Fatalf("the next call ran on the session of %s (%d)", q, id)
	}
	if why := unknownTable(table)(got); why != "" {
		t.Fatalf("%s after %s: %s", "SELECT COUNT(*) FROM "+table, q, why)
	}
	if set.err == nil {
		// A second call starts from no table again.
		again := c.call(ctx, q)
		again.session(t)
		if v := again.value(t).Text; v != "1" {
			t.Fatalf("%s again = %s, want 1", q, v)
		}
	}
}

func (c callConn) mode() string {
	if c.readOnly {
		return "ro"
	}
	return "rw"
}

// rowValue reads qh_iso_rows.v for id through the observer.
func (s *callServer) rowValue(t *testing.T, id int) int {
	t.Helper()
	var v int
	if err := s.observer.QueryRowContext(context.Background(), "SELECT v FROM qh.qh_iso_rows WHERE id = ?", id).Scan(&v); err != nil {
		t.Fatalf("read qh_iso_rows: %v", err)
	}
	return v
}

// testOutcomes: a committed write is visible to another session as soon as
// the call returns, and a failed write changes nothing.
func (s *callServer) testOutcomes(t *testing.T) {
	c := s.open(t, engine.ModeRW, 1)
	ctx := context.Background()
	before := s.rowValue(t, 1)
	r := c.call(ctx, "UPDATE qh_iso_rows SET v = v + 1 WHERE id = 1")
	if r.err != nil || r.res.RowsAffected != 1 {
		t.Fatalf("update: %+v %v", r.res, r.err)
	}
	if after := s.rowValue(t, 1); after != before+1 {
		t.Fatalf("committed update: v = %d, want %d", after, before+1)
	}
	// The procedure's UPDATE succeeds before SIGNAL fails the call.
	before = s.rowValue(t, 2)
	r = c.call(ctx, "CALL qh_iso_fail()")
	if e := callErr(r.err); e.Category != qerr.QueryError || !strings.Contains(e.Message, "qh_iso_fail") {
		t.Fatalf("failing call: %+v %v", r.res, r.err)
	}
	if after := s.rowValue(t, 2); after != before {
		t.Fatalf("failed call changed the row: v = %d, want %d", after, before)
	}
}

// sessionGone polls the server until no session with id exists.
func (s *callServer) sessionGone(t *testing.T, id uint64) {
	t.Helper()
	waitFor(t, 20*time.Second, fmt.Sprintf("session %d ended", id), func() (bool, string) {
		var command string
		err := s.observer.QueryRowContext(context.Background(), "SELECT COMMAND FROM information_schema.PROCESSLIST WHERE ID = ?", id).Scan(&command)
		if errors.Is(err, sql.ErrNoRows) {
			return true, ""
		}
		if err != nil {
			t.Fatalf("processlist: %v", err)
		}
		return false, "command " + command
	})
}

// testInterruption: a read-only call that the caller cancels, or that the
// server times out, closes its session; the next call runs on a new one.
func (s *callServer) testInterruption(t *testing.T) {
	c := s.open(t, engine.ModeRO, 1)
	c.warmUp(t)
	ctx := context.Background()
	next := func(t *testing.T, old uint64) {
		r := c.call(ctx, "SELECT CONNECTION_ID() AS id")
		if r.err != nil {
			t.Fatalf("next call: %v", r.err)
		}
		if id := r.session(t); id == old {
			t.Fatalf("the next call ran on session %d again", id)
		}
		s.sessionGone(t, old)
	}
	t.Run("cancel", func(t *testing.T) {
		q := slowQuery + " /* qh_iso_cancel */"
		qctx, cancel := context.WithCancel(ctx)
		defer cancel()
		// The driver closes the socket on cancellation; the server stops
		// the statement at its timeout and then ends the session.
		c := c
		c.opts.Timeout = 3 * time.Second
		done := make(chan callResult, 1)
		go func() { done <- c.call(qctx, q) }()
		var running uint64
		waitFor(t, 10*time.Second, "query running", func() (bool, string) {
			err := s.observer.QueryRowContext(ctx, "SELECT ID FROM information_schema.PROCESSLIST WHERE INFO = ?", q).Scan(&running)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("processlist: %v", err)
			}
			return err == nil, fmt.Sprint(err)
		})
		cancel()
		r := <-done
		if e := callErr(r.err); e.Category != qerr.QueryError || e.Message != "query canceled" {
			t.Fatalf("canceled call: %v", r.err)
		}
		if id := r.session(t); id != running {
			t.Fatalf("the call ran on session %d, the processlist shows %d", id, running)
		}
		next(t, running)
	})
	t.Run("server timeout", func(t *testing.T) {
		c := c
		c.opts.Timeout = 100 * time.Millisecond
		r := c.call(ctx, slowQuery+" /* qh_iso_timeout */")
		if callErr(r.err).Category != qerr.Timeout {
			t.Fatalf("timed-out call: %v", r.err)
		}
		code := uint16(3024)
		if s.flavor == flavorMariaDB {
			code = 1969
		}
		var me *gomysql.MySQLError
		if !errors.As(r.err, &me) || me.Number != code {
			t.Fatalf("server error = %v, want %d", r.err, code)
		}
		next(t, r.session(t))
	})
}

// threadsConnected reads the server's count of client connections.
func (s *callServer) threadsConnected(t *testing.T) int {
	t.Helper()
	var name string
	var n int
	if err := s.observer.QueryRowContext(context.Background(), "SHOW GLOBAL STATUS LIKE 'Threads_connected'").Scan(&name, &n); err != nil {
		t.Fatalf("Threads_connected: %v", err)
	}
	return n
}

// noUserSessions waits until the server has no session of the application
// user, so that Threads_connected is not still counting closed sessions of
// earlier tests.
func (s *callServer) noUserSessions(t *testing.T) {
	t.Helper()
	waitFor(t, 20*time.Second, "no application sessions", func() (bool, string) {
		var n int
		if err := s.observer.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE USER = ?", s.user).Scan(&n); err != nil {
			t.Fatalf("processlist: %v", err)
		}
		return n == 0, fmt.Sprintf("%d sessions", n)
	})
}

// idle returns the idle sessions of the query and control pools.
func (c callConn) idle() int {
	n := c.db.Stats().Idle
	if c.writes != nil {
		n += c.writes.control.Stats().Idle
	}
	return n
}

// testSaturation: eight callers share pool_size 1. Every call succeeds or
// is busy, the open sockets never exceed the pool limits, and afterwards
// the only open sockets are idle pooled sessions, which the server counts.
func (s *callServer) testSaturation(t *testing.T) {
	const callers, calls = 8, 20
	for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
		t.Run(string(mode), func(t *testing.T) {
			s.noUserSessions(t)
			baseline := s.threadsConnected(t)
			c := s.open(t, mode, 1)
			limit := 1
			if c.controlSessions() {
				limit = 2
			}
			q := "SELECT id FROM orders WHERE id = 1"
			if mode == engine.ModeRW {
				q = "UPDATE qh_iso_rows SET v = v + 1 WHERE id = 3"
			}
			before := s.rowValue(t, 3)
			var mu sync.Mutex
			var ok, busy int
			var wg sync.WaitGroup
			for range callers {
				wg.Go(func() {
					for range calls {
						r := c.call(context.Background(), q)
						mu.Lock()
						switch {
						case r.err == nil:
							ok++
						case callErr(r.err).Category == qerr.Busy:
							busy++
						default:
							t.Errorf("call: %v", r.err)
						}
						mu.Unlock()
					}
				})
			}
			wg.Wait()
			dials, live, peak := c.sockets.counts()
			t.Logf("%s %s: %d succeeded, %d busy, %d dials, peak %d open sockets", s.image, mode, ok, busy, dials, peak)
			if ok == 0 {
				t.Fatal("no call succeeded")
			}
			if peak > limit {
				t.Fatalf("%d sockets open at once, want at most %d", peak, limit)
			}
			if mode == engine.ModeRW {
				if after := s.rowValue(t, 3); after != before+ok {
					t.Fatalf("v = %d after %d successful updates from %d", after, ok, before)
				}
			}
			if idle := c.idle(); live != idle {
				t.Fatalf("%d sockets open, %d idle sessions", live, idle)
			}
			// Each successful call used a session of its own. Every other
			// socket is still open: a control session, or a session opened
			// for a caller that stopped waiting.
			if dials != ok+live {
				t.Fatalf("%d dials for %d successful calls and %d open sockets", dials, ok, live)
			}
			if w := c.db.Stats().WaitCount; w == 0 {
				t.Fatal("no call waited for a session")
			}
			want := baseline + live
			waitFor(t, 15*time.Second, "Threads_connected back to the expected level", func() (bool, string) {
				n := s.threadsConnected(t)
				return n == want, fmt.Sprintf("%d, want %d (%d before Open plus %d open sockets)", n, want, baseline, live)
			})
		})
	}
}

// stableGoroutines returns the goroutine count once two readings 100 ms
// apart agree, so that goroutines of earlier tests that are still ending do
// not raise the baseline.
func stableGoroutines(t *testing.T) int {
	t.Helper()
	prev := runtime.NumGoroutine()
	var n int
	waitFor(t, 5*time.Second, "a stable goroutine count", func() (bool, string) {
		time.Sleep(100 * time.Millisecond)
		n = runtime.NumGoroutine()
		ok := n == prev
		prev = n
		return ok, fmt.Sprint(n)
	})
	return n
}

// testShutdown: Close returns while calls are in flight, every socket ends
// up closed once the calls have returned, and no goroutine is left behind.
func (s *callServer) testShutdown(t *testing.T) {
	const callers = 3
	for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
		t.Run(string(mode), func(t *testing.T) {
			s.noUserSessions(t)
			start := stableGoroutines(t)
			c := s.open(t, mode, 1)
			marker := "qh_iso_shutdown_" + string(mode)
			q := "SELECT SLEEP(2) AS v /* " + marker + " */"
			if mode == engine.ModeRW {
				q = "UPDATE qh_iso_rows SET v = v + SLEEP(2) WHERE id = 4 /* " + marker + " */"
			}
			results := make(chan callResult, callers)
			for range callers {
				go func() { results <- c.call(context.Background(), q) }()
			}
			waitFor(t, 10*time.Second, "call running", func() (bool, string) {
				var n int
				if err := s.observer.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE USER = ? AND INFO LIKE ?", s.user, "%"+marker+"%").Scan(&n); err != nil {
					t.Fatalf("processlist: %v", err)
				}
				return n > 0, "not yet"
			})
			closed := make(chan error, 1)
			began := time.Now()
			go func() { closed <- c.Close() }()
			select {
			case <-closed:
				t.Logf("%s %s: Close returned after %v", s.image, mode, time.Since(began).Round(time.Millisecond))
			case <-time.After(20 * time.Second):
				t.Fatal("Close did not return")
			}
			succeeded := 0
			for range callers {
				select {
				case r := <-results:
					t.Logf("%s %s: in-flight call returned %v", s.image, mode, r.err)
					if r.err == nil {
						succeeded++
					}
				case <-time.After(20 * time.Second):
					t.Fatal("an in-flight call did not return")
				}
			}
			// On read-only connections Close does not stop a running call,
			// so the call seen in the processlist finishes.
			if mode == engine.ModeRO && succeeded == 0 {
				t.Fatal("no read-only call was in flight during Close")
			}
			if open := c.sockets.open(); len(open) != 0 {
				t.Fatalf("%d sockets still open after Close and every call returned", len(open))
			}
			waitFor(t, 5*time.Second, "goroutines back to the starting count", func() (bool, string) {
				n := runtime.NumGoroutine()
				return n <= start, fmt.Sprintf("%d goroutines, %d at the start", n, start)
			})
		})
	}
}

// testPooled: sessions that run only qh's own SQL are pooled. Ping and
// introspection reuse idle sessions, and the control pool of MySQL
// read-write connections dials at most pool_size times.
func (s *callServer) testPooled(t *testing.T) {
	ctx := context.Background()
	t.Run("ping", func(t *testing.T) {
		c := s.open(t, engine.ModeRO, 1)
		c.warmUp(t) // the pool is now empty
		mark := c.sockets.mark()
		for range 20 {
			if _, err := c.Ping(ctx); err != nil {
				t.Fatalf("ping: %v", err)
			}
		}
		if n := len(c.sockets.since(mark)); n != 1 {
			t.Fatalf("20 pings dialed %d times, want 1", n)
		}
	})
	t.Run("introspection", func(t *testing.T) {
		const size = 3
		c := s.open(t, engine.ModeRO, size)
		for range 2 {
			if _, err := c.Introspect(ctx); err != nil {
				t.Fatalf("introspect: %v", err)
			}
		}
		dials, live, _ := c.sockets.counts()
		if dials > size || live != dials {
			t.Fatalf("Open and two introspections: %d dials, %d open; want at most %d dials, all open", dials, live, size)
		}
	})
	if s.flavor != flavorMySQL {
		return
	}
	t.Run("control", func(t *testing.T) {
		const size, calls = 2, 50
		c := s.open(t, engine.ModeRW, size)
		// The query sessions are closed when their call returns, so the
		// sockets still open after a call are control sessions.
		control := map[*countedSocket]bool{}
		for i := range calls {
			r := c.call(ctx, "UPDATE qh_iso_rows SET v = v + 1 WHERE id = 4")
			if r.err != nil {
				t.Fatalf("call %d: %v", i, r.err)
			}
			for _, sock := range c.sockets.open() {
				control[sock] = true
			}
		}
		dials, _, _ := c.sockets.counts()
		// Open's probe session served the first call; each other call
		// dialed its own query session.
		if len(control) == 0 || len(control) > size || dials != calls+len(control) {
			t.Fatalf("%d calls: %d control sessions, %d dials; want 1 to %d control sessions and %d query sessions",
				calls, len(control), dials, size, calls)
		}
	})
}

// testSessionState: a named lock taken by one call is released, and the
// row cap of one call does not reach introspection, on read-only and
// read-write connections.
func (s *callServer) testSessionState(t *testing.T) {
	other := openObserver(t, s.dsn)
	ro, rw := specs(s.dsn)
	for _, spec := range []engine.ConnSpec{ro, rw} {
		t.Run(string(spec.Mode), func(t *testing.T) {
			spec.PoolSize = 1
			c := openConn(t, spec)
			ctx := context.Background()
			opts := engine.QueryOpts{MaxRows: 10, ReadOnly: spec.Mode == engine.ModeRO, Timeout: 5 * time.Second}
			lock := "qh_state_" + string(spec.Mode)

			r, err := c.Query(ctx, "SELECT GET_LOCK('"+lock+"', 0)", opts)
			if err != nil || r.Rows[0][0].Text != "1" {
				t.Fatalf("get_lock: %+v %v", r, err)
			}
			if _, err := c.Query(ctx, "SELECT 1", opts); err != nil {
				t.Fatal(err)
			}
			// The call's session is closed instead of pooled. The server
			// releases its locks when it processes the disconnect, which
			// can come after the client has closed the socket, so poll.
			deadline := time.Now().Add(10 * time.Second)
			for {
				var free int
				err := other.QueryRowContext(ctx, "SELECT IS_FREE_LOCK(?)", lock).Scan(&free)
				if err == nil && free == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("named lock still held after 10s: free=%d err=%v", free, err)
				}
				time.Sleep(50 * time.Millisecond)
			}

			capped := opts
			capped.MaxRows = 2
			if r, err := c.Query(ctx, "SELECT id FROM orders ORDER BY id", capped); err != nil || !r.Truncated {
				t.Fatalf("capped: %+v %v", r, err)
			}
			cat, err := c.Introspect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if orders := cat.Lookup("orders"); len(orders) != 1 || len(orders[0].Fields) != 5 {
				t.Fatalf("sql_select_limit leaked into introspection: %+v", orders)
			}
		})
	}
}
