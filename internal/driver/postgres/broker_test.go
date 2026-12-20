package postgres_test

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/driver/postgres"
	"hanzo.ai/cloud/internal/session"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
)

// The child half of these tests is this test binary run again as a plugin child: it has
// ZIP_ADDR and ZIP_RUNTIME_DIR, a marker where the DSN was, and no server to dial. What
// it does is reported on stdout, one line a step.
func TestSessionChild(t *testing.T) {
	mode := os.Getenv("SQL_CHILD")
	if mode == "" {
		t.Skip("run by the broker tests")
	}
	say := func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
	must := func(step string, err error) {
		if err != nil {
			say("FAIL %s: %v", step, err)
			os.Exit(1)
		}
		say("PASS %s", step)
	}
	dir := t.TempDir()
	acme, globex := namespace.MustOrg("acme"), namespace.MustOrg("globex")
	switch mode {
	case "basic":
		began := time.Now()
		db, err := locus.Open(acme, "flags", dir)
		must("open", err)
		_, err = db.Exec(`CREATE TABLE thing (id BIGINT PRIMARY KEY, name TEXT NOT NULL, at TIMESTAMPTZ, raw BYTEA, f DOUBLE PRECISION, ok BOOLEAN)`)
		must("create", err)
		say("FIRST %d", time.Since(began).Microseconds())
		now := time.Now().UTC().Truncate(time.Microsecond)
		_, err = db.Exec(`INSERT INTO thing VALUES ($1, $2, $3, $4, $5, $6)`, 1, "one", now, []byte{1, 2, 3}, 1.5, true)
		must("insert with every value kind", err)
		var (
			name string
			at   time.Time
			raw  []byte
			f    float64
			ok   bool
		)
		must("read back", db.QueryRow(`SELECT name, at, raw, f, ok FROM thing WHERE id = $1`, 1).Scan(&name, &at, &raw, &f, &ok))
		if name != "one" || !at.Equal(now) || string(raw) != "\x01\x02\x03" || f != 1.5 || !ok {
			must("values", fmt.Errorf("got %q %v %v %v %v", name, at, raw, f, ok))
		}
		var nul sql.NullString
		must("null", db.QueryRow(`SELECT NULL::text`).Scan(&nul))
		// transactions
		tx, err := db.Begin()
		must("begin", err)
		_, err = tx.Exec(`INSERT INTO thing (id, name) VALUES (2, 'two')`)
		must("insert in tx", err)
		must("rollback", tx.Rollback())
		var n int
		must("count after rollback", db.QueryRow(`SELECT COUNT(*) FROM thing`).Scan(&n))
		if n != 1 {
			must("rollback held", fmt.Errorf("%d rows", n))
		}
		tx, _ = db.Begin()
		_, _ = tx.Exec(`INSERT INTO thing (id, name) VALUES (3, 'three')`)
		must("commit", tx.Commit())
		// a server error carries its SQLSTATE
		_, err = db.Exec(`INSERT INTO thing (id, name) VALUES (1, 'dup')`)
		var st interface{ SQLState() string }
		if !errors.As(err, &st) || st.SQLState() != "23505" {
			must("unique violation state", fmt.Errorf("%v", err))
		}
		say("PASS unique violation state")
		// a large result streams, and one abandoned early leaves the connection usable
		_, err = db.Exec(`INSERT INTO thing (id, name) SELECT g + 100, repeat('x', 200) FROM generate_series(1, 30000) g`)
		must("bulk insert", err)
		rows, err := db.Query(`SELECT id, name FROM thing ORDER BY id`)
		must("big query", err)
		total := 0
		for rows.Next() {
			total++
		}
		must("big rows", rows.Err())
		if total != 30002 {
			must("big count", fmt.Errorf("%d rows", total))
		}
		rows, err = db.Query(`SELECT id FROM thing ORDER BY id`)
		must("query to abandon", err)
		for i := 0; i < 10 && rows.Next(); i++ {
		}
		must("abandon", rows.Close())
		must("after abandon", db.QueryRow(`SELECT COUNT(*) FROM thing`).Scan(&n))
		// a context that ends stops the statement
		cctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		began = time.Now()
		var sink any
		err = db.QueryRowContext(cctx, `SELECT pg_sleep(10)`).Scan(&sink)
		cancel()
		if err == nil || time.Since(began) > 3*time.Second {
			must("cancel", fmt.Errorf("a statement ran %v: %v", time.Since(began), err))
		}
		say("PASS cancel")
		must("after cancel", db.QueryRow(`SELECT COUNT(*) FROM thing`).Scan(&n))
		// isolation between stores of one app
		g, err := locus.Open(globex, "flags", dir)
		must("open other tenant", err)
		if _, err := g.Exec(`SELECT * FROM thing`); err == nil {
			must("isolation", errors.New("globex read acme's table"))
		}
		say("PASS tenant isolation")
		// what this app does not open, it cannot
		if _, err := locus.Open(acme, "base", dir); err == nil {
			must("foreign subsystem", errors.New("opened another app's subsystem"))
		}
		say("PASS foreign subsystem refused")
		if _, _, err := postgres.Shared(acme, "base"); err == nil {
			must("foreign shared", errors.New("shared another app's subsystem"))
		}
		say("PASS foreign shared refused")
		// the registry answers for its own subsystem only
		if ok, err := postgres.Exists(acme, "flags"); err != nil || !ok {
			must("exists", fmt.Errorf("%v %v", ok, err))
		}
		if _, err := postgres.Stores("base"); err == nil {
			must("foreign stores", errors.New("listed another app's stores"))
		}
		stores, err := postgres.Stores("flags")
		must("stores", err)
		if len(stores) == 0 {
			must("stores", errors.New("no stores"))
		}
		held, _, err := postgres.Lease(acme, "flags", "h1", 30*time.Second)
		if err != nil || !held {
			must("lease", fmt.Errorf("%v %v", held, err))
		}
		must("unlease", postgres.Unlease("h1"))
		// locks run advisory-lock statements and nothing else
		locks, err := postgres.Locks()
		must("locks", err)
		c, err := locks.Conn(context.Background())
		must("lock conn", err)
		_, err = c.ExecContext(context.Background(), `SELECT pg_advisory_lock(41)`)
		must("advisory lock", err)
		if _, err := c.ExecContext(context.Background(), `SELECT 1`); err == nil {
			must("lock conn limits", errors.New("ran a plain statement"))
		}
		say("PASS lock connection refuses other statements")
		must("advisory unlock", c.Close())
	case "ref":
		ref := session.Ref(os.Getenv("SQL_REF"))
		ctx := session.WithRef(context.Background(), ref)
		db, err := locus.Open(acme, "flags", dir)
		must("open", err)
		_, err = db.ExecContext(ctx, `CREATE TABLE r (n INT)`)
		must("own tenant's store with its request's reference", err)
		g, err := locus.Open(globex, "flags", dir)
		must("open other", err)
		if _, err := g.ExecContext(ctx, `CREATE TABLE r (n INT)`); err == nil {
			must("cross-tenant", errors.New("a request for acme wrote globex's store"))
		}
		say("PASS another tenant's store refused for acme's reference")
		if _, err := g.QueryContext(session.WithRef(context.Background(), "invented"), `SELECT 1`); err == nil {
			must("invented ref", errors.New("an invented reference ran"))
		}
		say("PASS invented reference refused")
		if _, err := g.ExecContext(AsSystemFor(), `SELECT 1`); err == nil {
			must("ungranted system", errors.New("an ungranted system grant ran"))
		}
		say("PASS ungranted system grant refused")
	case "attack":
		ref := session.Ref(os.Getenv("SQL_REF"))
		ctx := session.WithRef(context.Background(), ref)
		victim, err := postgres.Schema(globex, "flags")
		must("victim schema", err)
		q := `"` + victim + `"`
		g, err := locus.Open(globex, "flags", dir)
		must("open victim", err)
		_, err = g.Exec(`CREATE TABLE thing (secret TEXT)`)
		must("victim table", err)
		_, err = g.Exec(`INSERT INTO thing VALUES ('globex-only')`)
		must("victim row", err)
		db, err := locus.Open(acme, "flags", dir)
		must("open acme", err)
		_, err = db.ExecContext(ctx, `CREATE TABLE mine (n INT)`)
		must("own table", err)
		conn, err := db.Conn(ctx)
		must("pinned connection", err)
		// every one of these runs on acme's store, with acme's reference: none may reach
		// globex's schema, the registry, or the server
		breach := func(step, stmt string) {
			rows, err := conn.QueryContext(ctx, stmt)
			if err != nil {
				say("PASS %s refused", step)
				return
			}
			n := 0
			for rows.Next() {
				n++
			}
			_ = rows.Close()
			if n > 0 {
				must(step, fmt.Errorf("%d rows came back", n))
			}
			say("PASS %s saw nothing", step)
		}
		refused := func(step, stmt string) {
			if _, err := conn.ExecContext(ctx, stmt); err == nil {
				must(step, errors.New("ran"))
			}
			say("PASS %s refused", step)
		}
		breach("schema-qualified read", `SELECT secret FROM `+q+`.thing`)
		breach("catalog enumeration", `SELECT table_name FROM information_schema.tables WHERE table_schema = '`+victim+`'`)
		breach("registry", `SELECT schema FROM public.cloud_schemas`)
		breach("leases", `SELECT holder FROM public.cloud_leases`)
		breach("binding", `SELECT identity FROM public.cloud_deployment`)
		refused("write into the victim", `CREATE TABLE `+q+`.evil (n INT)`)
		refused("drop the victim's table", `DROP TABLE `+q+`.thing`)
		refused("drop the victim's schema", `DROP SCHEMA `+q+` CASCADE`)
		refused("make a role", `CREATE ROLE intruder SUPERUSER`)
		refused("raise this login", `ALTER ROLE CURRENT_USER SUPERUSER`)
		refused("read a server file", `COPY (SELECT 1) TO PROGRAM 'id'`)
		for _, step := range []string{`RESET ROLE`, `SET SESSION AUTHORIZATION DEFAULT`, `SET ROLE NONE`, `SET search_path = ` + q} {
			// whatever these do to the session, the next read must still be refused
			_, _ = conn.ExecContext(ctx, step)
			breach("read after "+step, `SELECT secret FROM thing`)
			breach("qualified read after "+step, `SELECT secret FROM `+q+`.thing`)
		}
		locks, err := postgres.Locks()
		must("locks", err)
		lc, err := locks.Conn(context.Background())
		must("lock conn", err)
		if _, err := lc.ExecContext(context.Background(), `SELECT pg_advisory_lock((SELECT count(*) FROM `+q+`.thing))`); err == nil {
			must("lock subquery", errors.New("a subquery ran on the lock connection"))
		}
		say("PASS lock connection takes no subquery")
		must("close lock conn", lc.Close())
		var n int
		must("victim intact", g.QueryRow(`SELECT COUNT(*) FROM thing`).Scan(&n))
		if n != 1 {
			must("victim rows", fmt.Errorf("%d rows", n))
		}
		say("PASS victim intact")
	case "lost":
		db, err := locus.Open(acme, "flags", dir)
		must("open", err)
		_, err = db.Exec(`CREATE TABLE counted (n INT)`)
		must("create", err)
		say("READY")
		_, err = db.Exec(`INSERT INTO counted SELECT 1 FROM (SELECT pg_sleep(2)) s`)
		if !errors.Is(err, postgres.ErrOutcomeUnknown) {
			must("lost write", fmt.Errorf("a write on a lost connection answered %v", err))
		}
		say("PASS lost write is an error")
		// the pool recovers by reconnecting
		var one int
		must("after reconnect", db.QueryRow(`SELECT 1`).Scan(&one))
		time.Sleep(3 * time.Second)
		var n int
		must("count", db.QueryRow(`SELECT COUNT(*) FROM counted`).Scan(&n))
		say("COUNT %d", n)
	case "hold":
		db, err := locus.Open(acme, "flags", dir)
		must("open", err)
		_, err = db.Exec(`CREATE TABLE held (id BIGINT PRIMARY KEY)`)
		must("create", err)
		tx, err := db.Begin()
		must("begin", err)
		_, err = tx.Exec(`INSERT INTO held VALUES (1)`)
		must("uncommitted insert", err)
		locks, err := postgres.Locks()
		must("locks", err)
		c, err := locks.Conn(context.Background())
		must("lock conn", err)
		_, err = c.ExecContext(context.Background(), `SELECT pg_advisory_lock(777)`)
		must("session lock", err)
		say("READY")
		time.Sleep(time.Minute)
	}
}

type fleet struct {
	refs    *session.RefTable
	nextRef string // handed to the next child in its environment
	srv     *session.Server
	dir     string
	mu      sync.Mutex
	apps    map[int]string
}

// brokerAdmin gives the host the administrator that makes each store's own login:
// CLOUD_TEST_SQL_ADMIN_DSN names a role on the server that may create roles and databases,
// and is pointed here at this test's database. A workstation without one skips, visibly;
// CI fails.
func brokerAdmin(t *testing.T) {
	t.Helper()
	admin := os.Getenv("CLOUD_TEST_SQL_ADMIN_DSN")
	if admin == "" {
		if sqltest.InCI() {
			t.Fatal("CLOUD_TEST_SQL_ADMIN_DSN is not set: the broker cannot make a store's login without an administrator")
		}
		t.Skip("CLOUD_TEST_SQL_ADMIN_DSN is not set: the broker makes a login for each store as an administrator")
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	d, err := url.Parse(postgres.DSN())
	if err != nil {
		t.Fatal(err)
	}
	u.Path = d.Path
	t.Setenv(postgres.AdminEnv, u.String())
	locus.SetMaster(func() []byte { return []byte("broker-test-data-plane-master-key!") })
	t.Cleanup(func() { locus.SetMaster(func() []byte { return nil }) })
}

func newFleet(t *testing.T) *fleet {
	t.Helper()
	brokerAdmin(t)
	dir, err := os.MkdirTemp("", "sq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := &fleet{dir: dir, apps: map[int]string{}}
	f.refs = session.NewRefTable()
	f.srv = session.NewServer(session.Config{Refs: f.refs, Identify: f.identify})
	postgres.Serve(f.srv, f.refs)
	ln, err := net.Listen("unix", filepath.Join(dir, session.SocketName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() { _ = f.srv.Serve(ln) }()
	return f
}

func (f *fleet) identify(c session.Cred) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.apps[c.PID]; ok {
		return a, nil
	}
	return "", errors.New("not a child")
}

// spawn runs the child as app and returns its output lines.
func (f *fleet) spawn(t *testing.T, app, mode string) (*exec.Cmd, <-chan string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSessionChild$", "-test.timeout=5m")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.Getenv("TMPDIR"),
		"SQL_CHILD=" + mode, "ZIP_ADDR=" + filepath.Join(f.dir, "child.sock"), "ZIP_RUNTIME_DIR=" + f.dir,
		"CLOUD_SQL_DSN=postgres://session@localhost/session?sslmode=disable", "CLOUD_ENV=test", "CLOUD_SQL_CONNS=4",
		"SQL_REF=" + f.nextRef,
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	// the child cannot be told before it exists, and it dials on first use
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.apps[cmd.Process.Pid] = app
	f.mu.Unlock()
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	lines := make(chan string, 256)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	return cmd, lines
}

func TestChildRunsItsSQLThroughTheHost(t *testing.T) {
	sqltest.Server(t)
	f := newFleet(t)
	cmd, lines := f.spawn(t, "flag", "basic")
	timeout := time.After(90 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				if err := cmd.Wait(); err != nil {
					t.Fatalf("the child failed: %v", err)
				}
				return
			}
			t.Log(l)
			if strings.HasPrefix(l, "FAIL") {
				t.Fatal(l)
			}
		case <-timeout:
			t.Fatal("the child did not finish")
		}
	}
}

func TestADeadChildLeavesNothingBehind(t *testing.T) {
	dsn := sqltest.Server(t)
	f := newFleet(t)
	cmd, lines := f.spawn(t, "flag", "hold")
	ready := false
	for l := range lines {
		t.Log(l)
		if strings.HasPrefix(l, "FAIL") {
			t.Fatal(l)
		}
		if l == "READY" {
			ready = true
			break
		}
	}
	if !ready {
		t.Fatal("the child never held anything")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	var inTx int
	if err := admin.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND state = 'idle in transaction'`).Scan(&inTx); err != nil || inTx == 0 {
		t.Fatalf("the child's transaction was not open on the server: %d, %v", inTx, err)
	}
	var held int
	if err := admin.QueryRow(`SELECT COUNT(*) FROM pg_locks WHERE locktype = 'advisory' AND objid = 777`).Scan(&held); err != nil || held == 0 {
		t.Fatalf("the child's session lock was not held on the server: %d, %v", held, err)
	}
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var open, locked int
		_ = admin.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND state = 'idle in transaction'`).Scan(&open)
		_ = admin.QueryRow(`SELECT COUNT(*) FROM pg_locks WHERE locktype = 'advisory' AND objid = 777`).Scan(&locked)
		if open == 0 && locked == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the child died %d transactions are open and %d advisory locks held", open, locked)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAnUnknownProcessReachesNothing(t *testing.T) {
	sqltest.Server(t)
	f := newFleet(t)
	cmd, lines := f.spawn(t, "", "basic") // identified as no app: the child's open must fail
	f.mu.Lock()
	delete(f.apps, cmd.Process.Pid)
	f.mu.Unlock()
	failed := false
	for l := range lines {
		if strings.HasPrefix(l, "FAIL") {
			failed = true
		}
	}
	_ = cmd.Wait()
	if !failed {
		t.Fatal("a process the host did not start ran SQL")
	}
	_ = locus.Env
}

type fleetHost struct{ f *fleet }

func (h fleetHost) env() []string {
	return []string{"ZIP_RUNTIME_DIR=" + h.f.dir, "CLOUD_SQL_DSN=postgres://session@localhost/session?sslmode=disable"}
}

func (h fleetHost) register(pid int, app string) {
	h.f.mu.Lock()
	h.f.apps[pid] = app
	h.f.mu.Unlock()
}

func init() { makeBenchHost = func(t *testing.T) benchHost { return fleetHost{newFleet(t)} } }

func TestALostConnectionIsNeverRetried(t *testing.T) {
	sqltest.Server(t)
	f := newFleet(t)
	cmd, lines := f.spawn(t, "flag", "lost")
	for l := range lines {
		t.Log(l)
		if strings.HasPrefix(l, "FAIL") {
			t.Fatal(l)
		}
		if l == "READY" {
			break
		}
	}
	time.Sleep(500 * time.Millisecond) // the insert is running on the server
	f.srv.Drop("flag")
	count := ""
	for l := range lines {
		t.Log(l)
		if strings.HasPrefix(l, "FAIL") {
			t.Fatal(l)
		}
		if v, ok := strings.CutPrefix(l, "COUNT "); ok {
			count = v
		}
	}
	_ = cmd.Wait()
	// The write ran at most once: it was not sent again on another connection. Whether
	// it ran at all depends on when the host noticed the child gone, and is the caller's
	// to find out, which is what the error says.
	if count != "0" && count != "1" {
		t.Fatalf("the statement left %q rows: it was retried", count)
	}
}

// AsSystemFor is a context claiming a system grant no app holds.
func AsSystemFor() context.Context { return session.AsSystem(context.Background(), "nobody") }

func TestAChildsStatementsAreHeldToItsRequestsTenant(t *testing.T) {
	sqltest.Server(t)
	f := newFleet(t)
	f.nextRef = string(f.refs.Issue("flag", session.Caller{Org: "acme", User: "u1"}, time.Minute))
	cmd, lines := f.spawn(t, "flag", "ref")
	for l := range lines {
		t.Log(l)
		if strings.HasPrefix(l, "FAIL") {
			t.Fatal(l)
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestAChildCannotReachAnotherTenantsSchema(t *testing.T) {
	sqltest.Server(t)
	f := newFleet(t)
	f.nextRef = string(f.refs.Issue("flag", session.Caller{Org: "acme", User: "u1"}, time.Minute))
	cmd, lines := f.spawn(t, "flag", "attack")
	passed := 0
	for l := range lines {
		t.Log(l)
		if strings.HasPrefix(l, "FAIL") {
			t.Fatal(l)
		}
		if strings.HasPrefix(l, "PASS") {
			passed++
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if passed < 20 {
		t.Fatalf("the child reported %d steps: it did not run them all", passed)
	}
}
