package postgres

// role.go — a store's own login on hanzo-sql.
//
// A child's SQL is its own text, run by the host on a connection. If that connection
// were the host's, a statement for one tenant's store could name another tenant's
// schema ("s_x".t), and the search_path the broker sets would stop nothing: it is a
// default, not a boundary, and the child can write to it, qualify around it, or end the
// session's role. So the connection a child's statement runs on is not the host's. Each
// store has a login of its own, made by the administrator, that may use its own schema
// and nothing else on the server:
//
//   - it is not a superuser and holds no CREATEROLE, CREATEDB, REPLICATION or BYPASSRLS,
//     and it is a member of no role, so no statement it runs can become another login
//     (SET ROLE, RESET ROLE and SET SESSION AUTHORIZATION reach only the login itself);
//   - it has USAGE and CREATE on its schema, and PUBLIC has neither, so any other
//     tenant's schema, and the registry, lease and binding tables in public, are
//     refused by the server whatever the statement spells;
//   - its password is derived, not stored: HKDF over the deployment's data-plane master,
//     which the host already holds, bound to the deployment and the schema. Rotating the
//     master rotates every login at the next provision. The server is handed only the
//     SCRAM-SHA-256 verifier, so the password is in no statement and no server log.
//
// The administrator (AdminEnv, the same one the shared stores' logins come from) makes
// the login once per schema per process, idempotently. No statement a child sends runs as
// the administrator or as the host's own role. With no administrator the broker refuses
// to open a store: it fails closed.

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/hanzoai/pgx/v5"
	"github.com/hanzoai/pgx/v5/stdlib"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/locus"
)

// rolePoolsMax is how many stores' pools the broker keeps open. Past it the pool that has
// gone longest unused and holds no connection is closed; the connections themselves draw
// on the process's one budget either way.
const rolePoolsMax = 256

// scramIterations is the PBKDF2 work factor PostgreSQL's own SCRAM verifiers carry.
const scramIterations = 4096

// roleOf is the login of the store in schema: "r_" and the lowercase base32 of a SHA-256
// over the deployment and the schema, 54 bytes whole. The deployment is in it because a
// login is cluster-wide and a schema name is not: two deployments sharing a cluster
// would otherwise share a login and fight over its password.
func roleOf(schema string) string {
	sum := sha256.Sum256([]byte(deployment() + "\x00" + schema))
	return "r_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))
}

// roleSecret derives the password of schema's login, and the salt of its verifier, from
// the data-plane master.
func roleSecret(schema string) (password string, salt []byte, err error) {
	master := locus.Master()
	if len(master) == 0 {
		return "", nil, errors.New("postgres: no data-plane master to derive a store's login from")
	}
	info := "hanzo/sql/store-login/" + deployment() + "/" + schema
	key, err := hkdf.Key(sha256.New, master, nil, info+"/password", 32)
	if err != nil {
		return "", nil, err
	}
	salt, err = hkdf.Key(sha256.New, master, nil, info+"/salt", 16)
	if err != nil {
		return "", nil, err
	}
	return base64.RawURLEncoding.EncodeToString(key), salt, nil
}

// scramVerifier is the SCRAM-SHA-256 secret PostgreSQL stores for password (RFC 7677):
// handed to ALTER ROLE it is kept as is, so the password itself never reaches the server
// in a statement.
func scramVerifier(password string, salt []byte) (string, error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, scramIterations, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	stored := sha256.Sum256(mac(salted, "Client Key"))
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", scramIterations, b64(salt), b64(stored[:]), b64(mac(salted, "Server Key"))), nil
}

func quoteIdent(id string) string { return `"` + strings.ReplaceAll(id, `"`, `""`) + `"` }

// roleBefore is what makes the login and fences it in, before it takes ownership of what
// the schema already holds. schema and role are generated names; runtime is whatever the
// server's own login is called, and is quoted.
func roleBefore(schema, role, verifier string) []string {
	s, r := quoteIdent(schema), quoteIdent(role)
	return []string{
		`CREATE SCHEMA IF NOT EXISTS ` + s,
		`DO $$ BEGIN CREATE ROLE ` + r + ` LOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
		// The verifier is base64 and "SCRAM-SHA-256$:", so it is a safe literal; ALTER ROLE
		// takes no parameter.
		`ALTER ROLE ` + r + ` WITH LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD '` + verifier + `'`,
		`ALTER ROLE ` + r + ` SET search_path = ` + s,
		`REVOKE ALL ON SCHEMA ` + s + ` FROM PUBLIC`,
		`GRANT USAGE, CREATE ON SCHEMA ` + s + ` TO ` + r,
		// A database from before PostgreSQL 15 lets every login create in public.
		// Check first so concurrent provisionRole calls across replicas do not contend
		// on the single pg_namespace row for public (SQLSTATE XX000).
		`DO $$ BEGIN IF has_schema_privilege('public', 'public', 'CREATE') THEN REVOKE CREATE ON SCHEMA public FROM PUBLIC; END IF; END $$`,
	}
}

// roleConnect grants strictly CONNECT (never CREATE/TEMP/ALL) on the host's
// database so the store's plain login can connect on hardened PostgreSQL
// servers where PUBLIC has CONNECT revoked.
func roleConnect(dbName, role string) string {
	return `GRANT CONNECT ON DATABASE ` + quoteIdent(dbName) + ` TO ` + quoteIdent(role)
}

// roleAfter gives the server's own login what it needs on the objects the store's login
// owns, and the store's login what it needs on the objects the server's login makes
// (the host's own writes into a store, a move from a file).
func roleAfter(schema, role, runtime string) []string {
	s, r, h := quoteIdent(schema), quoteIdent(role), quoteIdent(runtime)
	var out []string
	for _, kind := range []string{"TABLES", "SEQUENCES"} {
		out = append(out,
			`GRANT ALL ON ALL `+kind+` IN SCHEMA `+s+` TO `+r,
			`GRANT ALL ON ALL `+kind+` IN SCHEMA `+s+` TO `+h,
			`ALTER DEFAULT PRIVILEGES FOR ROLE `+r+` IN SCHEMA `+s+` GRANT ALL ON `+kind+` TO `+h,
			`ALTER DEFAULT PRIVILEGES FOR ROLE `+h+` IN SCHEMA `+s+` GRANT ALL ON `+kind+` TO `+r,
		)
	}
	return out
}

// ownerTransfers is what moves every table, view and free-standing sequence in schema to
// the store's login, so its own migrations (ALTER, CREATE INDEX, DROP) work on stores a
// move or the host made before the login existed.
func ownerTransfers(schema, role string, objs []object) []string {
	var out []string
	for _, o := range objs {
		var verb string
		switch o.kind {
		case 'r', 'p':
			verb = "TABLE"
		case 'v':
			verb = "VIEW"
		case 'm':
			verb = "MATERIALIZED VIEW"
		case 'S':
			verb = "SEQUENCE"
		default:
			continue
		}
		out = append(out, `ALTER `+verb+` `+quoteIdent(schema)+`.`+quoteIdent(o.name)+` OWNER TO `+quoteIdent(role))
	}
	return out
}

type object struct {
	name string
	kind byte
}

// administrator is the pool of one connection on the administrator's login, opened the
// first time a store's login is made.
func (s *server) administrator() (*sql.DB, error) {
	r := &s.roles
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.admin != nil {
		return r.admin, nil
	}
	dsn := strings.TrimSpace(env.Or(AdminEnv, ""))
	if dsn == "" {
		return nil, fmt.Errorf("postgres: %s is not set: without an administrator the host cannot make a login for a store, and a child's statements are not run on the host's own", AdminEnv)
	}
	u, ok := adminURL(dsn)
	if !ok {
		return nil, fmt.Errorf("postgres: %s is not a postgres URL", AdminEnv)
	}
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, fmt.Errorf("postgres: parse %s: %w", AdminEnv, err)
	}
	// Schemas, schema grants, and object ownership are database-local in PostgreSQL;
	// CLOUD_SQL_ADMIN_DSN typically targets the maintenance database ("postgres"), so
	// bind the administrator connection to the broker's actual database (e.g. "cloud").
	if s.cfg != nil && s.cfg.Database != "" {
		cfg.Database = s.cfg.Database
	}
	if err := requireTLS(cfg); err != nil {
		return nil, err
	}
	configureZTDial(cfg)
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(bootstrapMaxIdle())
	db.SetConnMaxIdleTime(sharedIdleTime())
	db.SetConnMaxLifetime(poolLife)
	r.admin = db
	return db, nil
}

// provisionRole makes the login of the store in schema, once per process. It is refused,
// and the store with it, when the login that results is anything but a plain one.
// Concurrent catalog DDL across replicas can transiently raise SQLSTATE XX000
// ("tuple concurrently updated"); retry briefly so multi-replica rollouts never flake.
func (s *server) provisionRole(ctx context.Context, schema string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		err = s.provisionRoleOnce(ctx, schema)
		if err == nil || !strings.Contains(err.Error(), "tuple concurrently updated") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(40*(attempt+1)) * time.Millisecond):
		}
	}
	return err
}

func (s *server) provisionRoleOnce(ctx context.Context, schema string) error {
	r := &s.roles
	if _, ok := r.ready.Load(schema); ok {
		return nil
	}
	v, _ := r.flight.LoadOrStore(schema, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if _, ok := r.ready.Load(schema); ok {
		return nil
	}
	admin, err := s.administrator()
	if err != nil {
		return err
	}
	role := roleOf(schema)
	password, salt, err := roleSecret(schema)
	if err != nil {
		return err
	}
	verifier, err := scramVerifier(password, salt)
	if err != nil {
		return err
	}
	var runtime, dbName string
	if err := s.admin.QueryRowContext(ctx, `SELECT current_user, current_database()`).Scan(&runtime, &dbName); err != nil {
		return err
	}
	// Fast read-only check: after a pod restart, almost every schema login and
	// its grants already exist with the exact derived SCRAM verifier. Skip
	// advisory locks, ALTER ROLE, and GRANT ALL when all invariants hold so
	// multi-replica rollouts do not trigger a pg_authid/pg_class DDL storm.
	if roleAlreadyProvisioned(ctx, admin, schema, role, verifier, runtime, dbName) {
		r.ready.Store(schema, struct{}{})
		return nil
	}
	tx, err := admin.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	run := func(stmts []string) error {
		for _, q := range stmts {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", strings.SplitN(q, " ", 4)[0], err)
			}
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "role:"+schema); err != nil {
		return err
	}
	if err := run(roleBefore(schema, role, verifier)); err != nil {
		return err
	}
	var hasConnect bool
	if err := tx.QueryRowContext(ctx, `SELECT has_database_privilege($1, $2, 'CONNECT')`, role, dbName).Scan(&hasConnect); err != nil {
		return fmt.Errorf("has_database_privilege: %w", err)
	}
	if !hasConnect {
		// GRANT CONNECT ON DATABASE mutates the single pg_database row for dbName.
		// Serialize across all schemas/replicas on a database-scoped advisory lock
		// (always acquired after the per-schema lock above to preserve lock order)
		// so concurrent multi-replica cold starts never collide with SQLSTATE XX000.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "role-db:"+dbName); err != nil {
			return err
		}
		if err := run([]string{roleConnect(dbName, role)}); err != nil {
			return err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.relname, c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_roles o ON o.oid = c.relowner
		WHERE n.nspname = $1 AND o.rolname <> $2 AND c.relkind IN ('r', 'p', 'v', 'm', 'S')
		AND (c.relkind <> 'S' OR NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i')))`, schema, role)
	if err != nil {
		return err
	}
	var objs []object
	for rows.Next() {
		var o object
		var kind string
		if err := rows.Scan(&o.name, &kind); err != nil {
			_ = rows.Close()
			return err
		}
		o.kind = kind[0]
		objs = append(objs, o)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := run(ownerTransfers(schema, role, objs)); err != nil {
		return err
	}
	if err := run(roleAfter(schema, role, runtime)); err != nil {
		return err
	}
	var plain bool
	if err := tx.QueryRowContext(ctx, `SELECT NOT (r.rolsuper OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication OR r.rolbypassrls OR r.rolinherit)
		AND NOT EXISTS (SELECT 1 FROM pg_auth_members m WHERE m.member = r.oid) FROM pg_roles r WHERE r.rolname = $1`, role).Scan(&plain); err != nil {
		return err
	}
	if !plain {
		return fmt.Errorf("postgres: the login %s is not a plain one", role)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.ready.Store(schema, struct{}{})
	return nil
}

const roleAlreadyProvisionedSQL = `
SELECT
	a.rolcanlogin
	AND NOT (a.rolsuper OR a.rolcreaterole OR a.rolcreatedb OR a.rolreplication OR a.rolbypassrls OR a.rolinherit)
	AND a.rolpassword = $3
	AND NOT EXISTS (SELECT 1 FROM pg_auth_members m WHERE m.member = a.oid)
	AND (
		('search_path=' || $1) = ANY(COALESCE(r.rolconfig, ARRAY[]::text[]))
		OR ('search_path=' || quote_ident($1)) = ANY(COALESCE(r.rolconfig, ARRAY[]::text[]))
	)
	AND has_database_privilege($2, $4, 'CONNECT')
	AND has_schema_privilege($2, $1, 'USAGE, CREATE')
	AND NOT has_schema_privilege('public', $1, 'USAGE')
	AND NOT has_schema_privilege('public', $1, 'CREATE')
	AND NOT EXISTS (
		SELECT 1 FROM pg_class c
		WHERE c.relnamespace = n.oid
		  AND c.relowner <> a.oid
		  AND c.relkind IN ('r', 'p', 'v', 'm', 'S')
		  AND (c.relkind <> 'S' OR NOT EXISTS (
		      SELECT 1 FROM pg_depend d
		      WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i')
		  ))
	)
	AND (
		SELECT count(*) FROM pg_default_acl da
		WHERE da.defaclnamespace = n.oid
		  AND da.defaclobjtype IN ('r', 'S')
		  AND da.defaclrole IN (a.oid, h.oid)
	) >= 4
FROM pg_authid a
JOIN pg_roles r ON r.oid = a.oid
JOIN pg_roles h ON h.rolname = $5
JOIN pg_namespace n ON n.nspname = $1
WHERE a.rolname = $2`

// roleAlreadyProvisioned reports whether schema's store login, SCRAM verifier,
// search_path, database CONNECT grant, schema grants, object ownership, and
// default privileges already match what provisionRoleOnce would apply. Any
// missing invariant or query error (for example a non-superuser admin without
// pg_authid SELECT) fails closed by returning false so full DDL runs.
func roleAlreadyProvisioned(ctx context.Context, admin *sql.DB, schema, role, verifier, runtime, dbName string) bool {
	var ok bool
	if err := admin.QueryRowContext(ctx, roleAlreadyProvisionedSQL, schema, role, verifier, dbName, runtime).Scan(&ok); err != nil {
		return false
	}
	return ok
}

// rolePool is the broker's pool on the store in schema, connected as that store's login.
// Its connections start in the schema and are checked to be in it, but that is
// convenience: what keeps them there is the login's privileges.
func (s *server) rolePool(schema string) (*sql.DB, error) {
	r := &s.roles
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.pools[schema]; p != nil {
		p.used = time.Now()
		return p.db, nil
	}
	password, _, err := roleSecret(schema)
	if err != nil {
		return nil, err
	}
	cfg := s.cfg.Copy()
	cfg.User, cfg.Password = roleOf(schema), password
	cfg.RuntimeParams["search_path"] = schema
	cfg.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	db := pool(cfg, schema)
	db.SetMaxOpenConns(brokerOpen())
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(poolIdleFor)
	if r.pools == nil {
		r.pools = map[string]*roleConns{}
	}
	if len(r.pools) >= rolePoolsMax {
		var oldK string
		var oldAt time.Time
		for k, p := range r.pools {
			if p.db.Stats().InUse == 0 && (oldAt.IsZero() || p.used.Before(oldAt)) {
				oldK, oldAt = k, p.used
			}
		}
		if !oldAt.IsZero() {
			_ = r.pools[oldK].db.Close()
			delete(r.pools, oldK)
		}
	}
	r.pools[schema] = &roleConns{db: db, used: time.Now()}
	return db, nil
}

// roleState is a server's store logins: which are made, and the pools connected as them.
type roleState struct {
	mu     sync.Mutex
	admin  *sql.DB
	ready  sync.Map // schema -> struct{}: its login is made and checked in this process
	flight sync.Map // schema -> *sync.Mutex: one provision at a time per schema
	pools  map[string]*roleConns
}

type roleConns struct {
	db   *sql.DB
	used time.Time
}

// logRole records why a store's login could not be made. The child is told only that it
// could not: the cause names the server's logins and its privileges.
func logRole(schema string, err error) {
	slog.Error("postgres: a store's login could not be made", "schema", schema, "error", err.Error())
}
