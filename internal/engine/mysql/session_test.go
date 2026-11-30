package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/anderson-0/qh/internal/qerr"
)

// wantAcceptedModes is the accepted sql_mode list, written out separately
// from acceptedModes so that a change to either one fails the tests.
var wantAcceptedModes = []string{
	"ALLOW_INVALID_DATES", "EMPTY_STRING_IS_NULL", "ERROR_FOR_DIVISION_BY_ZERO", "HIGH_NOT_PRECEDENCE",
	"IGNORE_BAD_TABLE_OPTIONS", "IGNORE_SPACE", "INTERPRET_UTF8_AS_UTF8MB4", "MYSQL323", "MYSQL40",
	"NO_AUTO_CREATE_USER", "NO_AUTO_VALUE_ON_ZERO", "NO_DIR_IN_CREATE", "NO_ENGINE_SUBSTITUTION",
	"NO_FIELD_OPTIONS", "NO_KEY_OPTIONS", "NO_TABLE_OPTIONS", "NO_UNSIGNED_SUBTRACTION", "NO_ZERO_DATE",
	"NO_ZERO_IN_DATE", "ONLY_FULL_GROUP_BY", "PAD_CHAR_TO_FULL_LENGTH", "PIPES_AS_CONCAT", "REAL_AS_FLOAT",
	"SIMULTANEOUS_ASSIGNMENT", "STRICT_ALL_TABLES", "STRICT_TRANS_TABLES", "TIME_ROUND_FRACTIONAL",
	"TIME_TRUNCATE_FRACTIONAL", "TRADITIONAL",
}

// wantAcceptedCharsets is the accepted client character set list, written
// out separately from acceptedCharsets.
var wantAcceptedCharsets = []string{"utf8mb4", "utf8mb3", "utf8", "latin1", "ascii"}

// refusedModeNames change how the server reads quotes or backslashes, alone
// or as composites that include ANSI_QUOTES.
var refusedModeNames = []string{"ANSI_QUOTES", "NO_BACKSLASH_ESCAPES", "ANSI", "DB2", "MAXDB", "MSSQL", "ORACLE", "POSTGRESQL"}

// Default sql_mode values reported by the servers qh supports or documents.
const (
	mysql57DefaultMode = "ONLY_FULL_GROUP_BY,STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_AUTO_CREATE_USER,NO_ENGINE_SUBSTITUTION"
	mysql8DefaultMode  = "ONLY_FULL_GROUP_BY,STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION"
	mariaDBDefaultMode = "STRICT_TRANS_TABLES,ERROR_FOR_DIVISION_BY_ZERO,NO_AUTO_CREATE_USER,NO_ENGINE_SUBSTITUTION"
)

// sessionModeCase is one sql_mode value and whether supportedSession accepts
// it under an accepted client character set.
type sessionModeCase struct {
	name string
	mode string
	ok   bool
}

// sessionModeCases is the shared table of sql_mode values. The server tests
// reuse it, so it holds only exact strings and expected results.
//
// Some entries are forms a server never reports: lower case, empty names
// and spaces. The server normalizes a mode when it is set, so a test that
// sets an entry on a session must judge the value it reads back from
// @@SESSION.sql_mode, not the entry's own text.
var sessionModeCases = buildSessionModeCases()

func buildSessionModeCases() []sessionModeCase {
	cases := []sessionModeCase{
		{"empty", "", true},
		{"mysql 5.7 default", mysql57DefaultMode, true},
		{"mysql 8 default", mysql8DefaultMode, true},
		{"mariadb default", mariaDBDefaultMode, true},
		{"mysql 8 traditional with its name", "STRICT_TRANS_TABLES,STRICT_ALL_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,TRADITIONAL,NO_ENGINE_SUBSTITUTION", true},
		{"mysql 8 traditional without its name", "STRICT_TRANS_TABLES,STRICT_ALL_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION", true},
		{"mariadb traditional with its name", "STRICT_TRANS_TABLES,STRICT_ALL_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,TRADITIONAL,NO_AUTO_CREATE_USER,NO_ENGINE_SUBSTITUTION", true},
		{"mariadb traditional without its name", "STRICT_TRANS_TABLES,STRICT_ALL_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_AUTO_CREATE_USER,NO_ENGINE_SUBSTITUTION", true},
		{"expression modes", "PIPES_AS_CONCAT,IGNORE_SPACE,HIGH_NOT_PRECEDENCE", true},
		{"mariadb mysql40 with its member", "MYSQL40,HIGH_NOT_PRECEDENCE", true},
		{"mariadb mysql323 with its member", "MYSQL323,HIGH_NOT_PRECEDENCE", true},
		{"mariadb only modes", "EMPTY_STRING_IS_NULL,SIMULTANEOUS_ASSIGNMENT,TIME_ROUND_FRACTIONAL", true},
		{"ansi members without quotes", "REAL_AS_FLOAT,PIPES_AS_CONCAT,IGNORE_SPACE,ONLY_FULL_GROUP_BY", true},
		{"every accepted name", strings.Join(wantAcceptedModes, ","), true},
		{"default with expression modes", mysql8DefaultMode + ",PIPES_AS_CONCAT,IGNORE_SPACE,HIGH_NOT_PRECEDENCE", true},

		{"mysql 8 ansi with its name", "REAL_AS_FLOAT,PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,ONLY_FULL_GROUP_BY,ANSI", false},
		{"mysql 8 ansi without its name", "REAL_AS_FLOAT,PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,ONLY_FULL_GROUP_BY", false},
		{"mariadb oracle with its name", "PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,ORACLE,NO_KEY_OPTIONS,NO_TABLE_OPTIONS,NO_FIELD_OPTIONS,NO_AUTO_CREATE_USER,SIMULTANEOUS_ASSIGNMENT", false},
		{"mariadb oracle without its name", "PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,NO_KEY_OPTIONS,NO_TABLE_OPTIONS,NO_FIELD_OPTIONS,NO_AUTO_CREATE_USER,SIMULTANEOUS_ASSIGNMENT", false},
		{"mariadb mssql with its name", "PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,MSSQL,NO_KEY_OPTIONS,NO_TABLE_OPTIONS,NO_FIELD_OPTIONS", false},
		{"mariadb db2 with its name", "PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,DB2,NO_KEY_OPTIONS,NO_TABLE_OPTIONS,NO_FIELD_OPTIONS", false},
		{"mariadb postgresql with its name", "PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,POSTGRESQL,NO_KEY_OPTIONS,NO_TABLE_OPTIONS,NO_FIELD_OPTIONS", false},
		{"mariadb maxdb with its name", "PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,MAXDB,NO_KEY_OPTIONS,NO_TABLE_OPTIONS,NO_FIELD_OPTIONS,NO_AUTO_CREATE_USER", false},
		{"composite members without quotes", "PIPES_AS_CONCAT,IGNORE_SPACE,NO_KEY_OPTIONS,NO_TABLE_OPTIONS,NO_FIELD_OPTIONS", true},

		{"unknown name", "FOO", false},
		{"unknown name in a list", "STRICT_TRANS_TABLES,FOO,NO_ENGINE_SUBSTITUTION", false},
		{"accepted name with a suffix", "TRADITIONALX", false},
		{"prefix of an accepted name", "NO_ZERO", false},
		{"two names joined", "NO_ZERO_DATENO_ZERO_IN_DATE", false},
		{"reserved word", "NOT_USED", false},

		{"lower case", "strict_trans_tables", false},
		{"mixed case", "Strict_Trans_Tables", false},
		{"lower case in a list", "STRICT_TRANS_TABLES,pipes_as_concat", false},

		{"only a comma", ",", false},
		{"only commas", ",,", false},
		{"leading comma", ",STRICT_TRANS_TABLES", false},
		{"trailing comma", "STRICT_TRANS_TABLES,", false},
		{"doubled comma", "STRICT_TRANS_TABLES,,NO_ZERO_DATE", false},
		{"leading space", " STRICT_TRANS_TABLES", false},
		{"space after a comma", "STRICT_TRANS_TABLES, NO_ZERO_DATE", false},
		{"trailing line break", "STRICT_TRANS_TABLES\n", false},
	}
	for _, name := range wantAcceptedModes {
		cases = append(cases, sessionModeCase{"accepted " + name, name, true})
	}
	for _, name := range refusedModeNames {
		cases = append(cases,
			sessionModeCase{"refused " + name, name, false},
			sessionModeCase{"refused " + name + " first", name + "," + mariaDBDefaultMode, false},
			sessionModeCase{"refused " + name + " inside", "STRICT_TRANS_TABLES," + name + ",NO_ENGINE_SUBSTITUTION", false},
			sessionModeCase{"refused " + name + " last", mysql8DefaultMode + "," + name, false},
		)
	}
	return cases
}

// sessionCharsetCases is the shared table of client character sets.
//
// As with the modes, some entries are forms a server never reports. The
// server reads UTF8MB4 or Latin1 back in lower case and refuses to set
// "utf8mb4 " or "". A test that sets an entry on a session must judge the
// value it reads back from @@SESSION.character_set_client.
var sessionCharsetCases = []struct {
	charset string
	ok      bool
}{
	{"utf8mb4", true},
	{"utf8mb3", true},
	{"utf8", true},
	{"latin1", true},
	{"ascii", true},
	{"big5", false},
	{"cp932", false},
	{"gb18030", false},
	{"gbk", false},
	{"sjis", false},
	{"binary", false},
	{"gb2312", false},
	{"UTF8MB4", false},
	{"Latin1", false},
	{"utf8mb4 ", false},
	{"", false},
}

func TestSessionAcceptedLists(t *testing.T) {
	sorted := func(s []string) []string { s = slices.Clone(s); slices.Sort(s); return s }
	if len(acceptedModes) != 29 || !slices.Equal(sorted(acceptedModes), sorted(wantAcceptedModes)) {
		t.Errorf("acceptedModes = %v; want the %d names %v", acceptedModes, len(wantAcceptedModes), wantAcceptedModes)
	}
	if len(slices.Compact(sorted(acceptedModes))) != len(acceptedModes) {
		t.Errorf("acceptedModes has duplicates: %v", acceptedModes)
	}
	if !slices.Equal(sorted(acceptedCharsets), sorted(wantAcceptedCharsets)) {
		t.Errorf("acceptedCharsets = %v; want %v", acceptedCharsets, wantAcceptedCharsets)
	}
	for _, name := range refusedModeNames {
		if slices.Contains(acceptedModes, name) {
			t.Errorf("acceptedModes contains %s", name)
		}
	}
	if want := "SELECT VERSION(), @@SESSION.sql_mode, @@SESSION.character_set_client"; probeSQL != want {
		t.Errorf("probeSQL = %q; want %q", probeSQL, want)
	}
}

func TestSupportedSessionModes(t *testing.T) {
	for _, tc := range sessionModeCases {
		t.Run(tc.name, func(t *testing.T) {
			for _, cs := range sessionCharsetCases {
				want := tc.ok && cs.ok
				if got := supportedSession(tc.mode, cs.charset); got != want {
					t.Errorf("supportedSession(%q, %q) = %v; want %v", tc.mode, cs.charset, got, want)
				}
			}
		})
	}
}

func TestSupportedSessionCharsets(t *testing.T) {
	for _, cs := range sessionCharsetCases {
		for _, mode := range []string{"", mysql8DefaultMode, mariaDBDefaultMode} {
			if got := supportedSession(mode, cs.charset); got != cs.ok {
				t.Errorf("supportedSession(%q, %q) = %v; want %v", mode, cs.charset, got, cs.ok)
			}
		}
	}
}

// sessionLiteral matches a string literal with the utf8mb4 introducer.
var sessionLiteral = regexp.MustCompile(`_utf8mb4'([^']*)'`)

// outsideLiterals returns s with every _utf8mb4 literal replaced by a
// placeholder, and the literals' contents. The form checks apply to the
// text outside literals: a mode name such as HIGH_NOT_PRECEDENCE inside the
// regular expression is not the NOT operator.
func outsideLiterals(s string) (string, []string) {
	var lits []string
	for _, m := range sessionLiteral.FindAllStringSubmatch(s, -1) {
		lits = append(lits, m[1])
	}
	return sessionLiteral.ReplaceAllString(s, "LIT"), lits
}

func TestSessionCheckSQLForm(t *testing.T) {
	check := sessionCheckSQL()
	if got, want := checkedTimeZone(), "time_zone = CASE WHEN "+check+" THEN _utf8mb4'+00:00' END"; got != want {
		t.Fatalf("checkedTimeZone() = %q; want %q", got, want)
	}
	for _, name := range wantAcceptedModes {
		if !strings.Contains(check, name) {
			t.Errorf("the check misses %s", name)
		}
	}
	for _, cs := range wantAcceptedCharsets {
		if !strings.Contains(check, "_utf8mb4'"+cs+"'") {
			t.Errorf("the check misses %s", cs)
		}
	}
	// Words that may precede "(" after a space: operators and keywords, never
	// a function name.
	keywords := []string{"AND", "OR", "IN", "REGEXP", "WHEN"}
	spaceParen := regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s+\(`)
	notWord := regexp.MustCompile(`(?i)\bNOT\b`)
	for _, text := range []string{check, checkedTimeZone()} {
		if strings.Contains(text, "''") {
			t.Errorf("text contains '': %s", text)
		}
		outside, lits := outsideLiterals(text)
		if len(lits) == 0 {
			t.Fatalf("no literals found in %s", text)
		}
		for _, lit := range lits {
			if lit == "" || strings.ContainsAny(lit, `\"`) {
				t.Errorf("literal %q is empty or holds a backslash or double quote", lit)
			}
		}
		// Every literal has the introducer, so no quote is left outside them.
		for _, bad := range []string{"'", `\`, `"`, "||", "!"} {
			if strings.Contains(outside, bad) {
				t.Errorf("text outside literals contains %q: %s", bad, outside)
			}
		}
		if notWord.MatchString(outside) {
			t.Errorf("text outside literals uses NOT: %s", outside)
		}
		for _, m := range spaceParen.FindAllStringSubmatch(outside, -1) {
			if !slices.Contains(keywords, m[1]) {
				t.Errorf("space between %s and (: %s", m[1], outside)
			}
		}
		depth := 0
		for _, r := range outside {
			switch r {
			case '(':
				depth++
			case ')':
				depth--
			}
			if depth < 0 {
				t.Fatalf("unbalanced parentheses: %s", outside)
			}
		}
		if depth != 0 {
			t.Fatalf("unbalanced parentheses: %s", outside)
		}
	}
	// Every operand of a comparison or logical operator is in parentheses.
	outside, _ := outsideLiterals(check)
	operator := regexp.MustCompile(`(.) (=|AND|OR|REGEXP|IN) (.)`)
	ops := operator.FindAllStringSubmatch(outside, -1)
	if len(ops) != 5 {
		t.Errorf("found %d operators; want 5: %s", len(ops), outside)
	}
	for _, m := range ops {
		if m[1] != ")" || m[3] != "(" {
			t.Errorf("operand of %s is not in parentheses: %q", m[2], m[0])
		}
	}
}

// TestCheckedTimeZoneText pins the whole assignment: the session variables
// it reads, the conversions and collations, the operators and the CASE. Only
// the mode alternation and the character set list are built from the lists.
func TestCheckedTimeZoneText(t *testing.T) {
	sets := make([]string, len(wantAcceptedCharsets))
	for i, cs := range wantAcceptedCharsets {
		sets[i] = "_utf8mb4'" + cs + "'"
	}
	want := "time_zone = CASE WHEN ((" +
		"((CONCAT(_utf8mb4',',CONVERT(@@SESSION.sql_mode USING utf8mb4),_utf8mb4',')) = (_utf8mb4',,'))" +
		" OR " +
		"((CONCAT(_utf8mb4',',CONVERT(@@SESSION.sql_mode USING utf8mb4)) COLLATE utf8mb4_bin) REGEXP (_utf8mb4'^(,(" +
		strings.Join(wantAcceptedModes, "|") + "))+$'))" +
		") AND " +
		"((CONVERT(@@SESSION.character_set_client USING utf8mb4) COLLATE utf8mb4_bin) IN (" +
		strings.Join(sets, ",") + "))" +
		") THEN _utf8mb4'+00:00' END"
	if got := checkedTimeZone(); got != want {
		t.Fatalf("checkedTimeZone() =\n%s\nwant\n%s", got, want)
	}
}

// sqlRule evaluates the check's parts in Go: the empty-mode comparison, the
// regular expression on CONCAT(',', mode) and the character set list, all
// taken from the generated text.
func sqlRule(t *testing.T) func(mode, charset string) bool {
	t.Helper()
	check := sessionCheckSQL()
	empty := regexp.MustCompile(`\) = \(_utf8mb4'([^']*)'\)`).FindStringSubmatch(check)
	pattern := regexp.MustCompile(`REGEXP \(_utf8mb4'([^']*)'\)`).FindStringSubmatch(check)
	list := regexp.MustCompile(`IN \(((?:_utf8mb4'[^']*',?)+)\)`).FindStringSubmatch(check)
	if empty == nil || pattern == nil || list == nil {
		t.Fatalf("cannot find the parts of the check: %s", check)
	}
	if empty[1] != ",," {
		t.Fatalf("empty-mode literal = %q", empty[1])
	}
	if !strings.HasPrefix(pattern[1], "^") || !strings.HasSuffix(pattern[1], "$") {
		t.Fatalf("pattern is not anchored: %s", pattern[1])
	}
	re := regexp.MustCompile(pattern[1])
	var sets []string
	for _, m := range sessionLiteral.FindAllStringSubmatch(list[1], -1) {
		sets = append(sets, m[1])
	}
	if !slices.Equal(sets, acceptedCharsets) {
		t.Fatalf("character set list = %v", sets)
	}
	return func(mode, charset string) bool {
		modeOK := ","+mode+"," == empty[1] || re.MatchString(","+mode)
		return modeOK && slices.Contains(sets, charset)
	}
}

func TestSessionCheckSQLAgreesWithGo(t *testing.T) {
	rule := sqlRule(t)
	for _, tc := range sessionModeCases {
		for _, cs := range sessionCharsetCases {
			if got, want := rule(tc.mode, cs.charset), supportedSession(tc.mode, cs.charset); got != want {
				t.Errorf("%s, %q: check = %v, supportedSession = %v", tc.name, cs.charset, got, want)
			}
		}
	}
}

const (
	refusalMessage = "the database session's SQL mode or character set is not supported"
	refusalHint    = "qh reads SQL with MySQL's default quoting rules. Remove ANSI_QUOTES, NO_BACKSLASH_ESCAPES, modes that include them (such as ANSI) and modes qh does not recognize from the server's sql_mode, or set a supported sql_mode in the connection string. Use the utf8mb4, utf8mb3, latin1 or ascii client character set"
)

// assertRefusal checks that err is exactly the session refusal.
func assertRefusal(t *testing.T, err error) {
	t.Helper()
	var e *qerr.Error
	if !errors.As(err, &e) {
		t.Fatalf("error = %#v; want a *qerr.Error", err)
	}
	if e.Category != qerr.ConnectionFailed || e.Message != refusalMessage || e.Hint != refusalHint {
		t.Fatalf("refusal = %s, %q, hint %q", e.Category, e.Message, e.Hint)
	}
	if e.Unwrap() != nil || errors.Unwrap(err) != nil || e.UnknownColumn != "" || e.UnknownTable != "" {
		t.Fatalf("refusal carries a cause or details: %#v", e)
	}
	if want := "error[connection_failed]: " + refusalMessage + ". " + refusalHint; err.Error() != want {
		t.Fatalf("Error() = %q; want %q", err.Error(), want)
	}
}

func TestSessionRefusal(t *testing.T) {
	assertRefusal(t, sessionRefusal())
	if sessionRefusal() == sessionRefusal() {
		t.Error("sessionRefusal returns a shared value")
	}
	text := sessionRefusal().Error()
	// The hint names ANSI_QUOTES, NO_BACKSLASH_ESCAPES and ANSI on purpose.
	// No other refused input, no SQL and no connection string appears.
	for _, s := range []string{"DB2", "MAXDB", "MSSQL", "ORACLE", "POSTGRESQL", "FOO", "big5", "cp932", "gb18030", "gbk", "sjis", "binary", "gb2312"} {
		if strings.Contains(text, s) {
			t.Errorf("refusal contains %q", s)
		}
	}
	for _, s := range []string{"SELECT", "SET ", "@@", "time_zone", "CASE", "REGEXP", "_utf8mb4", "tcp(", "://", "@"} {
		if strings.Contains(text, s) {
			t.Errorf("refusal contains %q", s)
		}
	}
}

func TestSetupErr(t *testing.T) {
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	// The server text is synthetic and carries what the refusal must never
	// show: a connection string, a password, SQL and the session's mode.
	refused := &gomysql.MySQLError{Number: 1231, SQLState: [5]byte{'4', '2', '0', '0', '0'},
		Message: "Variable 'time_zone' can't be set to the value of 'NULL' reader:synthetic-pass@tcp(db.example:3306)/app SET SESSION sql_mode=ANSI_QUOTES"}
	for _, tt := range []struct {
		name string
		ctx  context.Context
		err  error
	}{
		{"error 1231", ctx, refused},
		{"wrapped error 1231", ctx, fmt.Errorf("setup: %w", refused)},
		{"joined error 1231", ctx, errors.Join(io.EOF, refused)},
		// The server rejected the setup statement, so the refusal stands even
		// when the caller's context ended meanwhile.
		{"error 1231 after cancellation", canceled, refused},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !setupRefused(tt.err) {
				t.Fatal("setupRefused = false")
			}
			err := setupErr(tt.ctx, tt.err)
			assertRefusal(t, err)
			for _, s := range []string{"synthetic-pass", "db.example", "tcp(", "time_zone", "NULL", "SET SESSION", "sql_mode="} {
				if strings.Contains(err.Error(), s) {
					t.Errorf("refusal contains %q", s)
				}
			}
		})
	}
	for _, tt := range []struct {
		name     string
		ctx      context.Context
		err      error
		category qerr.Category
	}{
		{"syntax error", ctx, &gomysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax"}, qerr.QueryError},
		{"server timeout", ctx, &gomysql.MySQLError{Number: 3024, Message: "maximum statement execution time exceeded"}, qerr.Timeout},
		{"network error", ctx, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}, qerr.ConnectionFailed},
		{"closed socket", ctx, io.EOF, qerr.ConnectionFailed},
		{"canceled", canceled, context.Canceled, qerr.QueryError},
		{"already classified", ctx, qerr.New(qerr.Busy, "all connections to this database are in use"), qerr.Busy},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if setupRefused(tt.err) {
				t.Fatal("setupRefused = true")
			}
			got, want := setupErr(tt.ctx, tt.err), classify(tt.ctx, tt.err)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("setupErr = %#v; want classify's %#v", got, want)
			}
			if c := qerr.From(got).Category; c != tt.category {
				t.Fatalf("category = %s; want %s", c, tt.category)
			}
			if qerr.From(got).Message == refusalMessage {
				t.Fatal("a failure other than 1231 became the refusal")
			}
		})
	}
	if setupRefused(nil) {
		t.Error("setupRefused(nil) = true")
	}
}

// TestPingSessionCheck runs Ping over a scripted session that answers the
// probe. A refused session gives the session refusal, a supported one the
// display version, and a failed probe the connection error from connectErr.
func TestPingSessionCheck(t *testing.T) {
	probeFailure := &gomysql.MySQLError{Number: 1045, Message: "Access denied for user 'reader'"}
	for _, tt := range []struct {
		name    string
		row     []driver.Value
		err     error
		version string // the display version; empty when Ping fails
	}{
		{name: "refused mode", row: []driver.Value{"8.0.40", "ANSI_QUOTES", "utf8mb4"}},
		{name: "refused composite", row: []driver.Value{"10.11.9-MariaDB-ubu2204", "PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,MSSQL", "utf8mb4"}},
		{name: "refused character set", row: []driver.Value{"8.4.3", mysql8DefaultMode, "big5"}},
		{name: "supported MySQL", row: []driver.Value{"8.0.40", mysql8DefaultMode, "utf8mb4"}, version: "MySQL 8.0.40"},
		{name: "supported MariaDB", row: []driver.Value{"11.4.3-MariaDB-ubu2404", mariaDBDefaultMode, "latin1"}, version: "MariaDB 11.4.3"},
		{name: "empty mode", row: []driver.Value{"8.4.3", "", "utf8mb4"}, version: "MySQL 8.4.3"},
		{name: "probe failure", err: probeFailure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &scriptConnector{handle: func(_ context.Context, _ int, q string, _ []driver.NamedValue) ([][]driver.Value, error) {
				if q != probeSQL {
					t.Errorf("unexpected SQL: %q", q)
					return nil, errors.New("unexpected SQL")
				}
				if tt.err != nil {
					return nil, tt.err
				}
				return [][]driver.Value{tt.row}, nil
			}}
			c := &conn{db: scriptDB(t, s)}
			version, err := c.Ping(context.Background())
			if events := s.snapshot(); len(events) != 1 || events[0] != "1:"+probeSQL {
				t.Errorf("events = %v; want the probe alone", events)
			}
			switch {
			case tt.err != nil:
				want := connectErr(tt.err)
				if !reflect.DeepEqual(err, want) || version != "" {
					t.Fatalf("Ping = %q, %#v; want connectErr's %#v", version, err, want)
				}
				if e := qerr.From(err); e.Category != qerr.ConnectionFailed || e.Message == refusalMessage || !errors.Is(err, probeFailure) {
					t.Fatalf("Ping error = %#v", e)
				}
			case tt.version == "":
				if version != "" {
					t.Errorf("Ping version = %q on a refused session", version)
				}
				assertRefusal(t, err)
			default:
				if err != nil || version != tt.version {
					t.Fatalf("Ping = %q, %v; want %q", version, err, tt.version)
				}
			}
		})
	}
}

// TestSessionRefusalTextInRenderingTests requires the MCP and HTTP rendering
// tests, which cannot reach sessionRefusal, to carry its exact message and
// hint.
func TestSessionRefusalTextInRenderingTests(t *testing.T) {
	r := sessionRefusal()
	for _, path := range []string{"../../mcpserver/refusal_test.go", "../../httpapi/refusal_test.go"} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{r.Message, r.Hint} {
			if !strings.Contains(string(b), strconv.Quote(s)) {
				t.Errorf("%s does not hold the refusal text %s", path, strconv.Quote(s))
			}
		}
	}
}
