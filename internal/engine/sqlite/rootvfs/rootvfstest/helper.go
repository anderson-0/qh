package rootvfstest

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	msqlite "modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/sqliteuri"
)

// handshake is the helper's first line. It shows that the test binary's
// TestMain called HelperMain: without it, the binary would run its tests
// instead, with -test.run=^$ matching none.
const handshake = "helper"

// helperEnv carries the helper's script, as JSON, to the re-executed test
// binary.
const helperEnv = "QH_ROOTVFS_HELPER"

// HelperTimeout bounds each wait for a helper line or exit.
var HelperTimeout = 30 * time.Second

// Action names what the helper process does.
type Action string

const (
	// ActWrite commits Script.Rows single-row inserts into table t, and into
	// aux.t in the same transaction when Script.Attach is set. It reports
	// "done <rows>".
	ActWrite Action = "write"
	// ActHold takes the lock that Script.Mode names ("shared", "immediate" or
	// "exclusive"), reports "ready", and holds it until Release or Wait.
	// It then rolls back and reports "done".
	ActHold Action = "hold"
	// ActProbe tests Script.Ranges of Script.File (default Script.DB) for
	// locks held by other processes, without opening SQLite. It reports
	// "locks" and one field per range: "-" for none, "R" for a read lock and
	// "W" for a write lock. On Windows the probe briefly takes each range.
	ActProbe Action = "probe"
	// ActCheckpoint runs PRAGMA wal_checkpoint(Script.Mode) and reports
	// "checkpoint <busy> <log> <checkpointed>".
	ActCheckpoint Action = "checkpoint"
	// ActCrash sets cache_size=5, begins a transaction and inserts
	// Script.Rows rows of 4 KiB, so dirty pages spill to the files. It then
	// reports "ready" and waits to be killed. Release or Wait makes it exit
	// at once without ending the transaction.
	ActCrash Action = "crash"
)

// Script is one helper run. The helper reports on lines of its own. A failure
// ends the run with "rc <code>", the primary result code of an SQLite error,
// or "error <text>" for anything else.
type Script struct {
	Action   Action
	DB       string        // absolute database path, opened with the default VFS
	ReadOnly bool          // open with mode=ro
	Journal  string        // journal_mode to set first, such as "wal" or "delete"
	Attach   string        // a second database, attached as aux
	Mode     string        // ActHold: lock; ActCheckpoint: checkpoint mode
	Rows     int           // ActWrite and ActCrash
	Busy     time.Duration // busy_timeout
	Retry    bool          // ActWrite: retry SQLITE_BUSY and SQLITE_LOCKED until each commit succeeds
	File     string        // ActProbe: file to probe; default DB
	Ranges   []LockRange   // ActProbe
}

// LockRange is a byte range of a database or -shm file.
type LockRange struct {
	Start, Len int64
}

// MainLockRanges are the PENDING, RESERVED and SHARED ranges of a database
// file, in that order.
var MainLockRanges = []LockRange{
	{0x40000000, 1},
	{0x40000001, 1},
	{0x40000002, 510},
}

// ShmLockRanges are the eight WAL lock bytes of a -shm file (120 to 127)
// followed by the DMS byte (128).
var ShmLockRanges = func() []LockRange {
	r := make([]LockRange, 0, 9)
	for b := int64(120); b <= 128; b++ {
		r = append(r, LockRange{b, 1})
	}
	return r
}()

// HelperMain runs the helper when the test binary was started by StartHelper,
// and exits. Otherwise it returns at once. Call it first in TestMain:
//
//	func TestMain(m *testing.M) {
//		rootvfstest.HelperMain()
//		os.Exit(m.Run())
//	}
func HelperMain() {
	raw, ok := os.LookupEnv(helperEnv)
	if !ok {
		return
	}
	report(handshake)
	var s Script
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		report("error", "script: "+err.Error())
		os.Exit(2)
	}
	if err := runScript(s); err != nil {
		var se *msqlite.Error
		if errors.As(err, &se) {
			report("rc", fmt.Sprint(se.Code()&0xff))
		} else {
			report("error", err.Error())
		}
	}
	os.Exit(0)
}

// report writes one line to the test.
func report(word string, fields ...string) {
	line := strings.Join(append([]string{word}, fields...), " ")
	line = strings.NewReplacer("\n", " ", "\r", " ").Replace(line)
	fmt.Fprintln(os.Stdout, line)
}

// waitRelease blocks until the test releases the helper or closes its input.
func waitRelease() {
	bufio.NewReader(os.Stdin).ReadString('\n')
}

func runScript(s Script) error {
	if s.Action == ActProbe {
		f := s.File
		if f == "" {
			f = s.DB
		}
		marks, err := probe(f, s.Ranges)
		if err != nil {
			return err
		}
		report("locks", marks...)
		return nil
	}
	q := "mode=rw"
	if s.ReadOnly {
		q = "mode=ro"
	}
	db, err := sql.Open("sqlite", sqliteuri.File(s.DB, q))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	run := func(stmt string, args ...any) error {
		_, err := c.ExecContext(ctx, stmt, args...)
		return err
	}
	if err := run(fmt.Sprintf("PRAGMA busy_timeout = %d", s.Busy.Milliseconds())); err != nil {
		return err
	}
	if s.Journal != "" {
		var mode string
		if err := c.QueryRowContext(ctx, "PRAGMA journal_mode = "+s.Journal).Scan(&mode); err != nil {
			return err
		}
		if !strings.EqualFold(mode, s.Journal) {
			return fmt.Errorf("journal_mode is %s, not %s", mode, s.Journal)
		}
	}
	if s.Attach != "" {
		if err := run("ATTACH DATABASE ? AS aux", s.Attach); err != nil {
			return err
		}
	}
	tables := []string{"main.t"}
	if s.Attach != "" {
		tables = append(tables, "aux.t")
	}
	create := func() error {
		for _, tb := range tables {
			if err := run("CREATE TABLE IF NOT EXISTS " + tb + " (id INTEGER PRIMARY KEY, v BLOB)"); err != nil {
				return err
			}
		}
		return nil
	}

	switch s.Action {
	case ActWrite:
		if err := retry(s.Retry, create); err != nil {
			return err
		}
		for range s.Rows {
			err := retry(s.Retry, func() error {
				if err := run("BEGIN IMMEDIATE"); err != nil {
					return err
				}
				for _, tb := range tables {
					if err := run("INSERT INTO " + tb + " (v) VALUES (randomblob(16))"); err != nil {
						run("ROLLBACK")
						return err
					}
				}
				if err := run("COMMIT"); err != nil {
					run("ROLLBACK")
					return err
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		report("done", fmt.Sprint(s.Rows))
	case ActHold:
		var err error
		switch s.Mode {
		case "shared":
			if err = run("BEGIN"); err == nil {
				var n int
				err = c.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&n)
			}
		case "immediate":
			err = run("BEGIN IMMEDIATE")
		case "exclusive":
			err = run("BEGIN EXCLUSIVE")
		default:
			return fmt.Errorf("unknown hold mode %q", s.Mode)
		}
		if err != nil {
			return err
		}
		report("ready")
		waitRelease()
		if err := run("ROLLBACK"); err != nil {
			return err
		}
		report("done")
	case ActCheckpoint:
		var busy, log, done int
		if err := c.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+s.Mode+")").Scan(&busy, &log, &done); err != nil {
			return err
		}
		report("checkpoint", fmt.Sprint(busy), fmt.Sprint(log), fmt.Sprint(done))
	case ActCrash:
		if err := run("PRAGMA cache_size = 5"); err != nil {
			return err
		}
		if err := create(); err != nil {
			return err
		}
		if err := run("BEGIN IMMEDIATE"); err != nil {
			return err
		}
		for range s.Rows {
			for _, tb := range tables {
				if err := run("INSERT INTO " + tb + " (v) VALUES (randomblob(4096))"); err != nil {
					return err
				}
			}
		}
		report("ready")
		waitRelease()
		os.Exit(0) // leave the transaction open, as a crash would
	default:
		return fmt.Errorf("unknown action %q", s.Action)
	}
	return nil
}

// retry runs f, and while on is set, runs it again after SQLITE_BUSY or
// SQLITE_LOCKED.
func retry(on bool, f func() error) error {
	for {
		err := f()
		var se *msqlite.Error
		if !on || !errors.As(err, &se) || (se.Code()&0xff != lib.SQLITE_BUSY && se.Code()&0xff != lib.SQLITE_LOCKED) {
			return err
		}
		time.Sleep(time.Millisecond)
	}
}

// Helper is a running helper process: the test binary started again, which
// opens databases with SQLite's default VFS only.
type Helper struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan string
	done   chan struct{} // closed once the process has exited
	err    error         // the exit status, valid after done
	stderr bytes.Buffer  // valid after done
}

// StartHelper starts the helper with s. The calling package's TestMain must
// call HelperMain. The process is killed when the test ends, if it still
// runs.
func StartHelper(t testing.TB, s Script) *Helper {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("rootvfstest: helper script: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	h := &Helper{lines: make(chan string, 64), done: make(chan struct{})}
	h.cmd = exec.Command(exe, "-test.run=^$")
	// A race-enabled helper would otherwise wait a second at exit.
	gorace := "atexit_sleep_ms=0"
	if v := os.Getenv("GORACE"); v != "" {
		gorace = v + " " + gorace
	}
	h.cmd.Env = append(os.Environ(), helperEnv+"="+string(raw), "GORACE="+gorace)
	h.cmd.Stderr = &h.stderr
	if h.stdin, err = h.cmd.StdinPipe(); err != nil {
		t.Fatalf("rootvfstest: helper: %v", err)
	}
	stdout, err := h.cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("rootvfstest: helper: %v", err)
	}
	if err := h.cmd.Start(); err != nil {
		t.Fatalf("rootvfstest: helper: %v", err)
	}
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			h.lines <- sc.Text()
		}
		close(h.lines)
		h.err = h.cmd.Wait()
		close(h.done)
	}()
	t.Cleanup(h.stop)
	if line := h.Line(t); line != handshake {
		h.stop()
		t.Fatalf("rootvfstest: the test binary did not start the helper (first line %q); its TestMain must call rootvfstest.HelperMain", line)
	}
	return h
}

// stop kills the helper if it still runs, drops its unread lines and waits
// for it to exit.
func (h *Helper) stop() {
	select {
	case <-h.done:
		return
	default:
	}
	h.cmd.Process.Kill()
	for range h.lines {
	}
	<-h.done
}

// Line returns the helper's next line. It fails t if the helper exits first
// or says nothing within HelperTimeout.
func (h *Helper) Line(t testing.TB) string {
	t.Helper()
	select {
	case line, ok := <-h.lines:
		if !ok {
			<-h.done
			t.Fatalf("rootvfstest: helper exited (%v) without a line; stderr: %s", h.err, h.stderr.String())
		}
		return line
	case <-time.After(HelperTimeout):
		h.stop()
		t.Fatalf("rootvfstest: no helper line within %v; stderr: %s", HelperTimeout, h.stderr.String())
		return ""
	}
}

// Release lets a holding helper continue.
func (h *Helper) Release(t testing.TB) {
	t.Helper()
	if _, err := io.WriteString(h.stdin, "\n"); err != nil {
		t.Fatalf("rootvfstest: release helper: %v", err)
	}
}

// Wait closes the helper's input, which releases a holding helper, and
// returns its remaining lines once it exits. It fails t if the helper does not
// exit within HelperTimeout or exits with an error.
func (h *Helper) Wait(t testing.TB) []string {
	t.Helper()
	h.stdin.Close()
	var rest []string
	timeout := time.After(HelperTimeout)
	for {
		select {
		case line, ok := <-h.lines:
			if ok {
				rest = append(rest, line)
				continue
			}
			<-h.done
			if h.err != nil {
				t.Fatalf("rootvfstest: helper: %v; stderr: %s", h.err, h.stderr.String())
			}
			return rest
		case <-timeout:
			h.stop()
			t.Fatalf("rootvfstest: helper did not exit within %v; stderr: %s", HelperTimeout, h.stderr.String())
			return nil
		}
	}
}

// Kill kills the helper at once (SIGKILL on Unix) and waits for it to exit.
func (h *Helper) Kill() {
	h.stop()
}

// RunHelper runs the helper with s to the end and returns its lines.
func RunHelper(t testing.TB, s Script) []string {
	t.Helper()
	return StartHelper(t, s).Wait(t)
}
