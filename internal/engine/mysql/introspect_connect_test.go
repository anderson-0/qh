package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/anderson-0/qh/internal/qerr"
)

// introspectConn returns a conn over s whose pool holds size sessions.
func introspectConn(t *testing.T, s *scriptConnector, size int) *conn {
	t.Helper()
	db := scriptDB(t, s)
	db.SetMaxOpenConns(size)
	db.SetMaxIdleConns(size)
	return &conn{db: db, flavor: flavorMySQL, dbName: "app"}
}

// TestIntrospectConnectErrors fails the connect of every introspection
// session. The errors match a call's: a connection limit is busy without
// server text, and every other failure is connection_failed exactly as
// connectErr maps it. None is a query error, and no SQL is sent.
func TestIntrospectConnectErrors(t *testing.T) {
	for _, tt := range connectFailures(t) {
		t.Run(tt.name, func(t *testing.T) {
			s := &scriptConnector{connect: func(context.Context) error { return tt.err }}
			_, err := introspectConn(t, s, 5).Introspect(context.Background())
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

// TestIntrospectConnectCanceled cancels the caller while a session connects;
// the connector then reports a connection limit. Introspection returns
// "query canceled", without the server's text.
func TestIntrospectConnectCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &scriptConnector{connect: func(cctx context.Context) error {
		cancel()
		<-cctx.Done()
		return &gomysql.MySQLError{Number: 1040, Message: "Too many connections"}
	}}
	_, err := introspectConn(t, s, 5).Introspect(ctx)
	if e := qerr.From(err); err == nil || e.Category != qerr.QueryError || e.Message != "query canceled" || strings.Contains(err.Error(), "Too many") {
		t.Fatalf("error = %v; want query canceled", err)
	}
}

// TestIntrospectSlotWait holds the only session of the pool, so introspection
// waits for a slot until slotWait passes and returns the slot busy error.
func TestIntrospectSlotWait(t *testing.T) {
	old := slotWait
	slotWait = 50 * time.Millisecond
	t.Cleanup(func() { slotWait = old })
	s := &scriptConnector{}
	c := introspectConn(t, s, 1)
	held, err := c.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	_, err = c.Introspect(context.Background())
	if e := qerr.From(err); err == nil || e.Category != qerr.Busy || e.Message != "all connections to this database are in use" || e.Hint != "Retry shortly" {
		t.Fatalf("error = %v; want the slot busy error", err)
	}
}

// TestIntrospectSmallPool runs introspection on a one-session pool whose
// catalog queries together take longer than slotWait. The queries take turns
// on the session instead of waiting for it, so none is busy, and the session
// goes back to the pool instead of being closed.
func TestIntrospectSmallPool(t *testing.T) {
	old := slotWait
	slotWait = 50 * time.Millisecond
	t.Cleanup(func() { slotWait = old })
	s := &scriptConnector{handle: func(context.Context, int, string, []driver.NamedValue) ([][]driver.Value, error) {
		time.Sleep(30 * time.Millisecond)
		return nil, nil
	}}
	c := introspectConn(t, s, 1)
	if _, err := c.Introspect(context.Background()); err != nil {
		t.Fatalf("Introspect: %v", err)
	}
	events := s.snapshot()
	if len(events) != 4 {
		t.Fatalf("events = %v; want four catalog queries", events)
	}
	for _, e := range events {
		if !strings.HasPrefix(e, "1:SELECT") {
			t.Fatalf("events = %v; want every query on session 1 and no close", events)
		}
	}
	if st := c.db.Stats(); st.OpenConnections != 1 || st.Idle != 1 {
		t.Fatalf("pool %+v; want the session idle in the pool", st)
	}
}
