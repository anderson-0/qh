package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

// preparationScript accepts the protected path's statements. SET
// @qh_released is the control session's reset; query sessions are closed
// instead of reset.
func preparationScript(t *testing.T) *scriptConnector {
	t.Helper()
	return &scriptConnector{handle: func(_ context.Context, id int, q string, a []driver.NamedValue) ([][]driver.Value, error) {
		switch {
		case q == "SET test_limits", q == "START TRANSACTION", q == "UNLOCK TABLES", q == "ROLLBACK", q == "COMMIT", strings.HasPrefix(q, "SET @qh_released"):
			return nil, nil
		case strings.Contains(q, "GET_LOCK(?, 0)"):
			if id != 1 || len(a) != 1 {
				t.Error("marker not acquired on query")
			}
			name, _ := a[0].Value.(string)
			if len(name) != 42 || !strings.HasPrefix(name, "qh_cancel_") {
				t.Error("invalid marker")
			}
			return [][]driver.Value{{int64(41), "server-a", int64(1)}}, nil
		case strings.Contains(q, "IS_USED_LOCK(?)"):
			if id != 2 {
				t.Error("identity check not on held control")
			}
			return [][]driver.Value{{"server-a", int64(41)}}, nil
		default:
			t.Errorf("unexpected SQL: %q", q)
			return nil, errors.New("unexpected SQL")
		}
	}}
}
func TestWriteControlPreparation(t *testing.T) {
	s := preparationScript(t)
	owner := &conn{db: scriptDB(t, s)}
	w := newWriteCanceler(owner, s, 1)
	defer w.Close()
	call, err := w.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer call.Cleanup(false)
	sc, err := owner.db.Conn(call.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := call.Prepare(sc, "SET test_limits"); err != nil {
		t.Fatal(err)
	}
	r := call.Cleanup(false)
	if !r.RolledBack || r.Err != nil {
		t.Fatalf("cleanup: %+v", r)
	}
	if owner.db.Stats().InUse != 0 {
		t.Fatal("query still reserved")
	}
	call.Cleanup(false)
	s.mu.Lock()
	opened := s.next
	s.mu.Unlock()
	if opened != 2 {
		t.Fatalf("opened %d sessions, want exactly two", opened)
	}
	events := s.snapshot()
	if len(events) != 10 || !strings.HasPrefix(events[0], "2:START TRANSACTION") || !strings.HasPrefix(events[1], "1:SET test_limits") || !strings.HasPrefix(events[2], "1:START TRANSACTION") || !strings.Contains(events[3], "1:SELECT /* qh_cancel_") || !strings.HasPrefix(events[4], "2:SELECT @@server_uuid, IS_USED_LOCK") || events[5] != "1:UNLOCK TABLES" || events[6] != "1:ROLLBACK" || events[7] != "close:1" || events[8] != "2:ROLLBACK" || !strings.HasPrefix(events[9], "2:SET @qh_released") {
		t.Fatalf("unexpected session/order: %v", events)
	}
	for _, e := range s.snapshot() {
		if strings.Contains(e, "KILL") {
			t.Fatal("normal call issued kill")
		}
	}
}
func TestWritePreparationFailure(t *testing.T) {
	for _, failure := range []string{"setup", "begin", "main-begin", "marker-error", "uuid", "lock-zero", "lock-null", "control"} {
		t.Run(failure, func(t *testing.T) {
			s := preparationScript(t)
			base := s.handle
			s.handle = func(ctx context.Context, id int, q string, a []driver.NamedValue) ([][]driver.Value, error) {
				switch {
				case failure == "setup" && q == "SET test_limits", failure == "begin" && q == "START TRANSACTION", failure == "control" && id == 2, failure == "main-begin" && id == 1 && q == "START TRANSACTION", failure == "marker-error" && strings.Contains(q, "GET_LOCK"):
					return nil, errors.New("private-control-detail")
				case failure == "uuid" && strings.Contains(q, "IS_USED_LOCK"):
					return [][]driver.Value{{"wrong-server", int64(41)}}, nil
				case strings.HasPrefix(failure, "lock-") && strings.Contains(q, "GET_LOCK"):
					var lock driver.Value = int64(0)
					if failure == "lock-null" {
						lock = nil
					}
					return [][]driver.Value{{int64(41), "server-a", lock}}, nil
				}
				return base(ctx, id, q, a)
			}
			owner := &conn{db: scriptDB(t, s)}
			w := newWriteCanceler(owner, s, 1)
			defer w.Close()
			call, err := w.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer call.Cleanup(false)
			sc, err := owner.db.Conn(call.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = call.Prepare(sc, "SET test_limits")
			if err == nil {
				t.Fatal("admitted failed preparation")
			}
			if strings.Contains(err.Error(), "private-control-detail") {
				t.Fatal("raw control error leaked")
			}
			call.Cleanup(false)
			if owner.db.Stats().InUse != 0 {
				t.Fatal("query leaked")
			}
			if failure == "setup" {
				// The query session's setup statement failed, so it has no
				// transaction to end and gets no more SQL.
				for _, e := range s.snapshot() {
					if e == "1:UNLOCK TABLES" || e == "1:ROLLBACK" {
						t.Errorf("query session got %q after a failed setup statement: %v", e, s.snapshot())
					}
				}
				if owner.db.Stats().OpenConnections != 0 {
					t.Error("query session pooled after a failed setup statement")
				}
			}
		})
	}
}

// TestWritePreparationSessionRefusal runs three protected calls whose setup
// statement fails with error 1231, the session check's rejection. Each call
// returns the session refusal unchanged. The query session gets no SQL after
// the setup statement and is closed. The control session is rolled back,
// reset and returned to its pool, so all three calls share it, and no KILL is
// sent.
func TestWritePreparationSessionRefusal(t *testing.T) {
	s := preparationScript(t)
	base := s.handle
	s.handle = func(ctx context.Context, id int, q string, a []driver.NamedValue) ([][]driver.Value, error) {
		if q == "SET test_limits" {
			return nil, &gomysql.MySQLError{Number: 1231, SQLState: [5]byte{'4', '2', '0', '0', '0'},
				Message: "Variable 'time_zone' can't be set to the value of 'NULL'"}
		}
		return base(ctx, id, q, a)
	}
	owner := &conn{db: scriptDB(t, s)}
	w := newWriteCanceler(owner, s, 1)
	defer w.Close()
	const calls = 3
	for i := range calls {
		call, err := w.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		sc, err := owner.db.Conn(call.Context())
		if err != nil {
			call.Cleanup(false)
			t.Fatal(err)
		}
		err = call.Prepare(sc, "SET test_limits")
		r := call.Cleanup(false)
		assertRefusal(t, err)
		if strings.Contains(err.Error(), "could not prepare") || strings.Contains(err.Error(), "time_zone") {
			t.Fatalf("call %d: refusal = %q", i+1, err)
		}
		if r.Err != nil || r.Committed {
			t.Fatalf("call %d: cleanup = %+v", i+1, r)
		}
		if st := owner.db.Stats(); st.OpenConnections != 0 || st.InUse != 0 {
			t.Fatalf("call %d: query pool %+v; want the query session closed", i+1, st)
		}
		if st := w.control.Stats(); st.OpenConnections != 1 || st.InUse != 0 || st.Idle != 1 {
			t.Fatalf("call %d: control pool %+v; want one idle session", i+1, st)
		}
	}
	events := s.snapshot()
	s.mu.Lock()
	opened := s.next
	s.mu.Unlock()
	if opened != calls+1 {
		t.Fatalf("opened %d sessions, want %d query sessions and one control session: %v", opened, calls, events)
	}
	// Session 2 is the control session, created by the first call's Prepare
	// after its query session (1). Later query sessions are 3 and 4.
	const control = 2
	var want []string
	for _, query := range []int{1, 3, 4} {
		want = append(want,
			fmt.Sprintf("%d:START TRANSACTION", control),
			fmt.Sprintf("%d:SET test_limits", query),
			fmt.Sprintf("close:%d", query),
			fmt.Sprintf("%d:ROLLBACK", control),
			fmt.Sprintf("%d:SET @qh_released", control))
	}
	if len(events) != len(want) {
		t.Fatalf("events = %v; want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] && !(strings.HasSuffix(want[i], "SET @qh_released") && strings.HasPrefix(events[i], want[i])) {
			t.Fatalf("event %d = %q; want %q\nevents: %v", i, events[i], want[i], events)
		}
	}
	for _, e := range events {
		if strings.Contains(e, "KILL") || e == fmt.Sprintf("close:%d", control) {
			t.Fatalf("refused call sent %q: %v", e, events)
		}
	}
}
func TestWriteCloseDuringPreparation(t *testing.T) {
	s := preparationScript(t)
	entered := make(chan struct{})
	s.connect = func(ctx context.Context) error { close(entered); <-ctx.Done(); return ctx.Err() }
	owner := &conn{db: scriptDB(t, s)}
	w := newWriteCanceler(owner, s, 1)
	call, err := w.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = owner.db.Conn(call.Context()); call.Cleanup(false) }()
	<-entered
	closed := make(chan struct{})
	go func() { w.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel/join preparation")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("preparing call not canceled")
	}
	if _, err := w.Begin(context.Background()); err == nil {
		t.Fatal("registered after Close")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}
func TestWriteControlNoEscalation(t *testing.T) {
	s := preparationScript(t)
	owner := &conn{db: scriptDB(t, s)}
	w := newWriteCanceler(owner, s, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if call, err := w.Begin(ctx); err == nil {
		call.Cleanup(false)
		t.Fatal("registered canceled call")
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if call, err := w.Begin(context.Background()); err == nil {
				call.Cleanup(false)
			}
		}()
	}
	w.Close()
	wg.Wait()
	if len(s.snapshot()) != 0 {
		t.Fatal("preparation-free lifecycle issued SQL")
	}
}
func TestWriteFinishAcknowledgement(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(map[bool]string{false: "rollback", true: "commit"}[commit], func(t *testing.T) {
			s := preparationScript(t)
			base := s.handle
			s.handle = func(ctx context.Context, id int, q string, a []driver.NamedValue) ([][]driver.Value, error) {
				if strings.HasPrefix(q, "SET @qh_released") {
					return nil, errors.New("reset failed")
				}
				return base(ctx, id, q, a)
			}
			owner := &conn{db: scriptDB(t, s)}
			sc, _ := owner.db.Conn(context.Background())
			r := owner.finishContext(context.Background(), sc, commit, true)
			if r.Committed != commit || r.RolledBack == commit || r.Err == nil {
				t.Fatalf("acknowledgement lost: %+v", r)
			}
			sc.Close()
			if owner.db.Stats().OpenConnections != 0 {
				t.Fatal("uncertain reset pooled")
			}
			// finish ends a call session's transaction and sends no reset.
			s.closeErr = func(int) error { return errors.New("close failed") }
			before := len(s.snapshot())
			sc, _ = owner.db.Conn(context.Background())
			err := owner.finish(sc, commit, true)
			dispose(sc)
			if err != nil {
				t.Fatalf("finish = %v", err)
			}
			end := map[bool]string{false: "ROLLBACK", true: "COMMIT"}[commit]
			want := []string{"2:UNLOCK TABLES", "2:" + end, "close:2"}
			if got := s.snapshot()[before:]; !slices.Equal(got, want) {
				t.Fatalf("call session events = %v; want %v", got, want)
			}
			if owner.db.Stats().OpenConnections != 0 {
				t.Fatal("call session pooled")
			}
		})
	}
}

func TestWriteControlCapacity(t *testing.T) {
	s := preparationScript(t)
	owner := &conn{db: scriptDB(t, s)}
	w := newWriteCanceler(owner, s, 1)
	defer w.Close()
	held, err := w.control.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	call, err := w.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer call.Cleanup(false)
	sc, err := owner.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = call.Prepare(sc, "SET test_limits"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("capacity error = %v", err)
	}
	call.Cleanup(false)
	for _, e := range s.snapshot() {
		if strings.Contains(e, "SET test_limits") || strings.Contains(e, "GET_LOCK") {
			t.Fatal("prepared without control capacity")
		}
	}
}
