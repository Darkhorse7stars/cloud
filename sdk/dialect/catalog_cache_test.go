package dialect

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"sync"
	"testing"
)

// countingPGDriver is an in-memory PostgreSQL-typed database/sql driver that
// records every SQL query executed and simulates pg_catalog responses so
// Migrate's per-tx catalog cache can be tested deterministically with -race
// and no external database.
type countingPGDriver struct {
	mu      sync.Mutex
	tables  map[string]string   // relname -> relkind ('r', 'v', 'p')
	columns map[string][]string // relname -> []attname
	queries []string
}

func newCountingPGDriver() *countingPGDriver {
	return &countingPGDriver{
		tables:  map[string]string{},
		columns: map[string][]string{},
	}
}

func (d *countingPGDriver) Open(string) (driver.Conn, error) {
	return &countingPGConn{d: d}, nil
}

func (d *countingPGDriver) record(q string) {
	d.mu.Lock()
	d.queries = append(d.queries, q)
	d.mu.Unlock()
}

func (d *countingPGDriver) countCatalogQueries() (snapshot, perTable, singleCol, singleTbl, infoSchema int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, q := range d.queries {
		switch {
		case strings.Contains(q, "information_schema"):
			infoSchema++
		case strings.Contains(q, "LEFT JOIN pg_catalog.pg_attribute"):
			snapshot++
		case strings.Contains(q, "SELECT a.attname"):
			perTable++
		case strings.Contains(q, "FROM pg_catalog.pg_attribute"):
			singleCol++
		case strings.Contains(q, "FROM pg_catalog.pg_class"):
			singleTbl++
		}
	}
	return
}

type countingPGConn struct{ d *countingPGDriver }

func (c *countingPGConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *countingPGConn) Close() error                        { return nil }
func (c *countingPGConn) Begin() (driver.Tx, error)           { return &countingPGTx{}, nil }
func (c *countingPGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &countingPGTx{}, nil
}

func (c *countingPGConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.d.record(query)
	return driver.RowsAffected(0), nil
}

func (c *countingPGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.d.record(query)
	c.d.mu.Lock()
	defer c.d.mu.Unlock()

	switch {
	case strings.Contains(query, "LEFT JOIN pg_catalog.pg_attribute"):
		var data [][]driver.Value
		for rel, kind := range c.d.tables {
			cols := c.d.columns[rel]
			if len(cols) == 0 {
				data = append(data, []driver.Value{rel, kind, ""})
				continue
			}
			for _, col := range cols {
				data = append(data, []driver.Value{rel, kind, col})
			}
		}
		return &sliceRows{cols: []string{"relname", "relkind", "attname"}, data: data}, nil

	case strings.Contains(query, "SELECT a.attname"):
		tbl := args[0].Value.(string)
		var data [][]driver.Value
		for _, col := range c.d.columns[tbl] {
			data = append(data, []driver.Value{col})
		}
		return &sliceRows{cols: []string{"attname"}, data: data}, nil

	case strings.Contains(query, "FROM pg_catalog.pg_attribute"):
		tbl, col := args[0].Value.(string), args[1].Value.(string)
		n := int64(0)
		for _, existing := range c.d.columns[tbl] {
			if existing == col {
				n = 1
				break
			}
		}
		return &sliceRows{cols: []string{"count"}, data: [][]driver.Value{{n}}}, nil

	case strings.Contains(query, "FROM pg_catalog.pg_class"):
		tbl := args[0].Value.(string)
		n := int64(0)
		if k := c.d.tables[tbl]; k == "r" || k == "p" {
			n = 1
		}
		return &sliceRows{cols: []string{"count"}, data: [][]driver.Value{{n}}}, nil
	}
	return &sliceRows{cols: []string{"count"}, data: [][]driver.Value{{int64(0)}}}, nil
}

type countingPGTx struct{}

func (*countingPGTx) Commit() error   { return nil }
func (*countingPGTx) Rollback() error { return nil }

type sliceRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *sliceRows) Columns() []string { return r.cols }
func (r *sliceRows) Close() error      { return nil }
func (r *sliceRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

type countingConnector struct{ d *countingPGDriver }

func (c countingConnector) Connect(context.Context) (driver.Conn, error) { return c.d.Open("") }
func (c countingConnector) Driver() driver.Driver                        { return c.d }

func TestMigrateCachesCatalogAndNeverQueriesInformationSchema(t *testing.T) {
	drv := newCountingPGDriver()
	Server(drv)
	drv.tables["agents"] = "r"
	drv.columns["agents"] = []string{"id", "org", "name", "model", "status", "parent", "group_id", "layer"}
	drv.tables["agent_runs"] = "r"
	drv.columns["agent_runs"] = []string{"id", "org", "agent_name", "status", "trace_id"}
	drv.tables["v_summary"] = "v"
	drv.columns["v_summary"] = []string{"id"}

	db := sql.OpenDB(countingConnector{d: drv})
	t.Cleanup(func() { _ = db.Close() })

	d := Of(db)
	if !d.Postgres() {
		t.Fatal("expected Postgres dialect for registered countingPGDriver")
	}

	ctx := context.Background()
	var capturedTx *sql.Tx
	err := d.Migrate(ctx, db, func(tx *sql.Tx) error {
		capturedTx = tx
		// 1. 13 column checks + 3 table checks against existing tables must execute
		//    EXACTLY ONE pg_catalog snapshot query total.
		for _, col := range drv.columns["agents"] {
			ok, err := d.HasColumn(ctx, tx, "agents", col)
			if err != nil || !ok {
				t.Fatalf("HasColumn(agents, %s) = %v, %v; want true", col, ok, err)
			}
		}
		for _, col := range drv.columns["agent_runs"] {
			ok, err := d.HasColumn(ctx, tx, "agent_runs", col)
			if err != nil || !ok {
				t.Fatalf("HasColumn(agent_runs, %s) = %v, %v; want true", col, ok, err)
			}
		}
		if ok, err := d.HasTable(ctx, tx, "agents"); err != nil || !ok {
			t.Fatalf("HasTable(agents) = %v, %v; want true", ok, err)
		}
		if ok, err := d.HasTable(ctx, tx, "agent_runs"); err != nil || !ok {
			t.Fatalf("HasTable(agent_runs) = %v, %v; want true", ok, err)
		}
		// Views are not base tables.
		if ok, err := d.HasTable(ctx, tx, "v_summary"); err != nil || ok {
			t.Fatalf("HasTable(v_summary) = %v, %v; want false for view", ok, err)
		}

		snap, perTbl, sCol, _, info := drv.countCatalogQueries()
		if info != 0 {
			t.Fatalf("emitted %d information_schema queries; want 0", info)
		}
		if snap != 1 || perTbl != 0 || sCol != 0 {
			t.Fatalf("existing-schema checks executed snap=%d perTbl=%d singleCol=%d; want 1, 0, 0", snap, perTbl, sCol)
		}

		// 2. Column added mid-migration via ALTER TABLE ADD COLUMN must be visible
		//    and cached on subsequent checks.
		if ok, err := d.HasColumn(ctx, tx, "agents", "new_col"); err != nil || ok {
			t.Fatalf("HasColumn(agents, new_col) before add = %v, %v; want false", ok, err)
		}
		drv.mu.Lock()
		drv.columns["agents"] = append(drv.columns["agents"], "new_col")
		drv.mu.Unlock()
		if ok, err := d.HasColumn(ctx, tx, "agents", "new_col"); err != nil || !ok {
			t.Fatalf("HasColumn(agents, new_col) after add = %v, %v; want true", ok, err)
		}
		_, _, beforeRepeat, _, _ := drv.countCatalogQueries()
		if ok, err := d.HasColumn(ctx, tx, "agents", "new_col"); err != nil || !ok {
			t.Fatalf("HasColumn(agents, new_col) repeat = %v, %v; want true", ok, err)
		}
		_, _, afterRepeat, _, _ := drv.countCatalogQueries()
		if afterRepeat != beforeRepeat {
			t.Fatalf("repeat check of newly added column hit DB (%d -> %d); want cached", beforeRepeat, afterRepeat)
		}

		// 3. Table created mid-migration must load all of its columns in 1 query.
		drv.mu.Lock()
		drv.tables["agent_sessions"] = "r"
		drv.columns["agent_sessions"] = []string{"id", "org", "status", "box", "updated_at"}
		drv.mu.Unlock()
		for _, col := range []string{"id", "org", "status", "box", "updated_at"} {
			ok, err := d.HasColumn(ctx, tx, "agent_sessions", col)
			if err != nil || !ok {
				t.Fatalf("HasColumn(agent_sessions, %s) = %v, %v; want true", col, ok, err)
			}
		}
		_, perTblAfter, _, _, infoAfter := drv.countCatalogQueries()
		if infoAfter != 0 {
			t.Fatalf("emitted %d information_schema queries; want 0", infoAfter)
		}
		if perTblAfter != 1 {
			t.Fatalf("5 column checks on mid-migration table executed %d per-table queries; want 1", perTblAfter)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Verify tx catalog entry is cleaned up on exit (zero memory leak).
	if _, leaked := migrateCatalogs.Load(capturedTx); leaked {
		t.Fatal("txCatalog was not removed from migrateCatalogs after Migrate returned")
	}

	// Outside Migrate, direct HasColumn / HasTable must still use pg_catalog and
	// never touch information_schema.
	if ok, err := d.HasColumn(ctx, db, "agents", "id"); err != nil || !ok {
		t.Fatalf("direct HasColumn = %v, %v; want true", ok, err)
	}
	if ok, err := d.HasTable(ctx, db, "agents"); err != nil || !ok {
		t.Fatalf("direct HasTable = %v, %v; want true", ok, err)
	}
	_, _, _, _, finalInfo := drv.countCatalogQueries()
	if finalInfo != 0 {
		t.Fatalf("total information_schema queries = %d; want 0", finalInfo)
	}
}
