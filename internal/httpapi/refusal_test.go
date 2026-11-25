package httpapi

import (
	"context"
	"encoding/json"
	"net/url"
	"sync"
	"testing"

	"github.com/anderson-0/qh/internal/engine"
	"github.com/anderson-0/qh/internal/qerr"
	"github.com/anderson-0/qh/internal/testutil"
)

// The MySQL engine's error for a session whose SQL mode or client character
// set it does not support. The engine's own tests pin the same text.
const (
	sessionRefusalMessage = "the database session's SQL mode or character set is not supported"
	sessionRefusalHint    = "qh reads SQL with MySQL's default quoting rules. Remove ANSI_QUOTES, NO_BACKSLASH_ESCAPES, modes that include them (such as ANSI) and modes qh does not recognize from the server's sql_mode, or set a supported sql_mode in the connection string. Use the utf8mb4, utf8mb3, latin1 or ascii client character set"
)

// refuseEngine is a fake engine whose connection strings are
// refuse://user:password@host. It opens and pings without connecting, and
// every query fails with the MySQL engine's session refusal.
type refuseEngine struct{}

var registerRefuse sync.Once

func (refuseEngine) Name() string                           { return "qhtest-refuse" }
func (refuseEngine) Classify(string) (engine.Access, error) { return engine.Read, nil }
func (refuseEngine) ReferencedObjects(string) []string      { return nil }

func (refuseEngine) Inspect(dsn string) (engine.DSNInfo, error) {
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme != "refuse" {
		return engine.DSNInfo{}, qerr.New(qerr.Invalid, "bad refuse connection string")
	}
	return engine.DSNInfo{Host: u.Host, User: u.User.Username(), Redacted: "refuse://" + u.User.Username() + ":***@" + u.Host}, nil
}

func (refuseEngine) Credentials(dsn string) ([]string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, err
	}
	if pw, ok := u.User.Password(); ok {
		return []string{pw}, nil
	}
	return nil, nil
}

func (refuseEngine) Open(context.Context, engine.ConnSpec) (engine.Conn, error) {
	return refuseConn{}, nil
}

type refuseConn struct{}

func (refuseConn) Query(context.Context, string, engine.QueryOpts) (*engine.Result, error) {
	return nil, qerr.New(qerr.ConnectionFailed, sessionRefusalMessage).WithHint(sessionRefusalHint)
}

func (c refuseConn) Explain(ctx context.Context, q string, o engine.QueryOpts) (*engine.Result, error) {
	return c.Query(ctx, q, o)
}

func (refuseConn) Introspect(context.Context) (*engine.Catalog, error) {
	return &engine.Catalog{}, nil
}
func (refuseConn) Ping(context.Context) (string, error) { return "refuse 1", nil }
func (refuseConn) Close() error                         { return nil }

// The session refusal reaches API clients as a 502 connection_failed problem
// whose title is the message and whose detail is the hint, unchanged by
// redaction and without the connection's password, for text and JSON
// requests.
func TestServedSessionRefusal(t *testing.T) {
	registerRefuse.Do(func() { engine.Register(refuseEngine{}) })
	const dsn, password = "refuse://app:p7-synthetic-pw@db.example:3306", "p7-synthetic-pw"
	e := newEnv(t, false, nil)
	r := e.do(t, "POST", "/api/v1/connections", "", map[string]any{"name": "legacy", "engine": "qhtest-refuse", "dsn": dsn})
	if r.status != 201 {
		t.Fatalf("create: status %d", r.status)
	}
	for _, c := range []struct{ name, accept string }{{"text", ""}, {"json", "application/json"}} {
		t.Run(c.name, func(t *testing.T) {
			r := e.do(t, "POST", "/api/v1/connections/legacy/query", "", map[string]any{"query": "SELECT 1"}, "Accept", c.accept)
			var p problemBody
			if err := json.Unmarshal([]byte(r.body), &p); err != nil {
				t.Fatal("the body is not a problem")
			}
			if r.status != 502 || p.Status != 502 || p.Type != "connection_failed" || r.header.Get("Content-Type") != "application/problem+json" {
				t.Errorf("status %d, problem status %d, type %q", r.status, p.Status, p.Type)
			}
			if p.Title != sessionRefusalMessage || p.Detail != sessionRefusalHint {
				t.Errorf("title %q, detail %q; want the refusal's message and hint", p.Title, p.Detail)
			}
			testutil.RequireNoSecret(t, "query body", r.body, dsn, password)
		})
	}
}
