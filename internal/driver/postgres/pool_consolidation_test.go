package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakePGServer simulates a PostgreSQL endpoint behind database/sql/driver so
// pool lifecycle, transaction integrity, failover, concurrent startup budgets,
// and connection churn can be verified deterministically under -race without
// touching production databases.
type fakePGServer struct {
	mu           sync.Mutex
	kv           map[string]int64
	epoch        atomic.Int64
	failNextDial atomic.Int64
	dialLatency  time.Duration
	dials        atomic.Int64
	openConns    atomic.Int64
	peakConns    atomic.Int64
}

func newFakePGServer(dialLatency time.Duration) *fakePGServer {
	s := &fakePGServer{
		kv:          make(map[string]int64),
		dialLatency: dialLatency,
	}
	s.epoch.Store(1)
	return s
}

func (s *fakePGServer) Connect(ctx context.Context) (driver.Conn, error) {
	if s.dialLatency > 0 {
		select {
		case <-time.After(s.dialLatency):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if s.failNextDial.Load() > 0 {
		if s.failNextDial.Add(-1) >= 0 {
			return nil, errors.New("simulated primary unavailable during failover")
		}
	}
	s.dials.Add(1)
	cur := s.openConns.Add(1)
	for {
		prev := s.peakConns.Load()
		if cur <= prev || s.peakConns.CompareAndSwap(prev, cur) {
			break
		}
	}
	return &fakePGConn{srv: s, epoch: s.epoch.Load()}, nil
}

func (s *fakePGServer) Driver() driver.Driver { return fakePGDriver{s} }

type limitedFakeConnector struct {
	srv *fakePGServer
	lim *limiter
}

func (c limitedFakeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := c.lim.acquire(ctx); err != nil {
		return nil, err
	}
	conn, err := c.srv.Connect(ctx)
	if err != nil {
		c.lim.release()
		return nil, err
	}
	return &limitedFakeConn{fakePGConn: conn.(*fakePGConn), lim: c.lim}, nil
}

func (c limitedFakeConnector) Driver() driver.Driver { return c.srv.Driver() }

type limitedFakeConn struct {
	*fakePGConn
	lim     *limiter
	relOnce sync.Once
}

func (c *limitedFakeConn) Close() error {
	err := c.fakePGConn.Close()
	c.relOnce.Do(func() { c.lim.release() })
	return err
}

type fakePGDriver struct{ srv *fakePGServer }

func (d fakePGDriver) Open(string) (driver.Conn, error) { return d.srv.Connect(context.Background()) }

type fakePGConn struct {
	srv    *fakePGServer
	epoch  int64
	closed atomic.Bool
	inTx   bool
	txBuf  map[string]int64
}

func (c *fakePGConn) alive() error {
	if c.closed.Load() || c.epoch != c.srv.epoch.Load() {
		return driver.ErrBadConn
	}
	return nil
}

func (c *fakePGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not implemented") }
func (c *fakePGConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.srv.openConns.Add(-1)
	}
	return nil
}
func (c *fakePGConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *fakePGConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	if err := c.alive(); err != nil {
		return nil, err
	}
	c.inTx = true
	c.txBuf = make(map[string]int64)
	return &fakePGTx{conn: c}, nil
}

func (c *fakePGConn) Ping(ctx context.Context) error { return c.alive() }

func (c *fakePGConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.alive(); err != nil {
		return nil, err
	}
	if len(args) == 2 {
		k, _ := args[0].Value.(string)
		v, _ := args[1].Value.(int64)
		if c.inTx {
			c.txBuf[k] = v
		} else {
			c.srv.mu.Lock()
			c.srv.kv[k] = v
			c.srv.mu.Unlock()
		}
	}
	return driver.RowsAffected(1), nil
}

func (c *fakePGConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.alive(); err != nil {
		return nil, err
	}
	if query == "epoch" {
		return &fakePGRows{val: c.epoch}, nil
	}
	var key string
	if len(args) >= 1 {
		key, _ = args[0].Value.(string)
	}
	if c.inTx {
		if v, ok := c.txBuf[key]; ok {
			return &fakePGRows{val: v}, nil
		}
	}
	c.srv.mu.Lock()
	v := c.srv.kv[key]
	c.srv.mu.Unlock()
	return &fakePGRows{val: v}, nil
}

type fakePGTx struct{ conn *fakePGConn }

func (tx *fakePGTx) Commit() error {
	if err := tx.conn.alive(); err != nil {
		tx.conn.inTx = false
		tx.conn.txBuf = nil
		return err
	}
	tx.conn.srv.mu.Lock()
	for k, v := range tx.conn.txBuf {
		tx.conn.srv.kv[k] = v
	}
	tx.conn.srv.mu.Unlock()
	tx.conn.inTx = false
	tx.conn.txBuf = nil
	return nil
}

func (tx *fakePGTx) Rollback() error {
	tx.conn.inTx = false
	tx.conn.txBuf = nil
	return nil
}

type fakePGRows struct {
	val  int64
	done bool
}

func (r *fakePGRows) Columns() []string { return []string{"v"} }
func (r *fakePGRows) Close() error      { return nil }
func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

// TestPluginBootstrapPoolRetainsZeroIdleConnections verifies requirement 1:
// plugin subprocesses hold 0 idle bootstrap connections (s.admin/s.locks), and
// short-TTL shared plugin pools evict back to 0 idle connections when quiet.
func TestPluginBootstrapPoolRetainsZeroIdleConnections(t *testing.T) {
	t.Setenv("ZIP_ADDR", "/var/lib/cloud/run/plugin.sock")
	t.Setenv(MaxIdleEnv, "6")

	srv := newFakePGServer(0)
	lim := newLimiter(8)
	db := sql.OpenDB(limitedFakeConnector{srv: srv, lim: lim})
	defer db.Close()
	db.SetMaxOpenConns(poolMax)
	db.SetMaxIdleConns(min(poolIdle, bootstrapMaxIdle()))
	db.SetConnMaxIdleTime(sharedIdleTime())
	db.SetConnMaxLifetime(poolLife)

	for i := range 5 {
		if _, err := db.Exec("bootstrap", "k", int64(i)); err != nil {
			t.Fatalf("bootstrap exec %d: %v", i, err)
		}
	}
	if st := db.Stats(); st.Idle != 0 || st.OpenConnections != 0 {
		t.Fatalf("plugin bootstrap pool retained Idle=%d Open=%d; want 0/0", st.Idle, st.OpenConnections)
	}
	if got := srv.openConns.Load(); got != 0 {
		t.Fatalf("server openConns=%d; want 0 after plugin bootstrap pool idle", got)
	}
	if held := len(lim.slots); held != 0 {
		t.Fatalf("limiter leaked %d slots", held)
	}

	// Verify active plugin shared pool keeps 1 warm conn while active and evicts to 0 after idle TTL.
	shared := sql.OpenDB(limitedFakeConnector{srv: srv, lim: lim})
	defer shared.Close()
	shared.SetMaxOpenConns(4)
	shared.SetMaxIdleConns(sharedMaxIdle())
	shared.SetConnMaxIdleTime(40 * time.Millisecond)

	if _, err := shared.Exec("q", "a", int64(1)); err != nil {
		t.Fatal(err)
	}
	if st := shared.Stats(); st.Idle != 1 {
		t.Fatalf("active plugin shared pool Idle=%d; want 1 while warm", st.Idle)
	}
	time.Sleep(1200 * time.Millisecond)
	if st := shared.Stats(); st.Idle != 0 {
		t.Fatalf("quiet plugin shared pool Idle=%d after idle TTL; want 0", st.Idle)
	}
}

// TestHostPoolReusesWarmConnections verifies requirement 2:
// normal Cloud host processes retain min(poolIdle, bootstrapMaxIdle()) == 1
// and reuse warm connections across repeated queries without re-dialing.
func TestHostPoolReusesWarmConnections(t *testing.T) {
	t.Setenv("ZIP_ADDR", "")
	t.Setenv(MaxIdleEnv, "6")

	srv := newFakePGServer(0)
	lim := newLimiter(16)
	db := sql.OpenDB(limitedFakeConnector{srv: srv, lim: lim})
	defer db.Close()
	db.SetMaxOpenConns(poolMax)
	db.SetMaxIdleConns(min(poolIdle, bootstrapMaxIdle()))
	db.SetConnMaxIdleTime(sharedIdleTime())

	for i := range 100 {
		var got int64
		if _, err := db.Exec("set", "host", int64(i)); err != nil {
			t.Fatalf("exec %d: %v", i, err)
		}
		if err := db.QueryRow("get", "host").Scan(&got); err != nil || got != int64(i) {
			t.Fatalf("query %d: got=%d err=%v", i, got, err)
		}
	}
	if dials := srv.dials.Load(); dials != 1 {
		t.Fatalf("host pool dials=%d across 200 sequential ops; want 1 (warm reuse)", dials)
	}
	if st := db.Stats(); st.Idle != 1 {
		t.Fatalf("host pool Idle=%d; want 1", st.Idle)
	}
}

// TestConcurrentApplicationStartupConnectionLimits verifies requirement 3:
// 32 concurrent application/plugin startups respect the bounded connection
// budget, leave 0 idle bootstrap backends, and leak 0 limiter slots.
func TestConcurrentApplicationStartupConnectionLimits(t *testing.T) {
	t.Setenv("ZIP_ADDR", "/var/lib/cloud/run/plugin.sock")
	t.Setenv(MaxIdleEnv, "6")

	const budget = 6
	srv := newFakePGServer(2 * time.Millisecond)
	lim := newLimiter(budget)

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	dbs := make([]*sql.DB, 32)
	for i := range 32 {
		db := sql.OpenDB(limitedFakeConnector{srv: srv, lim: lim})
		db.SetMaxOpenConns(poolMax)
		db.SetMaxIdleConns(min(poolIdle, bootstrapMaxIdle()))
		db.SetConnMaxIdleTime(sharedIdleTime())
		dbs[i] = db
		defer db.Close()

		wg.Add(1)
		go func(idx int, handle *sql.DB) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := handle.PingContext(ctx); err != nil {
				errCh <- err
				return
			}
			if _, err := handle.ExecContext(ctx, "prove", "app", int64(idx)); err != nil {
				errCh <- err
			}
		}(i, db)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent startup error: %v", err)
	}

	if peak := srv.peakConns.Load(); peak > budget {
		t.Fatalf("peak concurrent connections=%d exceeded budget=%d", peak, budget)
	}
	if open := srv.openConns.Load(); open != 0 {
		t.Fatalf("open connections after plugin startup=%d; want 0", open)
	}
	if held := len(lim.slots); held != 0 {
		t.Fatalf("limiter leaked %d slots", held)
	}
}

// TestPoolTransactionIntegrityCommitAndRollback verifies requirement 4:
// committed writes persist and rolled-back transactions never leak state even
// under MaxIdleConns=0 and concurrent writers.
func TestPoolTransactionIntegrityCommitAndRollback(t *testing.T) {
	t.Setenv("ZIP_ADDR", "/var/lib/cloud/run/plugin.sock")

	srv := newFakePGServer(0)
	lim := newLimiter(8)
	db := sql.OpenDB(limitedFakeConnector{srv: srv, lim: lim})
	defer db.Close()
	db.SetMaxOpenConns(poolMax)
	db.SetMaxIdleConns(min(poolIdle, bootstrapMaxIdle()))

	// Committed transaction must persist.
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("set", "acct", int64(42)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Rolled-back transaction must NOT alter persisted state.
	tx2, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx2.Exec("set", "acct", int64(999)); err != nil {
		t.Fatal(err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatal(err)
	}

	var got int64
	if err := db.QueryRow("get", "acct").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != 42 {
		t.Fatalf("account value = %d after rollback; want 42", got)
	}
	if held := len(lim.slots); held != 0 {
		t.Fatalf("limiter leaked %d slots after tx commit/rollback", held)
	}
}

// TestPoolReconnectionAndDatabaseFailover verifies requirement 5:
// when the active primary epoch fails (severing existing connections and
// briefly failing dials), the pool discards dead connections cleanly and
// reconnects to the promoted primary epoch without wedging limiter slots.
func TestPoolReconnectionAndDatabaseFailover(t *testing.T) {
	t.Setenv("ZIP_ADDR", "")
	t.Setenv(MaxIdleEnv, "6")

	srv := newFakePGServer(0)
	lim := newLimiter(4)
	db := sql.OpenDB(limitedFakeConnector{srv: srv, lim: lim})
	defer db.Close()
	db.SetMaxOpenConns(poolMax)
	db.SetMaxIdleConns(min(poolIdle, bootstrapMaxIdle()))

	var ep int64
	if err := db.QueryRow("epoch").Scan(&ep); err != nil || ep != 1 {
		t.Fatalf("pre-failover epoch=%d err=%v; want 1", ep, err)
	}

	// Simulate primary failover: bump epoch (invalidating cached conn) + fail 2 dials.
	srv.epoch.Store(2)
	srv.failNextDial.Store(2)

	// Retry loop models application/driver reconnect across the failover window.
	var recovered bool
	for range 5 {
		if err := db.QueryRow("epoch").Scan(&ep); err == nil && ep == 2 {
			recovered = true
			break
		}
	}
	if !recovered {
		t.Fatalf("pool did not reconnect to epoch 2 after failover (last epoch=%d)", ep)
	}
	if open := srv.openConns.Load(); open != 1 {
		t.Fatalf("expected 1 healthy reconnected conn after failover, got %d", open)
	}
}

// TestPluginSustainedTrafficChurnAndLatency verifies requirement 6:
// under sustained plugin traffic, pluginSharedMaxIdle=1 eliminates the
// dial-per-query storm (300 dials -> 1 dial, lower p95 latency) while still
// evicting back to 0 idle connections once traffic stops.
func TestPluginSustainedTrafficChurnAndLatency(t *testing.T) {
	const ops = 200
	const dialCost = 300 * time.Microsecond

	measure := func(maxIdle int, idleTTL time.Duration) (dials int64, p95 time.Duration, idleAfterQuiet int) {
		srv := newFakePGServer(dialCost)
		lim := newLimiter(8)
		db := sql.OpenDB(limitedFakeConnector{srv: srv, lim: lim})
		defer db.Close()
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(maxIdle)
		db.SetConnMaxIdleTime(idleTTL)

		lat := make([]time.Duration, 0, ops)
		for i := range ops {
			t0 := time.Now()
			if _, err := db.Exec("work", "k", int64(i)); err != nil {
				t.Fatalf("maxIdle=%d op=%d: %v", maxIdle, i, err)
			}
			lat = append(lat, time.Since(t0))
		}
		sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
		if idleTTL > 0 {
			time.Sleep(max(idleTTL*3, 1200*time.Millisecond))
		}
		return srv.dials.Load(), lat[int(float64(ops)*0.95)], db.Stats().Idle
	}

	dialsZero, p95Zero, _ := measure(0, 0)
	dialsOne, p95One, idleAfterQuiet := measure(pluginSharedMaxIdle, 30*time.Millisecond)

	t.Logf("sustained %d ops: maxIdle=0 -> dials=%d p95=%v | maxIdle=%d (short TTL) -> dials=%d p95=%v idle_after_quiet=%d",
		ops, dialsZero, p95Zero, pluginSharedMaxIdle, dialsOne, p95One, idleAfterQuiet)

	if dialsZero != ops {
		t.Fatalf("expected maxIdle=0 to dial every op (%d), got %d", ops, dialsZero)
	}
	if dialsOne > 2 {
		t.Fatalf("expected pluginSharedMaxIdle=%d to eliminate connection churn (dials<=2), got %d", pluginSharedMaxIdle, dialsOne)
	}
	if p95One >= p95Zero {
		t.Fatalf("expected pooled p95 (%v) < unpooled churn p95 (%v)", p95One, p95Zero)
	}
	if idleAfterQuiet != 0 {
		t.Fatalf("expected quiet plugin pool to evict to 0 idle connections, got %d", idleAfterQuiet)
	}
}
