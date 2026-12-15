package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	ormpool "hanzo.ai/orm/pool"
)

func TestIsTransientConnErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"auth_failure", errors.New("FATAL: password authentication failed for user cloud"), false},
		{"sql_syntax", errors.New("ERROR: relation \"connections\" does not exist"), false},
		{"bad_conn", driver.ErrBadConn, true},
		{"eof", io.EOF, true},
		{"unexpected_eof", io.ErrUnexpectedEOF, true},
		{"net_closed", net.ErrClosed, true},
		{"econnrefused", syscall.ECONNREFUSED, true},
		{"econnreset", syscall.ECONNRESET, true},
		{"epipe", syscall.EPIPE, true},
		{"pgx_refused_msg", errors.New("failed to connect to `user=cloud database=cloud`: 127.0.0.1:5435 (127.0.0.1): dial error: dial tcp 127.0.0.1:5435: connect: connection refused"), true},
		{"pgx_eof_msg", errors.New("failed to connect to `user=cloud database=cloud`: 127.0.0.1:5435 (127.0.0.1): failed to receive message: unexpected EOF"), true},
		{"pgx_reset_msg", errors.New("failed to connect to `user=cloud database=cloud`: 127.0.0.1:5435 (127.0.0.1): failed to receive message: read tcp 127.0.0.1:47650->127.0.0.1:5435: read: connection reset by peer"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientConnErr(tc.err); got != tc.want {
				t.Fatalf("isTransientConnErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

type scriptedConnector struct {
	calls atomic.Int32
	fn    func(attempt int32) (driver.Conn, error)
}

func (s *scriptedConnector) Connect(context.Context) (driver.Conn, error) {
	n := s.calls.Add(1)
	return s.fn(n)
}

func (s *scriptedConnector) Driver() driver.Driver { return scriptedDriver{} }

type scriptedDriver struct{}

func (scriptedDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("scriptedDriver.Open unused")
}

func newTestManagedPool(t *testing.T, sc *scriptedConnector) (*ormpool.Registry, *ormpool.ManagedPool) {
	t.Helper()
	reg, err := ormpool.NewRegistry(ormpool.Config{
		MaxOpenConns:      4,
		MaxIdleConns:      -1,
		ConnMaxIdleTime:   time.Second,
		ConnMaxLifetime:   time.Minute,
		AcquireTimeout:    time.Second,
		MaxWaiters:        16,
		MaxConnsPerTenant: 4,
		IdlePoolTTL:       -1,
		Open: func(ormpool.Key) (*sql.DB, error) {
			return sql.OpenDB(sc), nil
		},
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	key, err := ormpool.KeyFromDSN("postgres://cloud:test@127.0.0.1:5435/cloud?sslmode=disable", "test")
	if err != nil {
		t.Fatalf("key from dsn: %v", err)
	}
	mp, err := reg.Get(key)
	if err != nil {
		t.Fatalf("registry get: %v", err)
	}
	return reg, mp
}

func TestSchemaConnectorRetriesTransientDialErrorsAndReleasesLeases(t *testing.T) {
	prev := sharedConnectBackoffs
	sharedConnectBackoffs = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { sharedConnectBackoffs = prev })

	// Fail all attempts with transient proxy errors (refused -> unexpected EOF -> reset -> refused).
	errs := []error{
		fmt.Errorf("dial tcp 127.0.0.1:5435: connect: %w", syscall.ECONNREFUSED),
		fmt.Errorf("failed to receive message: %w", io.ErrUnexpectedEOF),
		fmt.Errorf("read tcp 127.0.0.1:47650->127.0.0.1:5435: read: %w", syscall.ECONNRESET),
		fmt.Errorf("dial tcp 127.0.0.1:5435: connect: %w", syscall.ECONNREFUSED),
	}
	sc := &scriptedConnector{
		fn: func(attempt int32) (driver.Conn, error) {
			idx := int(attempt-1) % len(errs)
			return nil, errs[idx]
		},
	}
	reg, mp := newTestManagedPool(t, sc)
	conn := &schemaConnector{shared: mp, schema: "s_test", quotedSchema: `"s_test"`}

	_, err := conn.Connect(context.Background())
	if err == nil {
		t.Fatal("expected error after exhausting transient retries")
	}
	wantCalls := int32(1 + len(sharedConnectBackoffs))
	if got := sc.calls.Load(); got != wantCalls {
		t.Fatalf("connect attempts = %d, want %d", got, wantCalls)
	}
	if active := reg.Metrics().TotalActiveLeases; active != 0 {
		t.Fatalf("leaked active leases = %d, want 0", active)
	}
}

func TestSchemaConnectorDoesNotRetryNonTransientErrors(t *testing.T) {
	prev := sharedConnectBackoffs
	sharedConnectBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { sharedConnectBackoffs = prev })

	sc := &scriptedConnector{
		fn: func(int32) (driver.Conn, error) {
			return nil, errors.New("FATAL: password authentication failed")
		},
	}
	reg, mp := newTestManagedPool(t, sc)
	conn := &schemaConnector{shared: mp, schema: "s_test", quotedSchema: `"s_test"`}

	_, err := conn.Connect(context.Background())
	if err == nil {
		t.Fatal("expected auth error")
	}
	if got := sc.calls.Load(); got != 1 {
		t.Fatalf("non-transient error retried: attempts = %d, want 1", got)
	}
	if active := reg.Metrics().TotalActiveLeases; active != 0 {
		t.Fatalf("leaked active leases = %d, want 0", active)
	}
}

func TestSchemaConnectorRespectsContextCancellationDuringRetry(t *testing.T) {
	prev := sharedConnectBackoffs
	sharedConnectBackoffs = []time.Duration{5 * time.Second}
	t.Cleanup(func() { sharedConnectBackoffs = prev })

	ctx, cancel := context.WithCancel(context.Background())
	sc := &scriptedConnector{
		fn: func(attempt int32) (driver.Conn, error) {
			if attempt == 1 {
				go func() {
					time.Sleep(10 * time.Millisecond)
					cancel()
				}()
			}
			return nil, fmt.Errorf("dial tcp 127.0.0.1:5435: connect: %w", syscall.ECONNREFUSED)
		},
	}
	reg, mp := newTestManagedPool(t, sc)
	conn := &schemaConnector{shared: mp, schema: "s_test", quotedSchema: `"s_test"`}

	start := time.Now()
	_, err := conn.Connect(ctx)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed > time.Second {
		t.Fatalf("Connect waited %v despite context cancellation", elapsed)
	}
	if active := reg.Metrics().TotalActiveLeases; active != 0 {
		t.Fatalf("leaked active leases = %d, want 0", active)
	}
}
