package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/sdk/locus"
)

type roleProbeDriver struct {
	mu          sync.Mutex
	provisioned bool
	queries     []string
}

func (d *roleProbeDriver) Open(string) (driver.Conn, error) { return &roleProbeConn{d: d}, nil }

type roleProbeConnector struct{ d *roleProbeDriver }

func (c roleProbeConnector) Connect(context.Context) (driver.Conn, error) { return c.d.Open("") }
func (c roleProbeConnector) Driver() driver.Driver                        { return c.d }

type roleProbeConn struct{ d *roleProbeDriver }

func (*roleProbeConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (*roleProbeConn) Close() error                        { return nil }
func (*roleProbeConn) Begin() (driver.Tx, error)           { return &roleProbeTx{}, nil }
func (*roleProbeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &roleProbeTx{}, nil
}

func (c *roleProbeConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.d.mu.Lock()
	c.d.queries = append(c.d.queries, query)
	c.d.mu.Unlock()
	return driver.RowsAffected(0), nil
}

func (c *roleProbeConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.d.mu.Lock()
	c.d.queries = append(c.d.queries, query)
	prov := c.d.provisioned
	c.d.mu.Unlock()

	switch {
	case strings.Contains(query, "SELECT current_user, current_database()"):
		return &roleSliceRows{cols: []string{"current_user", "current_database"}, data: [][]driver.Value{{"cloud", "cloud"}}}, nil
	case strings.Contains(query, "FROM pg_authid"):
		return &roleSliceRows{cols: []string{"ok"}, data: [][]driver.Value{{prov}}}, nil
	case strings.Contains(query, "has_database_privilege"):
		return &roleSliceRows{cols: []string{"has_connect"}, data: [][]driver.Value{{true}}}, nil
	case strings.Contains(query, "FROM pg_class"):
		return &roleSliceRows{cols: []string{"relname", "relkind"}, data: nil}, nil
	case strings.Contains(query, "FROM pg_roles r WHERE r.rolname"):
		return &roleSliceRows{cols: []string{"plain"}, data: [][]driver.Value{{true}}}, nil
	}
	return &roleSliceRows{cols: []string{"ok"}, data: [][]driver.Value{{true}}}, nil
}

type roleProbeTx struct{}

func (*roleProbeTx) Commit() error   { return nil }
func (*roleProbeTx) Rollback() error { return nil }

type roleSliceRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *roleSliceRows) Columns() []string { return r.cols }
func (r *roleSliceRows) Close() error      { return nil }
func (r *roleSliceRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestProvisionRoleSkipsRedundantDDLWhenAlreadyProvisioned(t *testing.T) {
	locus.SetMaster(func() []byte { return []byte("0123456789abcdef0123456789abcdef") })
	t.Cleanup(func() { locus.SetMaster(func() []byte { return nil }) })

	drv := &roleProbeDriver{provisioned: true}
	db := sql.OpenDB(roleProbeConnector{d: drv})
	t.Cleanup(func() { _ = db.Close() })

	s := &server{admin: db}
	s.roles.admin = db

	if err := s.provisionRoleOnce(context.Background(), "s_existing"); err != nil {
		t.Fatalf("provisionRoleOnce(already provisioned): %v", err)
	}
	for _, q := range drv.queries {
		upper := strings.ToUpper(q)
		if strings.Contains(upper, "ALTER ROLE") || strings.Contains(upper, "GRANT ") || strings.Contains(upper, "PG_ADVISORY") || strings.Contains(upper, "CREATE SCHEMA") {
			t.Fatalf("already-provisioned role emitted redundant DDL: %s", q)
		}
	}
	if _, ok := s.roles.ready.Load("s_existing"); !ok {
		t.Fatal("already-provisioned schema was not cached in roles.ready")
	}

	// When not yet provisioned, the full DDL path MUST run.
	drv.mu.Lock()
	drv.provisioned = false
	drv.queries = nil
	drv.mu.Unlock()

	if err := s.provisionRoleOnce(context.Background(), "s_fresh"); err != nil {
		t.Fatalf("provisionRoleOnce(fresh): %v", err)
	}
	var sawAlter, sawGrant bool
	for _, q := range drv.queries {
		upper := strings.ToUpper(q)
		if strings.Contains(upper, "ALTER ROLE") {
			sawAlter = true
		}
		if strings.Contains(upper, "GRANT ") {
			sawGrant = true
		}
	}
	if !sawAlter || !sawGrant {
		t.Fatalf("fresh role provision missing expected DDL (sawAlter=%v sawGrant=%v)", sawAlter, sawGrant)
	}
}
