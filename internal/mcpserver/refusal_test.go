package mcpserver

import (
	"context"
	"net/url"
	"sync"
	"testing"

	"github.com/anderson-0/qh/internal/core"
	"github.com/anderson-0/qh/internal/engine"
	"github.com/anderson-0/qh/internal/qerr"
	"github.com/anderson-0/qh/internal/store"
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

// The session refusal reaches the agent as one connection_failed line with
// its hint, unchanged by redaction, and without the connection's password.
func TestQueryToolSessionRefusal(t *testing.T) {
	registerRefuse.Do(func() { engine.Register(refuseEngine{}) })
	const dsn, password = "refuse://app:p7-synthetic-pw@db.example:3306", "p7-synthetic-pw"
	s, svc := connectSvc(t)
	if _, _, err := svc.CreateConnection(context.Background(), store.DefaultWorkspace, core.ConnInput{
		Name: "legacy", Engine: "qhtest-refuse", DSN: dsn,
	}, true); err != nil {
		t.Fatalf("create: %s", qerr.From(err).Category)
	}
	out, isErr := call(t, s, "query", map[string]any{"source": "legacy", "query": "SELECT 1"})
	if want := "error[connection_failed]: " + sessionRefusalMessage + ". " + sessionRefusalHint; !isErr || out != want {
		t.Errorf("query = %q (isError %v); want %q", out, isErr, want)
	}
	testutil.RequireNoSecret(t, "query", out, dsn, password)
}
