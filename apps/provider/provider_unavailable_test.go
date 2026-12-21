package provider

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"hanzo.ai/cloud/sdk"
)

type failingConnector struct{ err error }

func (f failingConnector) Connect(context.Context) (driver.Conn, error) { return nil, f.err }
func (f failingConnector) Driver() driver.Driver                        { return failingDriver{} }

type failingDriver struct{}

func (failingDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unused") }

func TestListAndConnectionsReturn503OnTransientStoreOutage(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "proxy_connection_refused",
			err:  fmt.Errorf("failed to connect to `user=cloud database=cloud`: 127.0.0.1:5435 (127.0.0.1): dial error: dial tcp 127.0.0.1:5435: connect: %w", syscall.ECONNREFUSED),
		},
		{
			name: "proxy_unexpected_eof",
			err:  fmt.Errorf("failed to connect to `user=cloud database=cloud`: 127.0.0.1:5435 (127.0.0.1): failed to receive message: %w", io.ErrUnexpectedEOF),
		},
		{
			name: "proxy_connection_reset",
			err:  fmt.Errorf("failed to connect to `user=cloud database=cloud`: 127.0.0.1:5435 (127.0.0.1): read: %w", syscall.ECONNRESET),
		},
		{
			name: "pgx_conn_closed",
			err:  errors.New("conn closed"),
		},
		{
			name: "sql_driver_bad_conn",
			err:  fmt.Errorf("query: %w", driver.ErrBadConn),
		},
		{
			name: "postgres_admin_shutdown",
			err:  errors.New("FATAL: terminating connection due to administrator command (SQLSTATE 57P01)"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := newApp(t, newKMS(t))
			// Swap the mounted store's *sql.DB with one whose connector fails
			// with the exact loopback proxy error observed in production.
			badDB := sql.OpenDB(failingConnector{err: tc.err})
			t.Cleanup(func() { _ = badDB.Close() })
			origDB := mounted.State.store.db
			mounted.State.store.db = badDB
			t.Cleanup(func() { mounted.State.store.db = origDB })

			for _, path := range []string{"/v1/provider", "/v1/provider/github", "/v1/connection"} {
				r := asPerson(t, app, http.MethodGet, path, "hanzo", "z", false, nil)
				body := string(r.Body)
				if r.Code != http.StatusServiceUnavailable {
					t.Fatalf("GET %s status = %d, want 503; body=%s", path, r.Code, body)
				}
				if strings.Contains(body, "127.0.0.1:5435") || strings.Contains(body, "user=cloud") {
					t.Fatalf("GET %s leaked internal DSN/proxy details in error body: %s", path, body)
				}
			}
		})
	}
}

func TestStoreErrKeeps500ForNonTransientErrors(t *testing.T) {
	err := storeErr(&cloud.Service[state]{}, "list", errors.New("corrupt row scan"))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "corrupt row scan") {
		t.Fatalf("unexpected error: %v", err)
	}
}
