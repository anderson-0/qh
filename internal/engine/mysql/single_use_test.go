package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/anderson-0/qh/internal/engine"
	"github.com/anderson-0/qh/internal/qerr"
)

// noColumnRows is a statement result without a result set, such as an
// UPDATE's. The call then reads SELECT ROW_COUNT().
type noColumnRows struct{}

func (noColumnRows) Columns() []string           { return nil }
func (noColumnRows) Close() error                { return nil }
func (noColumnRows) Next(v []driver.Value) error { return io.EOF }

// expiringContext is a caller context whose deadline passes when the test
// calls expire, at a known step of the call. Contexts derived from it see
// its Err, context.DeadlineExceeded, once it is done.
type expiringContext struct {
	context.Context
	done chan struct{}
	once sync.Once
	mu   sync.Mutex
	err  error
}

func newExpiringContext() *expiringContext {
	return &expiringContext{Context: context.Background(), done: make(chan struct{})}
}
func (c *expiringContext) Done() <-chan struct{} { return c.done }
func (c *expiringContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
func (c *expiringContext) expire() {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = context.DeadlineExceeded
		c.mu.Unlock()
		close(c.done)
	})
}

// singleUsePath is one way a Query or Explain call reaches read or exec.
type singleUsePath struct {
	name     string
	flavor   flavor
	readOnly bool // the connection's mode
	explain  bool
	query    string // what the caller passes
	sent     string // the statement the call session receives
	tx       bool   // the path wraps the statement in START TRANSACTION
	end      string // COMMIT or ROLLBACK, when tx
	limit    int    // rows the call returns before it truncates
	write    bool   // collect drains instead of stopping the statement
}

func (p singleUsePath) call(ctx context.Context, c *conn) (*engine.Result, error) {
	o := engine.QueryOpts{MaxRows: 1, Timeout: time.Second}
	if p.explain {
		return c.Explain(ctx, p.query, o)
	}
	return c.Query(ctx, p.query, o)
}

// rowCount reports whether a statement result on this path has no result
// set, so a successful statement is followed by SELECT ROW_COUNT().
func (p singleUsePath) rowCount() bool { return p.write && !p.explain }

var singleUsePaths = []singleUsePath{
	{name: "read MySQL", flavor: flavorMySQL, readOnly: true, query: "SELECT a FROM t", sent: "SELECT a FROM t", limit: 1},
	{name: "read MariaDB", flavor: flavorMariaDB, readOnly: true, query: "SELECT a FROM t", sent: "SELECT a FROM t", limit: 1},
	{name: "read explain MySQL", flavor: flavorMySQL, readOnly: true, explain: true, query: "SELECT a FROM t", sent: "EXPLAIN FORMAT=TREE SELECT a FROM t", limit: 500},
	{name: "read explain MariaDB", flavor: flavorMariaDB, readOnly: true, explain: true, query: "SELECT a FROM t", sent: "EXPLAIN SELECT a FROM t", limit: 500},
	{name: "exec MariaDB read", flavor: flavorMariaDB, query: "SELECT a FROM t", sent: "SELECT a FROM t", tx: true, end: "COMMIT", limit: 1},
	{name: "exec MariaDB write", flavor: flavorMariaDB, query: "UPDATE t SET a = 1", sent: "UPDATE t SET a = 1", tx: true, end: "COMMIT", limit: 1, write: true},
	{name: "write explain MySQL", flavor: flavorMySQL, explain: true, query: "UPDATE t SET a = 1", sent: "EXPLAIN FORMAT=TREE UPDATE t SET a = 1", tx: true, end: "ROLLBACK", limit: 500, write: true},
	{name: "write explain MariaDB", flavor: flavorMariaDB, explain: true, query: "UPDATE t SET a = 1", sent: "EXPLAIN UPDATE t SET a = 1", tx: true, end: "ROLLBACK", limit: 500, write: true},
}

// singleUseScript answers one call on path p. The case names which step
// fails or how the statement ends; cancel is the caller's cancel function.
func singleUseScript(t *testing.T, p singleUsePath, kase string, cancel context.CancelFunc) *scriptConnector {
	t.Helper()
	rows := func(n int) [][]driver.Value {
		v := make([][]driver.Value, n)
		for i := range v {
			v[i] = []driver.Value{int64(1)}
		}
		return v
	}
	s := &scriptConnector{}
	s.handle = func(ctx context.Context, _ int, q string, _ []driver.NamedValue) ([][]driver.Value, error) {
		switch {
		case strings.HasPrefix(q, "SET SESSION"):
			if !strings.Contains(q, checkedTimeZone()) {
				t.Errorf("setup statement without the session check: %q", q)
			}
			switch kase {
			case "setup failure":
				return nil, &gomysql.MySQLError{Number: 1105, Message: "Unknown error"}
			case "setup refusal":
				return nil, &gomysql.MySQLError{Number: 1231, Message: "Variable 'time_zone' can't be set to the value of 'NULL'"}
			}
			return nil, nil
		case q == "START TRANSACTION":
			if kase == "begin failure" {
				return nil, &gomysql.MySQLError{Number: 1105, Message: "Unknown error"}
			}
			return nil, nil
		case q == p.sent:
			switch kase {
			case "statement error":
				return nil, &gomysql.MySQLError{Number: 1146, Message: "Table 'app.t' doesn't exist"}
			case "cancellation", "deadline":
				// For "deadline", cancel expires the caller's deadline.
				cancel()
				<-ctx.Done()
				return nil, ctx.Err()
			case "row cap truncated":
				return rows(p.limit + 1), nil
			case "row cap killed":
				return rows(p.limit + 1 + drainBudget), nil
			case "row count failure":
				return nil, nil // no result set, so the call reads ROW_COUNT()
			}
			if p.rowCount() {
				return nil, nil
			}
			return rows(1), nil
		case q == "SELECT ROW_COUNT()":
			if kase == "row count failure" {
				return nil, &gomysql.MySQLError{Number: 1105, Message: "Unknown error"}
			}
			return [][]driver.Value{{int64(1)}}, nil
		case q == "UNLOCK TABLES", q == "ROLLBACK" && p.end != "ROLLBACK":
			return nil, nil
		case q == p.end:
			if kase == "end failure" {
				return nil, &gomysql.MySQLError{Number: 1180, Message: "Got error 1 during " + p.end}
			}
			return nil, nil
		}
		t.Errorf("unexpected SQL: %q", q)
		return nil, errors.New("unexpected SQL")
	}
	s.rowFactory = func(q string, v [][]driver.Value) driver.Rows {
		if q == p.sent && v == nil {
			return noColumnRows{}
		}
		return &scriptRows{values: v}
	}
	return s
}

// singleUseEvents shortens each setup statement to "N:setup".
func singleUseEvents(s *scriptConnector) []string {
	events := s.snapshot()
	for i, e := range events {
		if id, q, ok := strings.Cut(e, ":"); ok && strings.HasPrefix(q, "SET SESSION") {
			events[i] = id + ":setup"
		}
	}
	return events
}

// singleUseWant is the event sequence of one call on session 1: the path's
// statements up to its last one, then close:1 and nothing after it.
func singleUseWant(p singleUsePath, kase string) []string {
	want := []string{"1:setup"}
	add := func(q ...string) {
		for _, s := range q {
			want = append(want, "1:"+s)
		}
	}
	switch kase {
	case "setup failure", "setup refusal":
	case "begin failure":
		add("START TRANSACTION", "UNLOCK TABLES", "ROLLBACK")
	case "statement error", "cancellation", "deadline":
		if p.tx {
			add("START TRANSACTION")
		}
		add(p.sent)
		if p.tx {
			add("UNLOCK TABLES", "ROLLBACK")
		}
	case "row count failure":
		if p.tx {
			add("START TRANSACTION")
		}
		add(p.sent, "SELECT ROW_COUNT()")
		if p.tx {
			add("UNLOCK TABLES", "ROLLBACK")
		}
	case "row cap killed":
		// The statement was stopped; on the real driver the session is
		// already closed, and the server rolls back.
		if p.tx {
			add("START TRANSACTION")
		}
		add(p.sent)
	default: // success, row cap truncated, end failure
		if p.tx {
			add("START TRANSACTION")
		}
		add(p.sent)
		if p.rowCount() && kase != "row cap truncated" {
			add("SELECT ROW_COUNT()")
		}
		if p.tx {
			add("UNLOCK TABLES", p.end)
		}
	}
	return append(want, "close:1")
}

// TestSingleUseSessions runs one call per path and outcome on a pool of one
// session. Each call's session is closed right after its last statement,
// gets no statement after that, and is not returned to the pool.
func TestSingleUseSessions(t *testing.T) {
	cases := []string{"success", "statement error", "setup failure", "setup refusal", "begin failure",
		"cancellation", "deadline", "row cap truncated", "row cap killed", "row count failure", "end failure"}
	for _, p := range singleUsePaths {
		for _, kase := range cases {
			if !p.tx && (kase == "begin failure" || kase == "end failure") {
				continue
			}
			if p.write && kase == "row cap killed" {
				continue // a write always drains its rows
			}
			t.Run(p.name+"/"+kase, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if kase == "deadline" {
					d := newExpiringContext()
					ctx, cancel = d, d.expire
				}
				s := singleUseScript(t, p, kase, cancel)
				c := &conn{db: scriptDB(t, s), flavor: p.flavor, readOnly: p.readOnly}
				res, err := p.call(ctx, c)

				if got, want := singleUseEvents(s), singleUseWant(p, kase); !slices.Equal(got, want) {
					t.Fatalf("events = %v\nwant %v", got, want)
				}
				if st := c.db.Stats(); st.OpenConnections != 0 || st.Idle != 0 {
					t.Fatalf("pool after the call: %+v; want no session", st)
				}
				switch kase {
				case "success":
					if err != nil || res == nil || res.Truncated {
						t.Fatalf("result = %+v, %v", res, err)
					}
					if p.rowCount() && res.RowsAffected != 1 {
						t.Fatalf("rows affected = %d; want 1", res.RowsAffected)
					}
					if !p.rowCount() && len(res.Rows) == 0 {
						t.Fatalf("result has no rows: %+v", res)
					}
				case "row cap truncated", "row cap killed":
					if err != nil || res == nil || !res.Truncated {
						t.Fatalf("result = %+v, %v; want a truncated result", res, err)
					}
				case "setup refusal":
					assertRefusal(t, err)
				case "cancellation":
					if e := qerr.From(err); err == nil || e.Category != qerr.QueryError || e.Message != "query canceled" {
						t.Fatalf("error = %v; want query canceled", err)
					}
				case "deadline":
					if e := qerr.From(err); err == nil || e.Category != qerr.Timeout {
						t.Fatalf("error = %v; want a timeout", err)
					}
				default: // statement error, setup failure, begin failure, row count failure, end failure
					if e := qerr.From(err); err == nil || e.Category != qerr.QueryError {
						t.Fatalf("error = %v; want a query error", err)
					}
				}
			})
		}
	}
}

// TestSingleUseCommitSurvivesCloseFailure fails the call session's Close
// after the server acknowledged COMMIT. The call still returns success with
// its result.
func TestSingleUseCommitSurvivesCloseFailure(t *testing.T) {
	p := singleUsePaths[slices.IndexFunc(singleUsePaths, func(p singleUsePath) bool { return p.name == "exec MariaDB write" })]
	s := singleUseScript(t, p, "success", func() {})
	s.closeErr = func(int) error { return errors.New("close failed") }
	c := &conn{db: scriptDB(t, s), flavor: p.flavor}
	res, err := p.call(context.Background(), c)
	if err != nil || res == nil || res.RowsAffected != 1 {
		t.Fatalf("result = %+v, %v; want the committed result", res, err)
	}
	if got, want := singleUseEvents(s), singleUseWant(p, "success"); !slices.Equal(got, want) {
		t.Fatalf("events = %v\nwant %v", got, want)
	}
	if st := c.db.Stats(); st.OpenConnections != 0 {
		t.Fatalf("pool after the call: %+v; want no session", st)
	}
}

// TestSingleUseSequentialCalls makes ten successful calls in a row on a pool
// of one session. Each call connects a new session and closes it, so the
// connector sees ten connects and no session stays idle.
func TestSingleUseSequentialCalls(t *testing.T) {
	for _, name := range []string{"read MySQL", "exec MariaDB write", "write explain MySQL"} {
		t.Run(name, func(t *testing.T) {
			p := singleUsePaths[slices.IndexFunc(singleUsePaths, func(p singleUsePath) bool { return p.name == name })]
			s := singleUseScript(t, p, "success", func() {})
			c := &conn{db: scriptDB(t, s), flavor: p.flavor, readOnly: p.readOnly}
			const calls = 10
			for i := range calls {
				if _, err := p.call(context.Background(), c); err != nil {
					t.Fatalf("call %d: %v", i+1, err)
				}
			}
			s.mu.Lock()
			connects := s.next
			s.mu.Unlock()
			if connects != calls {
				t.Fatalf("connects = %d; want %d", connects, calls)
			}
			if st := c.db.Stats(); st.OpenConnections != 0 || st.Idle != 0 {
				t.Fatalf("pool after the calls: %+v; want no idle session", st)
			}
			// Each session runs one call's statements and is then closed.
			events := s.snapshot()
			for id := 1; id <= calls; id++ {
				closed := slices.Index(events, fmt.Sprintf("close:%d", id))
				if closed < 0 {
					t.Fatalf("session %d not closed: %v", id, events)
				}
				prefix := fmt.Sprintf("%d:", id)
				for _, e := range events[closed+1:] {
					if strings.HasPrefix(e, prefix) {
						t.Fatalf("session %d ran %q after close: %v", id, e, events)
					}
				}
			}
		})
	}
}

// protectedPath is a MySQL read-write call, which runs on the protected
// path: a query session (1) under a guard that holds a control session (2).
type protectedPath struct {
	name  string
	query string
	write bool // collect drains instead of stopping the statement
}

var protectedPaths = []protectedPath{
	{name: "write", query: "UPDATE t SET a = 1", write: true},
	{name: "read", query: "SELECT a FROM t"},
}

// protectedScript answers one protected call. The case names which step
// fails or how the statement ends; cancel is the caller's cancel function.
// The guard sees the query session (thread 41) running its statement, so
// an interruption sends exactly one KILL QUERY 41, which ends the
// statement with error 1317.
func protectedScript(t *testing.T, p protectedPath, kase string, cancel context.CancelFunc) *scriptConnector {
	t.Helper()
	killed := make(chan struct{})
	var killOnce sync.Once
	var statementCtx context.Context
	awaitKill := func(ctx context.Context) error {
		select {
		case <-killed:
			return interrupted()
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			t.Error("the guard sent no KILL")
			return errors.New("no kill")
		}
	}
	rows := func(n int) [][]driver.Value {
		v := make([][]driver.Value, n)
		for i := range v {
			v[i] = []driver.Value{int64(1)}
		}
		return v
	}
	s := &scriptConnector{}
	s.handle = func(ctx context.Context, id int, q string, a []driver.NamedValue) ([][]driver.Value, error) {
		switch {
		case strings.HasPrefix(q, "SET SESSION"):
			switch kase {
			case "setup failure":
				return nil, &gomysql.MySQLError{Number: 1105, Message: "Unknown error"}
			case "setup refusal":
				return nil, &gomysql.MySQLError{Number: 1231, Message: "Variable 'time_zone' can't be set to the value of 'NULL'"}
			}
			return nil, nil
		case q == "START TRANSACTION", q == "UNLOCK TABLES", q == "ROLLBACK", strings.HasPrefix(q, "SET @qh_released"):
			return nil, nil
		case strings.Contains(q, "GET_LOCK(?, 0)"):
			if kase == "preparation failure" {
				return nil, &gomysql.MySQLError{Number: 1105, Message: "Unknown error"}
			}
			return [][]driver.Value{{int64(41), "server-a", int64(1)}}, nil
		case q == "SELECT @@server_uuid, IS_USED_LOCK(?)":
			if kase == "cancellation before admission" {
				cancel()
			}
			return [][]driver.Value{{"server-a", int64(41)}}, nil
		case strings.Contains(q, "information_schema.PROCESSLIST"):
			if kase == "control failure" {
				return nil, errors.New("control failed")
			}
			return activeTarget(), nil
		case q == "KILL QUERY 41":
			killOnce.Do(func() { close(killed) })
			return nil, nil
		case q == p.query:
			statementCtx = ctx
			switch kase {
			case "statement error":
				return nil, &gomysql.MySQLError{Number: 1146, Message: "Table 'app.t' doesn't exist"}
			case "cancellation after admission", "deadline":
				// For "deadline", cancel expires the caller's deadline.
				cancel()
				return nil, awaitKill(ctx)
			case "control failure":
				// The guard's failure cancels the statement's context.
				cancel()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(5 * time.Second):
					t.Error("the guard did not stop the statement")
					return nil, errors.New("not stopped")
				}
			case "row cap truncated":
				return rows(2), nil
			case "row cap killed":
				return rows(2 + drainBudget), nil
			case "row count failure":
				return nil, nil
			}
			if p.write {
				return nil, nil
			}
			return rows(1), nil
		case q == "SELECT ROW_COUNT()":
			if kase == "row count failure" {
				return nil, &gomysql.MySQLError{Number: 1105, Message: "Unknown error"}
			}
			return [][]driver.Value{{int64(1)}}, nil
		case q == "COMMIT":
			if kase == "end failure" {
				return nil, &gomysql.MySQLError{Number: 1180, Message: "Got error 1 during COMMIT"}
			}
			return nil, nil
		}
		t.Errorf("unexpected SQL on session %d: %q", id, q)
		return nil, errors.New("unexpected SQL")
	}
	s.rowFactory = func(q string, v [][]driver.Value) driver.Rows {
		switch {
		case q == p.query && v == nil:
			return noColumnRows{}
		case q == p.query && kase == "row cap killed":
			return &cappedRows{scriptRows: scriptRows{values: v}, ctx: statementCtx, killed: killed, terminal: interrupted()}
		}
		return &scriptRows{values: v}
	}
	return s
}

// protectedEvents shortens qh's own statements on the protected path.
func protectedEvents(s *scriptConnector) []string {
	events := s.snapshot()
	for i, e := range events {
		id, q, ok := strings.Cut(e, ":")
		if !ok {
			continue
		}
		switch {
		case strings.HasPrefix(q, "SET SESSION"):
			q = "setup"
		case strings.Contains(q, "GET_LOCK(?, 0)"):
			q = "marker"
		case q == "SELECT @@server_uuid, IS_USED_LOCK(?)":
			q = "identity"
		case strings.Contains(q, "information_schema.PROCESSLIST"):
			q = "processlist"
		case strings.HasPrefix(q, "SET @qh_released"):
			q = "reset"
		}
		events[i] = id + ":" + q
	}
	return events
}

// protectedWant is the event sequence of one protected call. The query
// session (1) is closed after its COMMIT or ROLLBACK response and after the
// guard's last control statement; the control session (2) then gets
// ROLLBACK and the reset, and is not closed.
func protectedWant(p protectedPath, kase string) []string {
	prepared := []string{"2:START TRANSACTION", "1:setup", "1:START TRANSACTION", "1:marker", "2:identity"}
	release := func(end string) []string {
		return []string{"1:UNLOCK TABLES", "1:" + end, "close:1", "2:ROLLBACK", "2:reset"}
	}
	join := func(parts ...[]string) []string { return slices.Concat(parts...) }
	stmt := []string{"1:" + p.query}
	kill := []string{"2:processlist", "2:KILL QUERY 41"}
	switch kase {
	case "setup failure", "setup refusal":
		return []string{"2:START TRANSACTION", "1:setup", "close:1", "2:ROLLBACK", "2:reset"}
	case "preparation failure":
		return join(prepared[:4], release("ROLLBACK"))
	case "cancellation before admission":
		return join(prepared, release("ROLLBACK"))
	case "statement error":
		return join(prepared, stmt, release("ROLLBACK"))
	case "cancellation after admission", "deadline", "row cap killed":
		return join(prepared, stmt, kill, release("ROLLBACK"))
	case "row count failure":
		return join(prepared, stmt, []string{"1:SELECT ROW_COUNT()"}, release("ROLLBACK"))
	case "row cap truncated":
		return join(prepared, stmt, release("COMMIT"))
	}
	// success, end failure
	if p.write {
		stmt = append(stmt, "1:SELECT ROW_COUNT()")
	}
	return join(prepared, stmt, release("COMMIT"))
}

func protectedConn(t *testing.T, s *scriptConnector) *conn {
	t.Helper()
	c := &conn{db: scriptDB(t, s), flavor: flavorMySQL}
	c.writes = newWriteCanceler(c, s, 1)
	t.Cleanup(func() { c.writes.Close() })
	return c
}

// TestSingleUseProtectedSessions runs one protected call per outcome. The
// query session is closed after its transaction ends and after the guard's
// last control statement, and no KILL follows the close. The control
// session is rolled back, reset and kept in its pool.
func TestSingleUseProtectedSessions(t *testing.T) {
	cases := []string{"success", "statement error", "setup failure", "setup refusal", "preparation failure",
		"cancellation before admission", "cancellation after admission", "deadline",
		"row cap truncated", "row cap killed", "row count failure", "end failure"}
	for _, p := range protectedPaths {
		for _, kase := range cases {
			if p.write && kase == "row cap killed" {
				continue // a write always drains its rows
			}
			t.Run(p.name+"/"+kase, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if kase == "deadline" {
					d := newExpiringContext()
					ctx, cancel = d, d.expire
				}
				s := protectedScript(t, p, kase, cancel)
				c := protectedConn(t, s)
				res, err := c.Query(ctx, p.query, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})

				events := protectedEvents(s)
				if want := protectedWant(p, kase); !slices.Equal(events, want) {
					t.Fatalf("events = %v\nwant %v", events, want)
				}
				closed := slices.Index(events, "close:1")
				for _, e := range events[closed+1:] {
					if strings.Contains(e, "KILL") || strings.HasPrefix(e, "1:") {
						t.Fatalf("%q after the query session closed: %v", e, events)
					}
				}
				if st := c.db.Stats(); st.OpenConnections != 0 || st.Idle != 0 {
					t.Fatalf("query pool %+v; want no session", st)
				}
				if st := c.writes.control.Stats(); st.OpenConnections != 1 || st.Idle != 1 {
					t.Fatalf("control pool %+v; want one idle session", st)
				}
				e := &qerr.Error{}
				if err != nil {
					e = qerr.From(err)
				}
				switch kase {
				case "success", "row cap truncated", "row cap killed":
					if err != nil || res == nil {
						t.Fatalf("result = %+v, %v", res, err)
					}
					if res.Truncated != (kase != "success") {
						t.Fatalf("truncated = %v", res.Truncated)
					}
					if kase == "success" && p.write && res.RowsAffected != 1 {
						t.Fatalf("rows affected = %d; want 1", res.RowsAffected)
					}
				case "setup refusal":
					assertRefusal(t, err)
				case "setup failure", "preparation failure":
					if err == nil || e.Category != qerr.ConnectionFailed {
						t.Fatalf("error = %v; want connection_failed", err)
					}
				case "cancellation after admission":
					if err == nil || e.Category != qerr.QueryError || e.Message != "query canceled" {
						t.Fatalf("error = %v; want query canceled", err)
					}
				case "deadline":
					if err == nil || e.Category != qerr.Timeout {
						t.Fatalf("error = %v; want a timeout", err)
					}
				case "end failure":
					if err == nil || e.Category != qerr.QueryError || e.Hint != unconfirmedHint {
						t.Fatalf("error = %v; want an unconfirmed query error", err)
					}
				default: // statement error, cancellation before admission, row count failure
					if err == nil || e.Category != qerr.QueryError {
						t.Fatalf("error = %v; want a query error", err)
					}
				}
			})
		}
	}
}

// TestSingleUseProtectedCommitSurvivesCloseFailure fails the query
// session's Close after the server acknowledged COMMIT on the protected
// path. The call still returns success with its result.
func TestSingleUseProtectedCommitSurvivesCloseFailure(t *testing.T) {
	p := protectedPaths[0]
	s := protectedScript(t, p, "success", func() {})
	s.closeErr = func(id int) error {
		if id == 1 {
			return errors.New("close failed")
		}
		return nil
	}
	c := protectedConn(t, s)
	res, err := c.Query(context.Background(), p.query, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})
	if err != nil || res == nil || res.RowsAffected != 1 {
		t.Fatalf("result = %+v, %v; want the committed result", res, err)
	}
	if got, want := protectedEvents(s), protectedWant(p, "success"); !slices.Equal(got, want) {
		t.Fatalf("events = %v\nwant %v", got, want)
	}
}

// TestSingleUseProtectedSequentialCalls makes three protected calls in a
// row. Each uses a new query session; all share the one control session.
func TestSingleUseProtectedSequentialCalls(t *testing.T) {
	p := protectedPaths[0]
	s := protectedScript(t, p, "success", func() {})
	c := protectedConn(t, s)
	const calls = 3
	for i := range calls {
		if _, err := c.Query(context.Background(), p.query, engine.QueryOpts{MaxRows: 1, Timeout: time.Second}); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	s.mu.Lock()
	connects := s.next
	s.mu.Unlock()
	if connects != calls+1 {
		t.Fatalf("connects = %d; want %d query sessions and one control session", connects, calls)
	}
	events := s.snapshot()
	if slices.Contains(events, "close:2") {
		t.Fatalf("control session closed: %v", events)
	}
	// Session 2 is the control session; the query sessions are 1, 3 and 4.
	for _, id := range []int{1, 3, 4} {
		if !slices.Contains(events, fmt.Sprintf("close:%d", id)) {
			t.Fatalf("query session %d not closed: %v", id, events)
		}
	}
	if st := c.writes.control.Stats(); st.OpenConnections != 1 || st.Idle != 1 {
		t.Fatalf("control pool %+v; want one idle session", st)
	}
	if st := c.db.Stats(); st.OpenConnections != 0 {
		t.Fatalf("query pool %+v; want no session", st)
	}
}

// TestSingleUseProtectedGuardInFlight completes the statement while the
// guard's processlist read is still waiting for its response. Complete waits
// for that response, so the query session is closed only after it, and the
// guard sends no KILL.
func TestSingleUseProtectedGuardInFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	polling, release := make(chan struct{}), make(chan struct{})
	var s *scriptConnector
	call, s := guardFixture(t, ctx, func(_ context.Context, q string) ([][]driver.Value, error) {
		if strings.HasPrefix(q, "KILL") {
			t.Error("KILL after the statement completed")
			return nil, nil
		}
		close(polling)
		<-release
		s.mu.Lock()
		s.events = append(s.events, "2:processlist-done")
		s.mu.Unlock()
		return activeTarget(), nil
	})
	if _, err := call.Admit(); err != nil {
		t.Fatal(err)
	}
	cancel() // the guard starts its processlist read
	awaitGuard(t, polling)
	completed := make(chan stopOutcome, 1)
	go func() { completed <- call.Complete(nil) }() // the statement ended on its own
	<-call.mainDone
	select {
	case <-completed:
		t.Fatal("Complete returned while a guard statement was in flight")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	<-completed
	r := call.Cleanup(false)
	if !r.RolledBack || r.Err != nil {
		t.Fatalf("cleanup = %+v", r)
	}
	events := protectedEvents(s)
	done, closed := slices.Index(events, "2:processlist-done"), slices.Index(events, "close:1")
	if done < 0 || closed < done || events[closed-1] != "1:ROLLBACK" {
		t.Fatalf("query session closed before the guard's response or its ROLLBACK: %v", events)
	}
	if want := []string{"close:1", "2:ROLLBACK", "2:reset"}; !slices.Equal(events[closed:], want) {
		t.Fatalf("events after the guard = %v; want %v", events[closed:], want)
	}
}

// TestSingleUseProtectedControlFailure fails the guard's control statement
// during an interruption. The query session is closed after the guard's last
// statement, and the control session, which went bad, is closed once instead
// of being returned to its pool.
func TestSingleUseProtectedControlFailure(t *testing.T) {
	p := protectedPaths[0]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := protectedScript(t, p, "control failure", cancel)
	c := protectedConn(t, s)
	_, err := c.Query(ctx, p.query, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})
	if e := qerr.From(err); err == nil || e.Category != qerr.QueryError || e.Message != "query canceled" || e.Hint != unconfirmedHint {
		t.Fatalf("error = %v; want an unconfirmed query canceled", err)
	}
	want := []string{"2:START TRANSACTION", "1:setup", "1:START TRANSACTION", "1:marker", "2:identity",
		"1:" + p.query, "2:processlist", "close:1", "2:ROLLBACK", "2:reset", "close:2"}
	events := protectedEvents(s)
	if !slices.Equal(events, want) {
		t.Fatalf("events = %v\nwant %v", events, want)
	}
	if st := c.db.Stats(); st.OpenConnections != 0 {
		t.Fatalf("query pool %+v; want no session", st)
	}
	if st := c.writes.control.Stats(); st.OpenConnections != 0 {
		t.Fatalf("control pool %+v; want the bad control session closed", st)
	}
}

// connectPath is a call path whose call session acquire may connect.
type connectPath struct {
	name string
	conn func(t *testing.T, s *scriptConnector) *conn
	sql  string
}

var connectPaths = []connectPath{
	{name: "read", sql: "SELECT a FROM t", conn: func(t *testing.T, s *scriptConnector) *conn {
		return &conn{db: scriptDB(t, s), flavor: flavorMySQL, readOnly: true}
	}},
	{name: "exec", sql: "UPDATE t SET a = 1", conn: func(t *testing.T, s *scriptConnector) *conn {
		return &conn{db: scriptDB(t, s), flavor: flavorMariaDB}
	}},
	{name: "protected", sql: "UPDATE t SET a = 1", conn: protectedConn},
}

// dialTimeout returns the error a dial gives when its deadline passes: a
// *net.OpError that is a net.Error timeout and also matches
// errors.Is(err, context.DeadlineExceeded).
func dialTimeout(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	_, err := (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:1")
	var oe *net.OpError
	if !errors.As(err, &oe) || !oe.Timeout() || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dial error = %#v; want a timeout *net.OpError", err)
	}
	return err
}

const limitMessage = "the database refused a new connection because it has too many"

func assertConnectionLimit(t *testing.T, err error, server string) {
	t.Helper()
	var e *qerr.Error
	if !errors.As(err, &e) || e.Category != qerr.Busy || e.Message != limitMessage || e.Hint != "Retry shortly" {
		t.Fatalf("error = %#v; want the connection limit busy error", err)
	}
	if errors.Unwrap(err) != nil || strings.Contains(err.Error(), server) {
		t.Fatalf("busy error carries server text: %q", err)
	}
}

func connectFailures(t *testing.T) []struct {
	name string
	err  error
} {
	return []struct {
		name string
		err  error
	}{
		{"1040", &gomysql.MySQLError{Number: 1040, Message: "Too many connections"}},
		{"1203", &gomysql.MySQLError{Number: 1203, Message: "User reader already has more than 'max_user_connections' active connections"}},
		{"1226", &gomysql.MySQLError{Number: 1226, Message: "User 'reader' has exceeded the 'max_connections_per_hour' resource (current value: 10)"}},
		{"1129", &gomysql.MySQLError{Number: 1129, Message: "Host '10.0.0.5' is blocked because of many connection errors"}},
		{"1130", &gomysql.MySQLError{Number: 1130, Message: "Host '10.0.0.5' is not allowed to connect to this MySQL server"}},
		{"1044", &gomysql.MySQLError{Number: 1044, Message: "Access denied for user 'reader'@'%' to database 'app'"}},
		{"network", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}},
		{"network timeout", dialTimeout(t)},
	}
}

// TestSingleUseConnectErrors fails the connect of a call's session on each path.
// A connection limit is busy without server text; every other failure is
// connection_failed exactly as connectErr maps it at Open. None is a query
// error, and no SQL is sent.
func TestSingleUseConnectErrors(t *testing.T) {
	for _, p := range connectPaths {
		for _, tt := range connectFailures(t) {
			t.Run(p.name+"/"+tt.name, func(t *testing.T) {
				s := protectedScript(t, protectedPaths[0], "success", func() {})
				s.connect = func(context.Context) error { return tt.err }
				c := p.conn(t, s)
				_, err := c.Query(context.Background(), p.sql, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})
				if err == nil || qerr.From(err).Category == qerr.QueryError {
					t.Fatalf("error = %v; want a connection error", err)
				}
				if connectionLimit(tt.err) {
					var me *gomysql.MySQLError
					errors.As(tt.err, &me)
					assertConnectionLimit(t, err, me.Message)
				} else {
					if want := connectErr(tt.err); !reflect.DeepEqual(err, want) {
						t.Fatalf("error = %#v; want connectErr's %#v", err, want)
					}
					if qerr.From(err).Category != qerr.ConnectionFailed {
						t.Fatalf("category = %s; want connection_failed", qerr.From(err).Category)
					}
				}
				if tt.name == "network timeout" && qerr.From(err).Message != "timed out connecting to the database" {
					t.Fatalf("timeout message = %q", qerr.From(err).Message)
				}
				if events := s.snapshot(); len(events) != 0 {
					t.Fatalf("SQL sent after a failed connect: %v", events)
				}
			})
		}
	}
}

// TestSingleUseConnectCanceled cancels the caller while its session connects; the
// connector then reports a connection limit. The call returns today's
// "query canceled", without the server's text.
func TestSingleUseConnectCanceled(t *testing.T) {
	for _, p := range connectPaths {
		t.Run(p.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := protectedScript(t, protectedPaths[0], "success", func() {})
			s.connect = func(cctx context.Context) error {
				cancel()
				<-cctx.Done()
				return &gomysql.MySQLError{Number: 1040, Message: "Too many connections"}
			}
			c := p.conn(t, s)
			_, err := c.Query(ctx, p.sql, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})
			if e := qerr.From(err); err == nil || e.Category != qerr.QueryError || e.Message != "query canceled" || strings.Contains(err.Error(), "Too many") {
				t.Fatalf("error = %v; want query canceled", err)
			}
		})
	}
}

// TestSingleUseSlotWait holds the only session of the pool, so a call waits for
// a slot until slotWait passes and returns today's busy error.
func TestSingleUseSlotWait(t *testing.T) {
	old := slotWait
	slotWait = 50 * time.Millisecond
	t.Cleanup(func() { slotWait = old })
	for _, p := range connectPaths {
		t.Run(p.name, func(t *testing.T) {
			s := protectedScript(t, protectedPaths[0], "success", func() {})
			c := p.conn(t, s)
			held, err := c.db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			_, err = c.Query(context.Background(), p.sql, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})
			if e := qerr.From(err); err == nil || e.Category != qerr.Busy || e.Message != "all connections to this database are in use" || e.Hint != "Retry shortly" {
				t.Fatalf("error = %v; want the slot busy error", err)
			}
		})
	}
}

// TestSingleUseProtectedControlConnectErrors fails the connect of the protected
// path's control session. A connection limit is busy without server text
// while the call is live; other failures, and a limit reported after the
// caller canceled, keep the preparation error. The query session ends its
// (empty) transaction and is closed.
func TestSingleUseProtectedControlConnectErrors(t *testing.T) {
	for _, tt := range []struct {
		name     string
		err      error
		canceled bool
	}{
		{name: "1040", err: &gomysql.MySQLError{Number: 1040, Message: "Too many connections"}},
		{name: "1203", err: &gomysql.MySQLError{Number: 1203, Message: "User reader already has more than 'max_user_connections' active connections"}},
		{name: "1226", err: &gomysql.MySQLError{Number: 1226, Message: "User 'reader' has exceeded the 'max_connections_per_hour' resource (current value: 10)"}},
		{name: "1040 after cancel", err: &gomysql.MySQLError{Number: 1040, Message: "Too many connections"}, canceled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := protectedScript(t, protectedPaths[0], "success", func() {})
			var connects int
			s.connect = func(cctx context.Context) error {
				connects++ // database/sql serializes these connects here
				if connects != 2 {
					return nil
				}
				if tt.canceled {
					cancel()
					<-cctx.Done()
				}
				return tt.err
			}
			c := protectedConn(t, s)
			_, err := c.Query(ctx, protectedPaths[0].query, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})
			var me *gomysql.MySQLError
			errors.As(tt.err, &me)
			e := qerr.From(err)
			switch {
			case connectionLimit(tt.err) && !tt.canceled:
				assertConnectionLimit(t, err, me.Message)
			case tt.canceled:
				if err == nil || e.Category != qerr.QueryError || e.Message != "could not prepare cancellable query" {
					t.Fatalf("error = %v; want the canceled preparation error", err)
				}
			default:
				if err == nil || e.Category != qerr.ConnectionFailed || e.Message != "could not prepare cancellable query" || !errors.Is(err, tt.err) {
					t.Fatalf("error = %#v; want the preparation error", err)
				}
			}
			if strings.Contains(err.Error(), me.Message) {
				t.Fatalf("error text carries server text: %q", err)
			}
			if got, want := s.snapshot(), []string{"1:UNLOCK TABLES", "1:ROLLBACK", "close:1"}; !slices.Equal(got, want) {
				t.Fatalf("events = %v; want %v", got, want)
			}
			if st := c.db.Stats(); st.OpenConnections != 0 {
				t.Fatalf("query pool %+v; want no session", st)
			}
		})
	}
}

// TestSingleUseConnectOrder checks the order in which acquire maps its
// errors, on each path:
//   - a dial cut short by the slot wait fails as a dial timeout does, and
//     is a connection failure, not busy;
//   - a bare deadline error from the connector while the slot wait is still
//     running is a connection failure, not busy;
//   - the caller's deadline passing during the slot wait is a timeout, not
//     busy.
func TestSingleUseConnectOrder(t *testing.T) {
	old := slotWait
	t.Cleanup(func() { slotWait = old })
	for _, p := range connectPaths {
		t.Run(p.name+"/dial cut by slot wait", func(t *testing.T) {
			slotWait = 50 * time.Millisecond
			defer func() { slotWait = old }()
			s := protectedScript(t, protectedPaths[0], "success", func() {})
			s.connect = func(ctx context.Context) error {
				<-ctx.Done()
				_, err := (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:1")
				return err
			}
			c := p.conn(t, s)
			_, err := c.Query(context.Background(), p.sql, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})
			if e := qerr.From(err); err == nil || e.Category != qerr.ConnectionFailed || e.Message != "timed out connecting to the database" {
				t.Fatalf("error = %v; want a connect timeout", err)
			}
		})
		t.Run(p.name+"/bare deadline before slot wait", func(t *testing.T) {
			s := protectedScript(t, protectedPaths[0], "success", func() {})
			s.connect = func(context.Context) error { return context.DeadlineExceeded }
			c := p.conn(t, s)
			_, err := c.Query(context.Background(), p.sql, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})
			if e := qerr.From(err); err == nil || e.Category != qerr.ConnectionFailed {
				t.Fatalf("error = %v; want connection_failed", err)
			}
		})
		t.Run(p.name+"/caller deadline during slot wait", func(t *testing.T) {
			s := protectedScript(t, protectedPaths[0], "success", func() {})
			c := p.conn(t, s)
			held, err := c.db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			d := newExpiringContext()
			timer := time.AfterFunc(30*time.Millisecond, d.expire)
			defer timer.Stop()
			_, err = c.Query(d, p.sql, engine.QueryOpts{MaxRows: 1, Timeout: time.Second})
			if e := qerr.From(err); err == nil || e.Category != qerr.Timeout {
				t.Fatalf("error = %v; want a timeout", err)
			}
		})
	}
}
