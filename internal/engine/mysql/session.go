package mysql

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/anderson-0/qh/internal/qerr"
)

// qh reads SQL with fixed lexical rules: MySQL's default quoting, with
// backslash escapes in strings, and an ASCII-compatible client character set.
// The server reads each statement with the session's sql_mode and
// character_set_client. This file defines the sessions whose settings agree
// with qh's rules. The Go rule (supportedSession) and the SQL check
// (sessionCheckSQL) are both built from the two lists below, so they cannot
// drift apart.

// acceptedModes are the sql_mode names that do not change where strings,
// quoted identifiers and comments end. Names are compared exactly, in the
// upper case the server reports. ANSI_QUOTES, NO_BACKSLASH_ESCAPES, the
// composite modes that include them and any other name are not accepted.
var acceptedModes = []string{
	"ALLOW_INVALID_DATES",
	"EMPTY_STRING_IS_NULL",
	"ERROR_FOR_DIVISION_BY_ZERO",
	"HIGH_NOT_PRECEDENCE",
	"IGNORE_BAD_TABLE_OPTIONS",
	"IGNORE_SPACE",
	"INTERPRET_UTF8_AS_UTF8MB4",
	"MYSQL323",
	"MYSQL40",
	"NO_AUTO_CREATE_USER",
	"NO_AUTO_VALUE_ON_ZERO",
	"NO_DIR_IN_CREATE",
	"NO_ENGINE_SUBSTITUTION",
	"NO_FIELD_OPTIONS",
	"NO_KEY_OPTIONS",
	"NO_TABLE_OPTIONS",
	"NO_UNSIGNED_SUBTRACTION",
	"NO_ZERO_DATE",
	"NO_ZERO_IN_DATE",
	"ONLY_FULL_GROUP_BY",
	"PAD_CHAR_TO_FULL_LENGTH",
	"PIPES_AS_CONCAT",
	"REAL_AS_FLOAT",
	"SIMULTANEOUS_ASSIGNMENT",
	"STRICT_ALL_TABLES",
	"STRICT_TRANS_TABLES",
	"TIME_ROUND_FRACTIONAL",
	"TIME_TRUNCATE_FRACTIONAL",
	"TRADITIONAL",
}

// acceptedCharsets are the client character sets in which every byte from
// 0x00 to 0x7F is always one ASCII character, so a backslash, quote or
// backtick byte is never the second byte of a multibyte character.
var acceptedCharsets = []string{"utf8mb4", "utf8mb3", "utf8", "latin1", "ascii"}

// supportedSession reports whether a session with this sql_mode and client
// character set reads SQL the way qh does. The empty mode is accepted.
// Otherwise every comma-separated name must be in acceptedModes, so the empty
// name left by a leading, trailing or doubled comma is refused. The character
// set must be in acceptedCharsets. All comparisons are exact and
// case-sensitive.
func supportedSession(mode, charset string) bool {
	if !slices.Contains(acceptedCharsets, charset) {
		return false
	}
	if mode == "" {
		return true
	}
	for name := range strings.SplitSeq(mode, ",") {
		if !slices.Contains(acceptedModes, name) {
			return false
		}
	}
	return true
}

// sessionCheckSQL returns a SQL expression that applies supportedSession to
// the session that evaluates it. It is true for a supported session and
// false or NULL otherwise.
//
// The expression runs under the very sql_mode and character set it judges,
// so its text avoids everything an accepted mode changes:
//   - no backslashes, double quotes or || (string lexing, PIPES_AS_CONCAT);
//   - no NOT or !, and every operand in parentheses (HIGH_NOT_PRECEDENCE);
//   - no empty string literal (EMPTY_STRING_IS_NULL), so the empty mode is
//     found by comparing CONCAT(',', mode, ',') with ',,';
//   - no space between a function name and "(" (IGNORE_SPACE);
//   - an explicit _utf8mb4 introducer on every string literal, so the
//     connection character set does not change any literal.
//
// Both variables are converted to utf8mb4. The pattern and the character set
// list are matched with utf8mb4_bin, so they are case-sensitive, as in Go.
// The SQL differs from Go only on values a server never reports: under a PAD
// SPACE collation a mode with trailing spaces can equal ',,', and the
// server's $ also matches before a final line break.
func sessionCheckSQL() string {
	mode := "CONVERT(@@SESSION.sql_mode USING utf8mb4)"
	wrapped := "CONCAT(_utf8mb4','," + mode + ",_utf8mb4',')"
	lead := "CONCAT(_utf8mb4','," + mode + ")"
	empty := "((" + wrapped + ") = (_utf8mb4',,'))"
	listed := "((" + lead + " COLLATE utf8mb4_bin) REGEXP (_utf8mb4'^(,(" + strings.Join(acceptedModes, "|") + "))+$'))"
	sets := make([]string, len(acceptedCharsets))
	for i, c := range acceptedCharsets {
		sets[i] = "_utf8mb4'" + c + "'"
	}
	charset := "((CONVERT(@@SESSION.character_set_client USING utf8mb4) COLLATE utf8mb4_bin) IN (" + strings.Join(sets, ",") + "))"
	return "((" + empty + " OR " + listed + ") AND " + charset + ")"
}

// checkedTimeZone returns the time_zone assignment for the setup statement.
// On an unsupported session the CASE yields NULL, which time_zone does not
// accept, so the server rejects the whole SET with error 1231 and changes no
// variable. The setup statement always precedes user SQL, so a refused
// session never runs user SQL, and the check costs no extra round trip.
func checkedTimeZone() string {
	return "time_zone = CASE WHEN " + sessionCheckSQL() + " THEN _utf8mb4'+00:00' END"
}

// probeSQL reads the server version and the two session settings that
// supportedSession judges, in one round trip.
const probeSQL = "SELECT VERSION(), @@SESSION.sql_mode, @@SESSION.character_set_client"

// probeResult is what probeSQL reads from one pooled session.
type probeResult struct {
	version, mode, charset string
}

// probe runs probeSQL on a session from db. It applies no rule; callers
// judge the result with supportedSession. A failure is mapped by connectErr.
func probe(ctx context.Context, db *sql.DB) (probeResult, error) {
	var p probeResult
	if err := db.QueryRowContext(ctx, probeSQL).Scan(&p.version, &p.mode, &p.charset); err != nil {
		return probeResult{}, connectErr(err)
	}
	return p, nil
}

// sessionRefusal is the error for a session that supportedSession or the
// setup check refuses. It has no cause and never includes the session's mode
// or character set, the connection string, SQL or server text.
func sessionRefusal() *qerr.Error {
	return qerr.New(qerr.ConnectionFailed, "the database session's SQL mode or character set is not supported").
		WithHint("qh reads SQL with MySQL's default quoting rules. Remove ANSI_QUOTES, NO_BACKSLASH_ESCAPES, modes that include them (such as ANSI) and modes qh does not recognize from the server's sql_mode, or set a supported sql_mode in the connection string. Use the utf8mb4, utf8mb3, latin1 or ascii client character set")
}

// setupRefused reports whether err from the setup statement is the session
// check's rejection: ER_WRONG_VALUE_FOR_VAR (1231) for the NULL time_zone.
// The other setup assignments are fixed, valid values, so they do not raise
// it.
func setupRefused(err error) bool {
	var me *gomysql.MySQLError
	return errors.As(err, &me) && me.Number == 1231
}

// setupErr maps a failure of the setup statement. Error 1231 becomes the
// session refusal; anything else is classified as any statement error is.
func setupErr(ctx context.Context, err error) error {
	if setupRefused(err) {
		return sessionRefusal()
	}
	return classify(ctx, err)
}
