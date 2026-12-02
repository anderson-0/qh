//go:build linux || darwin || windows

package rootvfs

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/libc"
	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
	"github.com/anderson-0/qh/internal/sqliteuri"
)

// The cost of the rooted VFS against SQLite's native VFS (spec F10, plan
// D11). TestCostReport runs only with QH_ROOTVFS_COST=1 and prints, per
// scenario and directory depth, the median, p95 and sample count of three
// variants that run in random order in every round, on the same files:
//
//   - native: the default VFS, as qh opens a database without a root;
//   - rooted: this package as shipped, with the held parent;
//   - walk: this package with every name walked through the root, for
//     reference.
//
// Other variables, all optional:
//
//	QH_ROOTVFS_COST_ROUNDS  rounds per cell (7); a cell whose per-round
//	                        medians spread by more than 10 % runs to 15
//	QH_ROOTVFS_COST_OPS     operations per round for reads and commits (2000)
//	QH_ROOTVFS_COST_DEPTHS  directory depths, comma-separated ("1,8")
//	QH_ROOTVFS_COST_ONLY    a regular expression the scenario names must match
//	QH_ROOTVFS_COST_DIR     where the files go (a new temporary directory)
//	QH_ROOTVFS_COST_OUT     a file to write the report to, as Markdown
//
// The Benchmark functions below cover the same scenarios for -cpuprofile.
// Neither runs in CI.

type costVariant string

const (
	costNative costVariant = "native"
	costRooted costVariant = "rooted"
	costWalk   costVariant = "walk"
)

var costVariants = []costVariant{costNative, costRooted, costWalk}

const (
	costRows      = 10000 // rows in the read and commit table
	costTables    = 1000  // tables in the cold-schema database
	costPool      = 4     // the pool size the reads and commits use
	costSpreadMax = 0.10  // per-round median spread that asks for more rounds
	costMaxRounds = 15
)

// costFiles are the files one directory depth's cells share. The depth
// counts the elements of the root-relative name: depth 1 is a database in
// the workspace directory itself, depth 8 is seven directories below it.
type costFiles struct {
	ws       string // the workspace directory (FileRoot)
	rollback string // a database in rollback-journal mode
	wal      string // a database in WAL mode
	schema   string // the cold-schema database, "" unless asked for
}

// costDir returns the directory, depth-1 levels below ws, that holds the
// depth's databases, and creates it.
func costDir(tb testing.TB, ws string, depth int) string {
	tb.Helper()
	dir := ws
	for i := 1; i < depth; i++ {
		dir = filepath.Join(dir, "d"+strconv.Itoa(i))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		tb.Fatal(err)
	}
	return dir
}

// makeCostFiles creates the databases for one depth under base.
func makeCostFiles(tb testing.TB, base string, depth int, schema bool) costFiles {
	tb.Helper()
	ws := filepath.Join(base, "depth"+strconv.Itoa(depth), "ws")
	dir := costDir(tb, ws, depth)
	f := costFiles{
		ws:       ws,
		rollback: filepath.Join(dir, "rollback.db"),
		wal:      filepath.Join(dir, "wal.db"),
	}
	makeCostTable(tb, f.rollback, "delete")
	makeCostTable(tb, f.wal, "wal")
	if schema {
		f.schema = filepath.Join(dir, "schema.db")
		makeCostSchema(tb, f.schema)
	}
	return f
}

// makeCostTable creates a database with costRows rows in t, in the given
// journal mode, through the native VFS.
func makeCostTable(tb testing.TB, path, journal string) {
	tb.Helper()
	db, err := sql.Open("sqlite", sqliteuri.File(path, "mode=rwc"))
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	stmts := []string{
		"PRAGMA journal_mode=" + journal,
		"CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT NOT NULL)",
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ` + strconv.Itoa(costRows) + `)
		 INSERT INTO t SELECT i, printf('%0100d', i) FROM n`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			tb.Fatalf("%s: %v", s, err)
		}
	}
}

// makeCostSchema creates the bench harness's generated 1,000-table schema.
func makeCostSchema(tb testing.TB, path string) {
	tb.Helper()
	db, err := sql.Open("sqlite", sqliteuri.File(path, "mode=rwc"))
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()
	for i := range costTables {
		fk := ""
		if i > 0 {
			fk = fmt.Sprintf(" REFERENCES t_%04d(id)", i-1)
		}
		q := fmt.Sprintf("CREATE TABLE t_%04d (id INTEGER PRIMARY KEY, name TEXT NOT NULL, status TEXT, amount NUMERIC, "+
			"created_at TEXT DEFAULT CURRENT_TIMESTAMP, parent_id INTEGER%s, note TEXT)", i, fk)
		if _, err := tx.Exec(q); err != nil {
			tb.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
}

// costPoolDB is one variant's pool on a database.
type costPoolDB struct {
	*sql.DB
	g *Gen
}

func (p costPoolDB) close() {
	p.DB.Close()
	if p.g != nil {
		p.g.Close()
	}
}

// openCost opens a pool on path as qh's engine does: natively, or through a
// generation rooted at ws. It opens no connection.
func openCost(tb testing.TB, v costVariant, ws, path string, ro bool, size int) costPoolDB {
	tb.Helper()
	q := queryRW
	if ro {
		q = queryRO
	}
	var p costPoolDB
	if v == costNative {
		if _, err := os.Stat(path); err != nil {
			tb.Fatal(err)
		}
		db, err := sql.Open("sqlite", sqliteuri.File(path, q))
		if err != nil {
			tb.Fatal(err)
		}
		p.DB = db
	} else {
		g, err := Open(Config{Root: ws, Path: path, ReadOnly: ro})
		if err != nil {
			tb.Fatal(err)
		}
		g.walkOnly = v == costWalk
		cn, err := g.Connector(g.DSN(q))
		if err != nil {
			g.Close()
			tb.Fatal(err)
		}
		p.DB, p.g = sql.OpenDB(cn), g
	}
	p.SetMaxOpenConns(size)
	p.SetMaxIdleConns(size)
	return p
}

// ping does what the engine's Ping does.
func (p costPoolDB) ping(tb testing.TB) {
	var s string
	if err := p.QueryRow("SELECT sqlite_version()").Scan(&s); err != nil {
		tb.Fatal(err)
	}
}

// pointRead reads one row by its key.
func pointRead(tb testing.TB, db *sql.DB, id int) {
	var s string
	if err := db.QueryRow("SELECT v FROM t WHERE id = ?", id).Scan(&s); err != nil {
		tb.Fatal(err)
	}
}

// costSeq numbers the values commitOne writes. SQLite skips writing a cell
// whose content does not change, and a transaction that writes no page
// commits without a journal or a sync, so every commit writes a new value.
var costSeq atomic.Int64

// commitOne updates one row to a new value in its own transaction.
func commitOne(tb testing.TB, db *sql.DB, id int) {
	if _, err := db.Exec("UPDATE t SET v = printf('%0100d', ?2) WHERE id = ?1", id, costSeq.Add(1)); err != nil {
		tb.Fatal(err)
	}
}

// The engine's introspection queries (introspect.go).
var costSchemaSQL = []string{
	`SELECT m.name, m.type, p.name, p.type, p."notnull", p.dflt_value, p.pk
		FROM sqlite_schema m JOIN pragma_table_info(m.name) p
		WHERE m.type IN ('table', 'view') AND m.name NOT LIKE 'sqlite_%'
		ORDER BY m.name, p.cid`,
	`SELECT m.name, f.id, f."table", f."from", f."to"
		FROM sqlite_schema m JOIN pragma_foreign_key_list(m.name) f
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%'
		ORDER BY m.name, f.id, f.seq`,
	`SELECT m.name, il.name, il."unique", il.origin, ii.name
		FROM sqlite_schema m JOIN pragma_index_list(m.name) il JOIN pragma_index_info(il.name) ii
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%'
		ORDER BY m.name, il.name, ii.seqno`,
}

// introspect runs the introspection queries on one connection and reads
// every row.
func introspect(tb testing.TB, db *sql.DB) {
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		tb.Fatal(err)
	}
	defer c.Close()
	for _, q := range costSchemaSQL {
		rows, err := c.QueryContext(ctx, q)
		if err != nil {
			tb.Fatal(err)
		}
		cols, _ := rows.Columns()
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				tb.Fatal(err)
			}
		}
		if err := rows.Err(); err != nil {
			tb.Fatal(err)
		}
		rows.Close()
	}
}

// costRun is one variant's samples in one round, by label.
type costRun map[string][]time.Duration

// costThreshold is F10's threshold on the median, by sample label.
var costThreshold = map[string]string{"read": "+10 %", "commit": "+20 %", "write": "+20 %", "open": "+2 ms"}

// costScenario is one F10 scenario. run measures ops operations of variant v
// on f; seed fixes the keys it uses, so every variant of a round reads and
// writes the same rows.
type costScenario struct {
	name   string
	ops    func(base int) int
	schema bool // needs the cold-schema database
	run    func(tb testing.TB, v costVariant, f costFiles, ops int, seed uint64) costRun
}

func sameOps(n int) int { return n }

var costScenarios = []costScenario{
	{name: "point read RO pool 4, rollback", ops: sameOps, run: runPointRead(false)},
	{name: "point read RO pool 4, WAL", ops: sameOps, run: runPointRead(true)},
	{name: "single-row commit, rollback", ops: sameOps, run: runCommit(false)},
	{name: "single-row commit, WAL", ops: sameOps, run: runCommit(true)},
	{name: "WAL 3 readers + 1 writer", ops: func(n int) int { return max(n/4, 1) }, run: runMixed},
	{name: "first open (Open + Ping)", ops: func(n int) int { return max(n/10, 1) }, run: runFirstOpen},
	{name: "cold schema, 1000 tables", ops: func(n int) int { return max(n/200, 1) }, schema: true, run: runColdSchema},
}

// costWarm is how many operations run untimed before a timed run.
const costWarm = 50

func runPointRead(wal bool) func(testing.TB, costVariant, costFiles, int, uint64) costRun {
	return func(tb testing.TB, v costVariant, f costFiles, ops int, seed uint64) costRun {
		path := f.rollback
		if wal {
			path = f.wal
		}
		p := openCost(tb, v, f.ws, path, true, costPool)
		defer p.close()
		rng := rand.New(rand.NewPCG(seed, 1))
		for range costWarm {
			pointRead(tb, p.DB, rng.IntN(costRows)+1)
		}
		out := make([]time.Duration, 0, ops)
		runtime.GC()
		for range ops {
			id := rng.IntN(costRows) + 1
			t0 := time.Now()
			pointRead(tb, p.DB, id)
			out = append(out, time.Since(t0))
		}
		return costRun{"read": out}
	}
}

func runCommit(wal bool) func(testing.TB, costVariant, costFiles, int, uint64) costRun {
	return func(tb testing.TB, v costVariant, f costFiles, ops int, seed uint64) costRun {
		path := f.rollback
		if wal {
			path = f.wal
		}
		p := openCost(tb, v, f.ws, path, false, costPool)
		defer p.close()
		rng := rand.New(rand.NewPCG(seed, 2))
		for range costWarm / 5 {
			commitOne(tb, p.DB, rng.IntN(costRows)+1)
		}
		out := make([]time.Duration, 0, ops)
		runtime.GC()
		for range ops {
			id := rng.IntN(costRows) + 1
			t0 := time.Now()
			commitOne(tb, p.DB, id)
			out = append(out, time.Since(t0))
		}
		return costRun{"commit": out}
	}
}

// runMixed runs one writer for ops commits and three readers that read
// until it is done, on the WAL database.
func runMixed(tb testing.TB, v costVariant, f costFiles, ops int, seed uint64) costRun {
	r := openCost(tb, v, f.ws, f.wal, true, costPool)
	defer r.close()
	w := openCost(tb, v, f.ws, f.wal, false, costPool)
	defer w.close()
	pointRead(tb, r.DB, 1)
	commitOne(tb, w.DB, 1)
	runtime.GC()

	var (
		mu    sync.Mutex
		reads []time.Duration
		errs  []error
		wg    sync.WaitGroup
		start = make(chan struct{})
		done  = make(chan struct{})
	)
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(seed, uint64(10+i)))
			var mine []time.Duration
			var s string
			<-start
			for len(mine) == 0 || !isClosed(done) {
				id := rng.IntN(costRows) + 1
				t0 := time.Now()
				err := r.QueryRow("SELECT v FROM t WHERE id = ?", id).Scan(&s)
				mine = append(mine, time.Since(t0))
				if err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					return
				}
			}
			mu.Lock()
			reads = append(reads, mine...)
			mu.Unlock()
		}()
	}
	rng := rand.New(rand.NewPCG(seed, 3))
	writes := make([]time.Duration, 0, ops)
	close(start)
	for range ops {
		id := rng.IntN(costRows) + 1
		t0 := time.Now()
		commitOne(tb, w.DB, id)
		writes = append(writes, time.Since(t0))
	}
	close(done)
	wg.Wait()
	if len(errs) > 0 {
		tb.Fatal(errs[0])
	}
	return costRun{"read": reads, "write": writes}
}

// runFirstOpen opens a new pool and pings it, as the engine's Open does,
// ops times. Closing is not timed.
func runFirstOpen(tb testing.TB, v costVariant, f costFiles, ops int, seed uint64) costRun {
	out := make([]time.Duration, 0, ops)
	runtime.GC()
	for range ops {
		t0 := time.Now()
		p := openCost(tb, v, f.ws, f.rollback, true, costPool)
		p.ping(tb)
		d := time.Since(t0)
		p.close()
		out = append(out, d)
	}
	return costRun{"open": out}
}

// runColdSchema opens a new pool on the 1,000-table database and reads its
// schema with the engine's queries, ops times.
func runColdSchema(tb testing.TB, v costVariant, f costFiles, ops int, seed uint64) costRun {
	out := make([]time.Duration, 0, ops)
	runtime.GC()
	for range ops {
		t0 := time.Now()
		p := openCost(tb, v, f.ws, f.schema, true, costPool)
		introspect(tb, p.DB)
		d := time.Since(t0)
		p.close()
		out = append(out, d)
	}
	return costRun{"schema": out}
}

// costCell gathers one scenario's samples at one depth.
type costCell struct {
	all    map[costVariant]map[string][]time.Duration
	rounds map[costVariant]map[string][]time.Duration // per-round medians
	n      int                                        // rounds run
}

func (c *costCell) add(v costVariant, r costRun) {
	if c.all == nil {
		c.all = map[costVariant]map[string][]time.Duration{}
		c.rounds = map[costVariant]map[string][]time.Duration{}
	}
	if c.all[v] == nil {
		c.all[v] = map[string][]time.Duration{}
		c.rounds[v] = map[string][]time.Duration{}
	}
	for label, s := range r {
		c.all[v][label] = append(c.all[v][label], s...)
		c.rounds[v][label] = append(c.rounds[v][label], quantile(s, 0.5))
	}
}

// spread is the largest spread of per-round medians among the cell's
// variants and labels, relative to their median.
func (c *costCell) spread() float64 {
	worst := 0.0
	for _, byLabel := range c.rounds {
		for _, meds := range byLabel {
			worst = max(worst, relSpread(meds))
		}
	}
	return worst
}

func relSpread(meds []time.Duration) float64 {
	if len(meds) == 0 {
		return 0
	}
	m := quantile(meds, 0.5)
	if m == 0 {
		return 0
	}
	return float64(slices.Max(meds)-slices.Min(meds)) / float64(m)
}

// quantile returns the q-quantile of s (nearest rank).
func quantile(s []time.Duration, q float64) time.Duration {
	if len(s) == 0 {
		return 0
	}
	c := slices.Clone(s)
	slices.Sort(c)
	i := int(q*float64(len(c))+0.5) - 1
	return c[min(max(i, 0), len(c)-1)]
}

func costEnvInt(name string, def int) int {
	if s := os.Getenv(name); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func TestCostReport(t *testing.T) {
	if os.Getenv("QH_ROOTVFS_COST") != "1" {
		t.Skip("set QH_ROOTVFS_COST=1 to measure the cost against the native VFS")
	}
	rounds := costEnvInt("QH_ROOTVFS_COST_ROUNDS", 7)
	ops := costEnvInt("QH_ROOTVFS_COST_OPS", 2000)
	depths := []int{1, 8}
	if s := os.Getenv("QH_ROOTVFS_COST_DEPTHS"); s != "" {
		depths = nil
		for _, f := range strings.Split(s, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(f))
			if err != nil || n < 1 {
				t.Fatalf("QH_ROOTVFS_COST_DEPTHS: bad depth %q", f)
			}
			depths = append(depths, n)
		}
	}
	only := regexp.MustCompile(os.Getenv("QH_ROOTVFS_COST_ONLY"))
	base := os.Getenv("QH_ROOTVFS_COST_DIR")
	if base == "" {
		base = t.TempDir()
	} else {
		var err error
		if base, err = os.MkdirTemp(base, "qhcost-"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(base) })
	}
	seed := uint64(time.Now().UnixNano())
	order := rand.New(rand.NewPCG(seed, 0))

	var b strings.Builder
	fmt.Fprintf(&b, "Go %s, %s/%s, GOMAXPROCS %d, NumCPU %d, files under %s, seed %d, %s\n\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), runtime.NumCPU(), base, seed,
		time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "Rounds %d (up to %d when a cell's per-round medians spread by more than %.0f %%), %d ops per round for reads and commits.\n\n",
		rounds, costMaxRounds, costSpreadMax*100, ops)
	b.WriteString("| Scenario | Depth | Native median / p95 | Rooted median / p95 (Δ) | Walk median / p95 (Δ) | n per variant | Rounds | Spread | Threshold |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|\n")

	needSchema := false
	for _, sc := range costScenarios {
		if sc.schema && only.MatchString(sc.name) {
			needSchema = true
		}
	}
	for _, depth := range depths {
		files := makeCostFiles(t, base, depth, needSchema)
		for _, sc := range costScenarios {
			if !only.MatchString(sc.name) {
				continue
			}
			n := sc.ops(ops)
			var cell costCell
			for cell.n < rounds || (cell.n < costMaxRounds && cell.spread() > costSpreadMax) {
				rs := order.Uint64()
				for _, i := range order.Perm(len(costVariants)) {
					v := costVariants[i]
					cell.add(v, sc.run(t, v, files, n, rs))
				}
				cell.n++
			}
			labels := slices.Sorted(func(yield func(string) bool) {
				for l := range cell.all[costNative] {
					if !yield(l) {
						return
					}
				}
			})
			for _, label := range labels {
				nat := cell.all[costNative][label]
				nm := quantile(nat, 0.5)
				row := fmt.Sprintf("| %s (%s) | %d | %s / %s ", sc.name, label, depth, fmtDur(nm), fmtDur(quantile(nat, 0.95)))
				for _, v := range []costVariant{costRooted, costWalk} {
					s := cell.all[v][label]
					m := quantile(s, 0.5)
					row += fmt.Sprintf("| %s / %s (%s) ", fmtDur(m), fmtDur(quantile(s, 0.95)), fmtDelta(m, nm))
				}
				spread := 0.0
				for _, v := range costVariants {
					spread = max(spread, relSpread(cell.rounds[v][label]))
				}
				th := costThreshold[label]
				if th == "" {
					th = "none"
				}
				row += fmt.Sprintf("| %d / %d / %d | %d | %.1f %% | %s |\n",
					len(nat), len(cell.all[costRooted][label]), len(cell.all[costWalk][label]), cell.n, spread*100, th)
				b.WriteString(row)
				t.Log(strings.TrimSpace(row))
			}
		}
	}
	if out := os.Getenv("QH_ROOTVFS_COST_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Log("\n" + b.String())
}

func fmtDur(d time.Duration) string {
	switch {
	case d >= time.Millisecond:
		return fmt.Sprintf("%.2f ms", float64(d)/float64(time.Millisecond))
	default:
		return fmt.Sprintf("%.1f µs", float64(d)/float64(time.Microsecond))
	}
}

func fmtDelta(m, base time.Duration) string {
	if base == 0 {
		return "n/a"
	}
	pct := (float64(m)/float64(base) - 1) * 100
	return fmt.Sprintf("%+.1f %%, %+.1f µs", pct, float64(m-base)/float64(time.Microsecond))
}

// Benchmarks for profiling, for example:
//
//	go test -run '^$' -bench 'PointRead/rollback' -benchtime 20000x -cpuprofile cpu.out ./internal/engine/sqlite/rootvfs

func benchFiles(b *testing.B, depth int) costFiles {
	b.Helper()
	return makeCostFiles(b, b.TempDir(), depth, false)
}

func BenchmarkPointRead(b *testing.B) {
	for _, mode := range []string{"rollback", "wal"} {
		for _, depth := range []int{1, 8} {
			files := benchFiles(b, depth)
			for _, v := range costVariants {
				b.Run(mode+"/"+string(v)+"/d"+strconv.Itoa(depth), func(b *testing.B) {
					path := files.rollback
					if mode == "wal" {
						path = files.wal
					}
					p := openCost(b, v, files.ws, path, true, costPool)
					defer p.close()
					rng := rand.New(rand.NewPCG(1, 1))
					for range costWarm {
						pointRead(b, p.DB, rng.IntN(costRows)+1)
					}
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						pointRead(b, p.DB, rng.IntN(costRows)+1)
					}
				})
			}
		}
	}
}

func BenchmarkCommit(b *testing.B) {
	for _, mode := range []string{"rollback", "wal"} {
		for _, depth := range []int{1, 8} {
			files := benchFiles(b, depth)
			for _, v := range costVariants {
				b.Run(mode+"/"+string(v)+"/d"+strconv.Itoa(depth), func(b *testing.B) {
					path := files.rollback
					if mode == "wal" {
						path = files.wal
					}
					p := openCost(b, v, files.ws, path, false, costPool)
					defer p.close()
					rng := rand.New(rand.NewPCG(1, 2))
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						commitOne(b, p.DB, rng.IntN(costRows)+1)
					}
				})
			}
		}
	}
}

func BenchmarkFirstOpen(b *testing.B) {
	for _, depth := range []int{1, 8} {
		files := benchFiles(b, depth)
		for _, v := range costVariants {
			b.Run(string(v)+"/d"+strconv.Itoa(depth), func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					p := openCost(b, v, files.ws, files.rollback, true, costPool)
					p.ping(b)
					b.StopTimer()
					p.close()
					b.StartTimer()
				}
			})
		}
	}
}

// BenchmarkAccess calls xAccess directly, as the pager does twice per
// rollback-mode read transaction: for a missing journal and for a missing
// WAL file. native is the default VFS's own unixAccess; rooted and walk are
// this package's callback on a generation whose database is open.
func BenchmarkAccess(b *testing.B) {
	for _, depth := range []int{1, 8} {
		files := benchFiles(b, depth)
		for _, v := range costVariants {
			b.Run(string(v)+"/d"+strconv.Itoa(depth), func(b *testing.B) {
				tls := libc.NewTLS()
				defer tls.Close()
				z, err := libc.CString(files.rollback + "-journal")
				if err != nil {
					b.Fatal(err)
				}
				defer libc.Xfree(tls, z)
				out := tls.Alloc(4)
				defer tls.Free(4)

				pVfs, access := rootvfstest.NativeAccessFunc()
				if v != costNative {
					p := openCost(b, v, files.ws, files.rollback, true, costPool)
					defer p.close()
					p.ping(b)
					pointRead(b, p.DB, 1) // the main file is open, and the parent held
					pVfs = p.g.vfs
					access = vfsAccess
				}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if rc := access(tls, pVfs, z, lib.SQLITE_ACCESS_EXISTS, out); rc != lib.SQLITE_OK {
						b.Fatalf("xAccess: %d", rc)
					}
				}
			})
		}
	}
}
