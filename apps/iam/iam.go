package iam

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches a consumer — Go drops
// comments at compile time. The composed surface carries its own prose from
// github.com/hanzoai/iam (each op's WithSummary/WithTags, which composing copies
// verbatim); the ops THIS package owns are the internal-plane reads of the store
// it holds — the roster (roster_rpc.go), an org's projects (projects_rpc.go) and
// a caller's waitlist state (approval_rpc.go).
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/brand"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/cek"
	iamstore "hanzo.ai/iam/pkg/store"
	iamserver "hanzo.ai/iam/server"
	"hanzo.ai/namespace"
	"hanzo.ai/orm"
	ormdb "hanzo.ai/orm/db"
)

func init() {
	spec.Open("/v1/iam/health", http.MethodGet)
	ormdb.RegisterZTDialer(cloudzt.DialContext)
}

// Prefixes are the canonical absolute prefixes the IAM identity surface owns — this
// subsystem's own list, and what the light host's router is told to hand over.
// Everything outside them belongs to cloud, so the console catch-all keeps serving the
// SPA. The registration itself does not read this list: composing IAM's App registers
// exactly the patterns IAM declares, which is narrower and cannot drift from them.
//
// The host has a SECOND list and that is deliberate, the same split apps/commerce
// documents: manifest.Apps' iam row states what the light host's ROUTER may hand this
// binary (manifest/apps.go), while this states what the binary itself serves and
// fail-closes. Importing one into the other would re-fatten the host, which links
// manifest and zip and nothing else. They are not required to be equal, and today are
// not: the router does not name /.well-known, which manifest/router_test.go records in
// its `unreachable` ledger.
//
// The bare /healthz is deliberately excluded — it is a shared-liveness path, not an
// auth surface, so 503-ing it would mask the binary's own health rather than an
// identity outage. It is also why iam2 must not be co-mingled: iam2 serves its OWN
// /healthz, which silently took over the shared binary's.
var Prefixes = []string{
	"/v1/iam",      // OIDC/OAuth2 + entity CRUD + the legacy verb-alias compat layer
	"/login/oauth", // browser authorize surface (the /v1/iam/oauth/authorize 302 target)
}

// embeddedDB is the orm.DB Mount opens for the embedded IAM store, published to
// sibling subsystems via DB(). nil until a successful Mount — the same lifecycle the
// retired iam-v1 object store's package-global ormer had, so in-process readers guard
// a nil DB the way they used to guard a nil ormer.
var (
	embeddedDB     orm.DB
	embeddedConn   *sql.DB
	embeddedErrMu  sync.RWMutex
	embeddedErrMsg string
)

// iamHealthOut is the live readiness payload of GET /v1/iam/health.
type iamHealthOut struct {
	// Service names the subsystem answering, `iam`.
	Service string `json:"service"`
	// Status is `ok` when the identity store is live and `degraded` otherwise.
	Status string `json:"status"`
	// Ready is whether identity requests will be served rather than refused 503.
	Ready bool `json:"ready"`
	// Code is `iam_no_store` when no identity store is open.
	Code string `json:"code,omitempty"`
	// Error states why the identity store is unavailable; absent when ready.
	Error string `json:"error,omitempty"`
}

func (h *iamHealthOut) StatusCode() int {
	if h.Ready {
		return http.StatusOK
	}
	return http.StatusServiceUnavailable
}

func setDegradedReason(err error) {
	embeddedErrMu.Lock()
	if err == nil {
		embeddedErrMsg = ""
	} else {
		embeddedErrMsg = err.Error()
	}
	embeddedErrMu.Unlock()
	if err != nil {
		readiness.Degraded("iam", err)
	}
}

// iamHealthOp reports whether this replica holds a live identity store and can
// answer IAM requests. Returns 200 when ready and 503 iam_no_store otherwise so
// probes never route live auth traffic to a storeless replica.
func iamHealthOp(ctx context.Context, _ *cloud.Unit) (*iamHealthOut, error) {
	if DB() != nil {
		if reason := readiness.CheckVitalProbe(ctx, "iam"); reason != "" {
			return &iamHealthOut{
				Service: "iam",
				Status:  "degraded",
				Ready:   false,
				Code:    "iam_store_unhealthy",
				Error:   reason,
			}, nil
		}
		return &iamHealthOut{Service: "iam", Status: "ok", Ready: true}, nil
	}
	embeddedErrMu.RLock()
	reason := embeddedErrMsg
	embeddedErrMu.RUnlock()
	if reason == "" {
		reason = "iam has no identity store open"
	}
	return &iamHealthOut{
		Service: "iam",
		Status:  "degraded",
		Ready:   false,
		Code:    "iam_no_store",
		Error:   reason,
	}, nil
}

// probeIAMStore executes a cheap bounded primary-key read against the IAM
// store to verify live end-to-end DB connectivity across both SQLite and
// hanzoai/sql (ZAP) backends. Not-found proves the query reached the store.
func probeIAMStore(ctx context.Context, db orm.DB) error {
	if db == nil {
		return errors.New("iam store not open")
	}
	var probe struct{}
	err := db.Get(ctx, db.NewKey("cert", "__readyz_probe__", 0, nil), &probe)
	if err == nil || orm.IsNotFound(err) {
		return nil
	}
	return fmt.Errorf("iam store probe: %w", err)
}

// DB returns the embedded IAM store's orm.DB for in-process readers (clients/platform,
// clients/deploy) that reflect the IAM-owned Project resource via
// github.com/hanzoai/iam/pkg/store. It is nil until Mount has run (IAM not enabled, or
// a boot failure that fail-closed the subsystem); callers MUST nil-guard and degrade to
// 503 rather than dereference it.
func DB() orm.DB { return embeddedDB }

// Shutdown releases the embedded IAM store. Idempotent.
//
// WHICHEVER HANDLE THIS PACKAGE OPENED is the one it has to close. On the file backend
// that is the CONNECTION, not the orm.DB: the ORM borrows a handle it did not open, so
// its Close is a no-op and closing it would leave the file open with the process gone —
// which on a keyed store is how a WAL is left behind unmerged. On a server backend there
// is no connection here at all and the ORM owns the pool, so the orm.DB closes it.
func Shutdown() error {
	readiness.UnregisterVitalProbe("iam")
	db, conn := embeddedDB, embeddedConn
	embeddedDB, embeddedConn = nil, nil
	if conn != nil {
		return conn.Close()
	}
	if db == nil {
		return nil
	}
	return db.Close()
}

// Mount opens IAM's embedded store, seeds config from the same init_data.json the
// deployment provides (non-fatal), and registers the whole IAM v2 surface at the
// prefixes identity owns (Prefixes). Called once by cloud.UseAll when "iam" is
// enabled.
func Use(app cloud.Router, deps cloud.Deps) error {
	// The identity store lives here, so every read of it is published here.
	exposeRoster()
	exposeProjects()
	exposeRoles()
	exposeMembers()
	exposeApproval()
	exposeEmail()
	exposeDirectory()
	exposeSubject()
	exposeOrg()
	exposeGitHub()
	exposeSelf()

	log := luxlog.Default().New("subsystem", "iam")

	// The brand map is derived from the registry rather than written down: it was a
	// thirteen-entry blob duplicated in two deployment files, so a new brand was
	// three edits away from minting under another brand's issuer. An operator who
	// pins one still wins.
	//
	// Only beside a pinned default. IAM refuses a map with no IAM_ISSUER (an unknown
	// host would have no issuer to fall back to), so deriving one where none is
	// pinned turned a boot that had opted into host-relative issuers
	// (IAM_DEV_HOST_RELATIVE, the loopback `make dev`) into 503 on every identity
	// address. With no default and no opt-in IAM still refuses, map or not.
	if env.Or("IAM_ISSUER_MAP", "") == "" && env.Or("IAM_ISSUER", "") != "" {
		if b, err := json.Marshal(brand.IssuerByHost()); err == nil {
			_ = os.Setenv("IAM_ISSUER_MAP", string(b))
		}
	}

	dir, initDataPath := paths(deps)

	// A store that will not open is LOUD and does not change the route table. IAM's
	// own App refuses every request 503 when it is handed no store (iamserver.NewApp),
	// so the addresses this process serves are the ones IAM declares either way —
	// which is what keeps the published document, the MCP tool list, the SDKs and the
	// CLI from depending on whether a volume happened to be mounted.
	setDegradedReason(nil)
	readiness.UnregisterVitalProbe("iam")
	db, conn, err := openStore(dir)
	if err != nil {
		log.Error("iam store unavailable — every identity op answers 503 (cloud stays up)", "err", err, "dir", dir)
		setDegradedReason(err)
	}
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer bootCancel()

	// The file store's field indexes (index.go). A store without them still answers,
	// only slower, so a failure here is reported and not fatal.
	if conn != nil {
		if took, err := ensureIndexes(bootCtx, conn); err != nil {
			log.Warn("iam store indexes not built; lookups scan", "err", err, "took", took)
		} else {
			log.Info("iam store indexes ready", "took", took)
		}
	}
	// Published for in-process readers (DB()) — nil while there is no store, so a
	// reader can tell. Wrapped with the directory change tracker so every IAM
	// org/user/membership mutation emits a durable credential-free delta event
	// and wakes any embedded projector immediately.
	if db != nil {
		db = WrapDirectoryTracker(db)
	}
	embeddedDB, embeddedConn = db, conn

	// Bind the transport that carries a verification code to a person (sender.go).
	// Binding is an ASSERTION: it tells IAM that a code handed over will reach
	// someone, and email/SMS sign-in plus both delivered second factors turn on
	// together because of it. So the only question here is whether this deployment
	// has a notify to reach at all.
	//
	// plane.Reach settles it with the ROUTER, which owns the app list — and starts a
	// cold notify while it is there, so the first person to ask for a code does not
	// pay for its boot. Nothing observable at this instant could have answered:
	// notify's socket is bound after Mount runs, and in the fleet it belongs to a
	// sibling child the router may not have started yet.
	//
	// ErrNoPeer is the ONLY answer that may hide the method — it means no such app is
	// deployed here, and saying so is honest. EVERY OTHER failure is an outage and
	// delivery is bound anyway: a send will then report the real fault, where reading
	// it as an absence would hide the method permanently. That distinction is not
	// pedantry — a stale socket read as "up" once left commerce unwoken for three days
	// and refused every prepaid-balance read behind it.
	bindDelivery(log)
	// The beta site gate: bind the flag source IAM cannot import. With no flags
	// app reachable the gate still answers, and IAM takes the error as a refusal.
	bindBetaGate()
	// The books IAM cannot read: a stranded account is founded its org only once the
	// ledger holds nothing for it.
	bindLedger()
	iamserver.SetIdentifierAdmit(admitIdentifier)

	// Seed is NON-FATAL: new-only + idempotent config bootstrap (orgs/apps/providers/
	// certs) from the SAME init_data.json the standalone iam seeds from. A missing or
	// partial file leaves iam mounted-but-unseeded (honest degrade) rather than blocking
	// the identity plane; an already-seeded store simply skips everything.
	// Seeding reaches the database, so it is the one step here a nil store cannot
	// take — and skipping it is not a degrade: there is nothing to write to.
	if db != nil {
		if sum, serr := iamserver.Seed(bootCtx, db, initDataPath); serr != nil {
			log.Warn("iam seed skipped (non-fatal)", "err", serr, "init_data", initDataPath)
		} else if sum != nil {
			log.Info("iam seed applied", "created", sum.Created, "skipped", sum.Skipped, "init_data", initDataPath)
		}
	}

	// An EMPTY store is not a store that can serve, and openStore cannot see it:
	// it refuses a file that is ABSENT, while one that exists and holds nothing
	// opens cleanly and answers jwks with {"keys":[]} at 200. A relying party
	// reads that as "this token does not verify", not as an outage, so every token
	// in the fleet fails with nothing reporting a fault. Checked AFTER Seed, which
	// is what fills a new store.
	if db != nil {
		certs, cerr := iamstore.ListCerts(bootCtx, db)
		if cerr != nil || len(certs) == 0 {
			log.Error("iam store carries no signing certificate — identity answers 503 rather than an empty keyset (cloud stays up)",
				"err", cerr, "store", StorePath(dir))
			if cerr != nil {
				setDegradedReason(fmt.Errorf("list signing certs: %w", cerr))
			} else {
				setDegradedReason(errors.New("iam store carries no signing certificate"))
			}
			db = nil
			embeddedDB = nil
		}
	}

	// A store full of certificates is still not a store that can SIGN, and the
	// difference is invisible to the check above. A Cert ROW carries the key's
	// identity — owner, name, algorithm, and the public certificate the JWKS
	// publishes — while the private half is supplied by the deployment and held in
	// memory. So the keyset can be complete, every kid can look right, and every
	// mint still fail: the JWKS would advertise a `kid` that nothing here can
	// produce a token for, which a relying party reads as a bad token rather than
	// as a fault on this side.
	//
	// RequireSigning asks the question the endpoints ask, at boot instead of on
	// someone's first sign-in: every published kid, and every cert a reserved-owner
	// application names, must resolve to key material that matches the certificate
	// being published. Its error names the certs it wants and where they are read
	// from, so the answer is one line rather than a 500 to chase.
	if db != nil {
		if serr := iamserver.RequireSigning(bootCtx, db); serr != nil {
			log.Error("iam holds no usable signing key — identity answers 503 rather than publishing a keyset it cannot sign for (cloud stays up)",
				"err", serr)
			setDegradedReason(serr)
			db = nil
			embeddedDB = nil
		}
	}

	// The issuers, the other precondition IAM asserts before it serves. RequireIssuer
	// installs them from IAM_ISSUER and IAM_ISSUER_MAP, and the sign-in origins from
	// IAM_FEDERATION_ORIGIN_MAP; it is the only place IAM takes an issuer from, so a
	// process that skipped it, or whose config it refused, mints under none. Refused,
	// identity answers 503 as it does with no store, rather than serving discovery
	// documents and sign-ins that each fail on an issuer nobody installed.
	if ierr := iamserver.RequireIssuer(); ierr != nil {
		log.Error("iam issuer config refused — identity answers 503 (cloud stays up)", "err", ierr)
		setDegradedReason(ierr)
		db = nil
		embeddedDB = nil
	}

	if db != nil {
		if err := ensureSetupToken(bootCtx, db, dir); err != nil {
			log.Warn("iam first-boot setup token check failed", "err", err)
		}
		probeDB := db
		readiness.RegisterVitalProbe("iam", readiness.DefaultVitalProbeTTL, func(ctx context.Context) error {
			return probeIAMStore(ctx, probeDB)
		})
	}

	// Real fail-closed health probe (OwnsHealth: true in plugin/iam/main.go).
	app.Get("/v1/iam/health", iamHealthOp, zip.WithStatus(http.StatusOK, http.StatusServiceUnavailable))

	// ONE registration. An App is a Component, so composing IAM is the same verb as
	// adding middleware, and cloud's router learns IAM's route patterns and its op
	// registry — every one of the typed operations a wildcard used to swallow.
	host := app
	// An organization's signing keys are kept in KMS (vault.go); without it an
	// organization's cert can be neither created nor used to sign.
	iamserver.UseVault(vault{})
	host.Use(web3Middleware())
	exposeStats(host)
	mountSetup(host, dir)
	host.Use(iamserver.NewApp(db))

	log.Info("iam embedded in-process (clean iam-v2, zip-native + hanzoai/orm — iam-v1 retired)", "store", StorePath(dir), "prefixes", Prefixes)
	return nil
}

// dbPath resolves the identity database within a data directory: {dir}/iam/iam.db.
//
// It is IAM's own name for its own file — the standalone iam binary is pointed at
// exactly this with --db. That is the point: ONE file, opened by whichever process is
// serving identity, never copied and never mirrored. Mounting the identity volume at
// {dir}/iam is therefore the whole of what a deployment has to say, and this function
// is the one place the name is spelled.
// StorePath is WHERE THE IDENTITY STORE LIVES under a data directory, named once
// so nobody spells it a second time.
//
// Exported because this process refuses to CREATE the store (see openStore), which
// makes its location something a caller has to be able to ask for rather than
// guess: anything standing a real embedded IAM up — the migrator, a sibling app
// proving it reads the real store and not a stand-in — needs IAM's own opener
// pointed here first. A second copy of this path is the mounting fault openStore
// exists to refuse, written by hand.
func StorePath(dir string) string { return filepath.Join(dir, "iam", "iam.db") }

// storeNamespace and storeSubsystem name the identity store's KEY. The platform
// owns it, under a subsystem nothing else uses, so no other store in the estate
// derives the same key and a volume lifted from this one opens nothing else.
var storeNamespace = namespace.System()

const storeSubsystem = "iam"

// openStore opens THE identity store, encrypted at rest.
//
// IT USED TO OPEN THROUGH cek AND THEN STOPPED, and the reason is the whole shape of
// this function. cek gives a keyed handle, and the argument for one was always sound:
// an identity graph and every credential record readable from a lifted volume is
// exactly the exposure encryption exists to remove. What went wrong was never the
// encryption — it was the ADDRESS. cek.Open derives its own path from the namespace,
// so it opened {DataDir}/orgs/_platform/global.db while every identity in production
// lived in the plain SQLite file at {DataDir}/iam/iam.db. The encrypted store held four
// kilobytes and no users, and asking it for the signing keys returned {"keys":[]}. A
// fully-mounted, completely empty identity service is not a security posture, so the
// keyed open was reverted and the store went back to plaintext at rest.
//
// Both halves are available now, and neither costs the other. cek.OpenAt is cek.Open
// for a store whose LOCATION is settled by a mounted volume rather than by the
// namespace — the same derivation, the same keyed open, at the file that actually
// holds the identities. And cek.Convert makes an existing plaintext database encrypted
// under that key without losing a row: the plaintext stays the source of truth until
// an atomic rename commits, and the rename happens only after the copy reproduces the
// source's schema, per-table row count and per-table content hash, passes
// integrity_check, and re-opens under this exact keyed path. A key that could not open
// the result is caught while the original is still there.
//
// CONVERT RUNS ON EVERY BOOT and is a stat once the store is encrypted. That is
// deliberate: it is not a migration somebody has to remember to run, so a store
// restored from an old backup, or a volume mounted from before this change, is
// encrypted by the act of serving it rather than by a runbook.
//
// ALL OF THAT IS THE FILE BACKEND'S. Point IAM_STORE_BACKEND at a server and there is
// no file here to key: iamstore.Open takes it, the same call IAM's serving binary and
// its migrator make, so the two processes reach one database rather than two formats
// of it. Encryption at rest is then the server's, over the rows it holds.
//
// The ORM is layered over the keyed connection rather than opening its own
// (orm.AdaptSQL): the file's lifecycle — its key, its pragmas, its pool — belongs
// to whoever opened it, and the ORM only manages records inside it. The engine and its
// pragmas are the driver's either way, so this is the same database iam's own opener
// produces, with a key.
//
// The store is still not cloud's to CREATE — see below — and it is now cloud's to
// unlock, because cloud is what holds the master key.
func openStore(dir string) (orm.DB, *sql.DB, error) {
	// REFUSE TO CREATE ONE. This process is pointed at an identity store that
	// already exists — that is the whole shape: one store, pointed at, never
	// converted. iamstore.Open creates the file when it is absent, which is right
	// for the standalone iam (it OWNS the store and must be able to make one) and
	// catastrophic here: if the volume holding it is not mounted, or is mounted
	// somewhere else, or is shadowed by an emptyDir, this would mint a fresh empty
	// database and serve it. Identity would simply be gone — every account absent,
	// /v1/iam/.well-known/jwks answering {"keys":[]} so every token in the fleet
	// fails to verify — and nothing would have failed to say so, because from the
	// code's point of view opening an empty database is a success.
	//
	// An absent store is therefore a FAULT, and the honest answer to a fault is to
	// say so. Mount's caller already knows what to do with that: it hands IAM no
	// store, and IAM answers 503 on every identity address it declares rather than
	// letting one fall through to a catch-all that would answer HTML on an auth
	// path. A loud 503 is recoverable in a minute; a silently empty identity
	// service is not recoverable at all, because by then clients have been told
	// their accounts do not exist.

	// WHICH BACKEND HOLDS IDENTITY. Empty or "sqlite" is the embedded file this
	// has always been; "sql" is hanzoai/sql over ZAP, which is what production
	// should run and what makes the paragraph above stop being true.
	//
	// It is a knob because there is no other way to say it — the backend cannot be
	// derived from anything the process already knows — and it defaults to the
	// behaviour that exists today, so a deployment that sets nothing is unchanged.
	//
	// On "sql" the identity store is not a file on a volume at all: no path and no
	// per-file key, reached identically from every replica.
	//
	// The name and the "is it shared?" question both come from cloud, because
	// Config.Validate asks the SAME question of the SAME variable when it decides
	// whether this deployment may run more than one replica. Spelling the test
	// twice is how the boot check and the opener come to disagree about which
	// backends are local.
	backend := env.Or(cloud.IAMStoreEnv, "")

	if cloud.IAMStoreShared(backend) {
		db, err := openShared(context.Background(), backend, dir)
		if errors.Is(err, errStayed) {
			// The move did not prove the two stores equal, so the file still holds
			// this deployment's identities and is what serves: identity rolled back,
			// and nothing else is to move on while it says so.
			luxlog.Default().Error("iam: the identities STAYED in the file store; "+cloud.IAMStoreEnv+" asks for "+backend+" and is not served", "err", err)
			return openFile(dir)
		}
		if err != nil {
			return nil, nil, err
		}
		// No connection to hand back: there is no local file, so nothing here holds a
		// keyed handle and the ORM owns the pool it opened.
		return db, nil, nil
	}

	if m, ok := movedMark(dir); ok {
		return nil, nil, fmt.Errorf("iam: the identities moved to hanzoai/sql at %s and %s is the copy they left, frozen — serve them from there (%s=sql) or move them back with `/iam copy --reverse`", m.At, StorePath(dir), cloud.IAMStoreEnv)
	}
	return openFile(dir)
}

// SQLAddrEnv names the hanzoai/sql server a shared identity store lives on, as
// sql://host:port or host:port. It is the variable the standalone iam binary reads
// (--sql-addr defaults to it), so the embedded and standalone IAM name one server
// one way. Empty is iam's own default, localhost:9651.
const SQLAddrEnv = "IAM_SQL_ADDR"

// openShared opens the identity store on a shared backend, and MOVES the
// identities there first when this host's file store still holds them.
//
// The cutover is this boot. A file with no mark beside it is the authority, and
// nothing else writes it now: the deployment runs one replica with strategy
// Recreate, and this process has not opened it. So every identity record is copied
// to the backend, records the file does not hold are removed from it (iamstore.Copy
// with prune), and the two are compared record by record (iamstore.Verify). Equal,
// the file is marked moved and the backend serves; it stays on the volume, frozen,
// and openStore refuses to serve it again. Anything else is errStayed: the file is
// still the authority and serves, and the log says why.
//
// A host with no file is a new deployment or one past its move, and the backend
// serves what it holds; init_data seeds an empty one.
func openShared(ctx context.Context, backend, dir string) (orm.DB, error) {
	db, err := openSQLWithRetry(ctx, backend, env.Or(SQLAddrEnv, ""))
	if err != nil {
		if _, ok := movedMark(dir); !ok && exists(StorePath(dir)) {
			return nil, fmt.Errorf("%w: the %s identity store did not open: %v", errStayed, backend, err)
		}
		return nil, fmt.Errorf("iam: open the %s identity store: %w", backend, err)
	}
	if !exists(StorePath(dir)) {
		return db, nil
	}
	if _, ok := movedMark(dir); ok {
		return db, nil
	}
	if err := moveIn(ctx, dir, db, backend); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// openSQLRetryDelays bounds boot retries when dialing IAM_SQL_ADDR so a replica
// starting alongside a rolling hanzo-sql server recovers instead of permanently
// mounting with db == nil (503 iam_no_store). Package var so unit tests stay fast.
var openSQLRetryDelays = []time.Duration{
	250 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	5 * time.Second,
	5 * time.Second,
	5 * time.Second,
}

func openSQLWithRetry(ctx context.Context, backend, addr string) (orm.DB, error) {
	db, err := openSQL(backend, addr)
	if err == nil {
		return db, nil
	}
	for i, delay := range openSQLRetryDelays {
		luxlog.Default().Warn("iam: shared sql store dial failed, retrying",
			"subsystem", "iam", "attempt", i+1, "delay", delay, "err", err)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("%w (cancelled after %d retries: %v)", err, i+1, ctx.Err())
		case <-t.C:
		}
		db, err = openSQL(backend, addr)
		if err == nil {
			return db, nil
		}
	}
	return nil, err
}

// openSQL opens the shared identity store; a test stands in for the server.
var openSQL = func(backend, addr string) (orm.DB, error) { return iamstore.Open(backend, "", addr) }

// errStayed is a move that did not happen: the file store still holds the
// identities, and serves them.
var errStayed = errors.New("iam: the identities stayed in the file store")

// movedSuffix names the mark a move leaves beside the file store.
const movedSuffix = ".moved"

// moved is the mark: when the identities moved, and what the comparison found.
type moved struct {
	At      string         `json:"at"`
	Backend string         `json:"backend"`
	Records map[string]int `json:"records"`
}

// movedMark is the mark beside the file store, if there is one.
func movedMark(dir string) (moved, bool) {
	var m moved
	b, err := os.ReadFile(StorePath(dir) + movedSuffix)
	if err != nil {
		return m, false
	}
	if json.Unmarshal(b, &m) != nil || m.At == "" {
		m.At = "an unrecorded time"
	}
	return m, true
}

// moveIn copies every identity record from the file store to shared, proves the
// two equal, and marks the file moved. Any failure before the mark is errStayed.
func moveIn(ctx context.Context, dir string, shared orm.DB, backend string) error {
	file, conn, err := openFile(dir)
	if err != nil {
		return fmt.Errorf("%w: %v", errStayed, err)
	}
	defer conn.Close()
	reports, err := iamstore.Copy(ctx, file, shared, true)
	if err != nil {
		return fmt.Errorf("%w: copy to %s: %v", errStayed, backend, err)
	}
	diffs, err := iamstore.Verify(ctx, file, shared)
	if err != nil {
		return fmt.Errorf("%w: compare with %s: %v", errStayed, backend, err)
	}
	if len(diffs) > 0 {
		d := diffs[0]
		return fmt.Errorf("%w: %d records differ from %s after the copy, first %s %s/%s", errStayed, len(diffs), backend, d.What, d.Kind, d.ID)
	}
	m := moved{At: time.Now().UTC().Format(time.RFC3339), Backend: backend, Records: map[string]int{}}
	for _, r := range reports {
		m.Records[r.Kind] = r.Source
	}
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("%w: %v", errStayed, err)
	}
	if err := writeSynced(StorePath(dir)+movedSuffix, b); err != nil {
		return fmt.Errorf("%w: mark the file store moved: %v", errStayed, err)
	}
	luxlog.Default().Info("iam: the identities moved to "+backend+" and compare equal; the file store is frozen", "records", m.Records)
	return nil
}

// writeSynced writes b to path and makes it durable before returning.
func writeSynced(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// exists reports whether path is there.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// present is the identity store's path on this host's volume, or why it is not there.
func present(dir string) (string, error) {
	path := StorePath(dir)
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("iam: the identity store is not at %s, so this process has nothing to serve — check that the volume holding it is mounted there: %w", path, err)
	}
	return path, nil
}

// openFile opens THE identity store on this host's volume, encrypted at rest, and
// prepares it to serve.
func openFile(dir string) (orm.DB, *sql.DB, error) {
	path, err := present(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && devBootstrapAllowed() {
			if berr := bootstrapDevStore(dir); berr != nil {
				return nil, nil, berr
			}
			path, err = present(dir)
		}
		if err != nil {
			return nil, nil, err
		}
	} else {
		ensureDevSigningKeysEnv(dir)
	}

	// Encrypt it if it is not already. Refusing here rather than opening anyway is
	// the point: a missing or wrong master key must never be the reason the
	// identity graph is served from a plaintext file.
	if err := cek.Convert(storeNamespace, storeSubsystem, path); err != nil {
		return nil, nil, fmt.Errorf("iam: encrypt the identity store at %s: %w", path, err)
	}

	db, conn, err := sealed(dir)
	if err != nil {
		return nil, nil, err
	}
	// Prepared before it serves, as iamstore.Open prepares the stores it opens: a
	// row a case-insensitive lookup cannot see is a name that can be registered
	// twice. One row it cannot read is skipped and logged there, never fatal here.
	p, err := iamstore.Prepare(context.Background(), db)
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("iam: prepare the identity store at %s: %w", path, err)
	}
	if p.Keyed > 0 || len(p.Skipped) > 0 {
		luxlog.Default().Info("iam store prepared", "path", path, "keyed", p.Keyed, "skipped", len(p.Skipped))
	}
	if devBootstrapAllowed() {
		if rerr := repairDevStore(context.Background(), db, dir); rerr != nil {
			_ = conn.Close()
			return nil, nil, rerr
		}
	}
	return db, conn, nil
}

// sealed opens the identity store on this host's volume, encrypted at rest, as it
// is: nothing is converted, prepared or otherwise written. A comparison reads it
// this way (iam copy --check); a store that will serve is opened with openFile.
// A missing store is an error here too: opening one creates an empty file, which
// the next boot would serve as an identity store with no one in it.
func sealed(dir string) (orm.DB, *sql.DB, error) {
	path, err := present(dir)
	if err != nil {
		return nil, nil, err
	}
	conn, err := cek.OpenAt(storeNamespace, storeSubsystem, path)
	if err != nil {
		return nil, nil, fmt.Errorf("iam: open store: %w", err)
	}
	db, err := orm.AdaptSQL(conn)
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("iam: layer the ORM over the identity store: %w", err)
	}
	return wrapTxSafe(db), conn, nil
}

// paths derives the data directory IAM's store lives under and its init_data.json
// path from cloud.Deps. DataDir empty falls back to CWD, exactly as the standalone
// iam default does; namespace renders the file's place within it. init_data.json is
// CWD-relative "init_data.json" (the standalone iam conf default), honoring the same
// `initDataFile` env override so a deployment points BOTH the embedded and standalone
// iam at one file (DRY, one source of seed truth).
func paths(deps cloud.Deps) (dir, initDataPath string) {
	dir = cloud.DataDir()
	if dir == "" {
		dir = "."
	}

	initDataPath = env.Or("initDataFile", "")
	if initDataPath == "" {
		initDataPath = "init_data.json"
	}
	return dir, initDataPath
}
