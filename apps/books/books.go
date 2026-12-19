package books

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/apps/erp"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/commerce"
	"hanzo.ai/cloud/finance"
	"hanzo.ai/cloud/internal/aimodel"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/infer"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// state is the subsystem's own data: the per-org book stores (live + sandbox, physically
// separate so a X-Hanzo-Test row can never pollute real revenue), the commerce posting
// source, and the logger.
type state struct {
	live    *cloud.OrgStore[*store]
	sandbox *cloud.OrgStore[*store]
	source  txnSource
	cost    costSource
	// ai + model are the NARRATION-ONLY client for the AI Ask brain (ask.go): a chat client
	// that rephrases a deterministic, already-computed answer more naturally. It NEVER
	// writes to the books and never sources a figure — the numbers come from metrics.go.
	// nil ai ⇒ the Ask brain returns its templated (already-correct) answer.
	ai    infer.Client
	model string
	// kms is the ONLY home for bank credentials: Plaid/Teller access_tokens are
	// stored + fetched through it (bank engine), NEVER persisted in books.db. nil on
	// a deployment without KMS wired — every credentialed bank op then fails closed.
	kms secret.Store
	// drive is the injectable Google Drive reader for POST /v1/finance/import/gdrive.
	// nil defaults to providerDriveReader calling /v1/provider/google/drive/files.
	drive driveReader
	// qbo is the injectable QuickBooks Online API source for POST /v1/finance/sync/quickbooks.
	// nil defaults to providerQBOSource calling apps/provider in-process.
	qbo qboSyncSource
	log luxlog.Logger
}

// mounted is the process-wide handle the in-process ingestion client reaches the stores
// through — the same pattern experiments/flags expose.
var mounted *state

// Mount opens the per-org book stores, wires the commerce posting source, and registers
// the /v1/finance surface.
func Use(app cloud.Router, deps cloud.Deps) error {
	if cloud.DataDir() == "" {
		return fmt.Errorf("books.Use:  empty cloud.DataDir()")
	}
	b := cloud.NewBase(deps, "finance")
	mounted = &state{
		live:    cloud.NewOrgStoreAt[*store](b, "books", openStore(deps.MasterKey, "books")),
		sandbox: cloud.NewOrgStoreAt[*store](b, "books-sandbox", openStore(deps.MasterKey, "books-sandbox")),
		source:  ledgerReader{},
		cost:    noCost{}, // revenue-only until the cloud_usage cost projection is wired (see costSource)
		ai:      deps.AI,
		model:   aimodel.DefaultModel,
		kms:     deps.KMS,
		log:     b.Log,
	}
	svc := &cloud.Service[*state]{Base: b, State: mounted}
	routes(app, svc)
	// The ledger's headline figures, for the peers that live in other processes —
	// the unified advisor above all (see figures_rpc.go).
	exposeFigures()
	// Wire native Go ERP (/v1/framework module=erp) vouchers directly into /v1/finance
	// so datacenter builds, GPU acquisitions, compute cycle sales, invoices, and payments
	// automatically post balanced GAAP entries into the matching org/entity ledger.
	erp.SetFinanceSink(mounted.postERP)
	// No "commerce configured" bit to report: the ledger is reached BY NAME, so
	// there is nothing a deployment sets and nothing that can be set wrong.
	b.Log.Info("finance mounted", "prefix", "/v1/finance")
	return nil
}

// Shutdown closes every open per-org book store (live + sandbox).
func Shutdown() error {
	erp.SetFinanceSink(nil)
	if mounted == nil {
		return nil
	}
	var first error
	if mounted.live != nil {
		if err := mounted.live.CloseAll(); err != nil {
			first = err
		}
	}
	if mounted.sandbox != nil {
		if err := mounted.sandbox.CloseAll(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func routes(app cloud.Router, s *cloud.Service[*state]) {
	g := app.Group("/v1/finance")
	// noStore carries the Cache-Control header every books answer has always sent.
	// It precedes the leaves because fiber runs middleware in registration order.
	// cloud.Bridge is not installed here: the composer owns it — the fused host
	// installs it once at its root, and the plugin constructor does the same for a
	// plugin program — and typed ops read the validated org it parks on the
	// context. See typed.go.
	g.Use(noStore())

	// TYPED ops, declared on the group: the prefix is part of each op's path and
	// therefore of every projection — the document, the MCP tool, the CLI command,
	// the SDK method — so this one registration is the whole contract.
	o := booksOps{s: s}
	g.Get("/accounts", o.listAccounts)
	g.Get("/gl", o.listGL)
	g.Get("/trial", o.trialBalance)
	g.Get("/pnl", o.profitAndLoss)
	g.Get("/position", o.balanceSheet)
	g.Get("/export", o.exportPackage)
	g.Get("/contribution", o.contribution)
	g.Get("/questions", o.listQuestions)
	// The metrics read went typed the day its Out stopped embedding Metrics:
	// MetricsResponse now spells the snapshot fields out flat (metrics.go), because
	// zip's schema walk publishes an embedded struct as a NESTED property while
	// encoding/json flattens it — the copy is pinned complete by
	// TestMetricsResponseCarriesEveryMetricsField, so it cannot silently drift.
	g.Get("/metrics", o.metrics)
	// The customer-triggered ingestion of the caller's OWN org: reads commerce's
	// transactions and posts the accounting twin. Idempotent, so a repeat is safe.
	g.Post("/sync", o.sync)
	// Multi-company QuickBooks Online live API sync into ASC 810 entity ledgers
	// and consolidation (quickbooks_sync.go).
	g.Post("/sync/quickbooks", o.syncQuickBooks)
	// The AI Ask brain: a plain-language question answered from the org's real
	// figures. Its body IS its In; the ?sandbox selector stays on the URL (query,
	// typed.go), so typing described the route without moving it.
	g.Post("/ask", o.ask)
	// Native QuickBooks Online (CSV/JSON) and Google Drive financial importers
	// (import_qbo_gdrive.go): idempotent double-entry ingestion through store.post.
	g.Post("/import/quickbooks", o.importQuickBooks)
	g.Post("/import/gdrive", o.importGoogleDrive)

	// The shared BANK engine surface (bank_api.go): OFX/CSV import, connector sync,
	// transaction + unreconciled reads, and the Plaid/Teller link plumbing stubs.
	bankRoutes(app, s)
	// The SCANNER suite (scan.go): receipt/invoice extraction → a reviewed draft → the
	// one Post(); the inbox queue, vendor + rule auto-categorization, and the unified
	// filterable transactions read over the booked ledger.
	scannerRoutes(app, s)
	// The AGENTIC BOOKKEEPER & DILIGENCE suite (agentic.go): balanced manual/AI journal
	// entries, automated accrual/prepaid/depreciation schedules, agentic month-end close
	// with SHA-256 period-lock certificates, and the Republic Reg CF diligence package.
	agenticRoutes(app, s)
	// The ASC 810 MULTI-ENTITY CONSOLIDATION suite (consolidation.go): holding-company
	// entity registry, per-entity isolated ledgers, intercompany eliminations, and NCI.
	consolidationRoutes(app, s)
}

// ledger picks the registry for the requested book (live or sandbox). The two
// are separate SUBSYSTEMS — separate files under the same org — so the choice is
// which registry to ask, never a different name to ask it for.
func (s *state) ledger(sandbox bool) *cloud.OrgStore[*store] {
	if sandbox {
		return s.sandbox
	}
	return s.live
}

// storeFor is the ONE way this package reaches the org's default book store: it names
// the database through orgns.OrgNamespace — the single check a validated org passes —
// and asks the chosen registry for that name.
func (s *state) storeFor(org string, sandbox bool) (*store, error) {
	return s.storeForEntity(org, "", sandbox)
}

// storeForEntity opens either the org's default ledger (entityID == "") or an isolated
// per-entity double-entry ledger under the org (entityID != "") using OrgNamespace's
// group slot. Empty entityID stays identical to storeFor with zero regressions.
func (s *state) storeForEntity(org, entityID string, sandbox bool) (*store, error) {
	entityID = strings.TrimSpace(entityID)
	if entityID != "" {
		norm, err := normalizeEntityID(entityID)
		if err != nil {
			return nil, err
		}
		entityID = norm
	}
	ns, err := principal.OrgNamespace(org, entityID)
	if err != nil {
		return nil, err
	}
	return s.ledger(sandbox).For(ns)
}

// shipLedger is the ship-before-ack step: it names the same database the write
// went to and ships THAT one, so a write and its ship can never address
// different files.
func (s *state) shipLedger(org string, sandbox bool) (acked bool, err error) {
	return s.shipLedgerEntity(org, "", sandbox)
}

// shipLedgerEntity durably ships either the org's root ledger (entityID == "") or an
// isolated per-entity ledger (entityID != "").
func (s *state) shipLedgerEntity(org, entityID string, sandbox bool) (acked bool, err error) {
	entityID = strings.TrimSpace(entityID)
	if entityID != "" {
		norm, err := normalizeEntityID(entityID)
		if err != nil {
			return false, err
		}
		entityID = norm
	}
	ns, err := principal.OrgNamespace(org, entityID)
	if err != nil {
		return false, err
	}
	return s.ledger(sandbox).Sync(ns)
}

// syncLedger ingests one org's commerce transactions into one ledger, then ships the
// store to its durable object (best-effort) so the postings survive a rolling deploy.
func (s *state) syncLedger(ctx context.Context, org string, sandbox bool) (int, error) {
	st, err := s.storeFor(org, sandbox)
	if err != nil {
		return 0, err
	}
	posted, err := ingestOrgWith(ctx, s.source, s.cost, st, org, sandbox, func(err error) {
		s.log.Warn("books reference link failed; contribution reads stay incomplete until the next delivery links them",
			"org", org, "sandbox", sandbox, "err", err)
	})
	if err != nil {
		return posted, err
	}
	if posted > 0 {
		if _, serr := s.shipLedger(org, sandbox); serr != nil {
			s.log.Warn("books durable sync degraded", "org", org, "sandbox", sandbox, "err", serr)
		}
	}
	return posted, nil
}

// ── the posting source: the ledger, asked by name ──────────────────────────

// ledgerReader reads one org's money movements from the process that owns the
// ledger, over the internal plane.
//
// It used to be an HTTP read — GET /v1/billing/transactions — sent through the
// commerce transport.
// That transport does not reach a network when commerce is co-resident: it
// dispatches the request back into THIS binary's own router by path, and
// /v1/billing/transactions is registered nowhere here (commerce's own
// api.Route() bundle is behind //go:build cloud and is never compiled in). So
// the read was a 404 wearing an upstream failure's clothes. Split into per-app
// binaries it was worse: the base URL is empty in every process but commerce's,
// the reader reported itself "not configured", and the books ingested nothing
// at all — silently, for as long as that shape has shipped.
//
// A peer is reached BY NAME. There is no URL, no service token, and nothing for
// a deployment to configure, so there is no configuration that can be wrong.
type ledgerReader struct{}

// txnLimit is what the peer returns in one page, stated here so the number a
// reader expects and the number the ledger sends are one fact. It matches
// commerce's usageReadLimit.
const txnLimit = 2000

// transactions reads the org's ledger entries, newest first, bounded to one page.
//
// The ORG rides the call — cloud.For states the tenant for a read with no
// request behind it — because a caller that could name the org in an argument
// could post another tenant's money into these books.
//
// ABSENCE IS THE ROUTER'S WORD. cloud.ErrNoPeer means this deployment runs no
// commerce, and only then are there honestly no rows to ingest. Every other
// error is an OUTAGE and is returned as one: a dead ledger read as an empty one
// would advance the ingestion cursor over a gap nobody could see afterwards.
func (ledgerReader) transactions(ctx context.Context, org string, sandbox bool) ([]commerceTxn, error) {
	reply, err := commerce.FinanceTxns(cloud.For(ctx, org), &client.TxnsIn{Test: sandbox, Limit: txnLimit})
	if err != nil {
		if errors.Is(err, cloud.ErrNoPeer) {
			return nil, nil // no commerce in this fleet: nothing to post, honestly
		}
		return nil, fmt.Errorf("books: commerce ledger read: %w", err)
	}
	if reply == nil {
		// A void reply is not an empty ledger. Nothing was read, so nothing is known.
		return nil, errors.New("books: commerce answered nothing")
	}
	rows := make([]commerceTxn, 0, len(reply.Rows))
	for _, t := range reply.Rows {
		// A ledger row is a figure that lands in a general ledger, and a debit is
		// routinely finer than a cent (0.00589 USD is a real row). RoundMinor is
		// the explicit display rounding; Minor's exactness guard would turn every
		// such row into a failed ingestion.
		cents, cerr := t.Amount.RoundMinor()
		if cerr != nil {
			return nil, fmt.Errorf("books: ledger entry %s: %w", t.ID, cerr)
		}
		rows = append(rows, commerceTxn{
			ID: t.ID,
			// The kind arrives as the LEDGER'S own spelling and is parsed back with
			// the one recognizer. This reader used to match string literals —
			// "deposit", "withdraw" — against entries the ledger has always written
			// as finance.deposit and finance.usage, so nothing ever classified and
			// every posting was skipped. Nothing failed; the strings just never met.
			Kind:      finance.ParseKind(t.Kind),
			Amount:    cents,
			Currency:  strings.ToLower(t.Amount.Currency),
			Tags:      t.Ref,
			Notes:     t.Memo,
			CreatedAt: time.Unix(t.CreatedAt, 0).UTC().Format(time.RFC3339),
		})
	}
	return rows, nil
}

// sandboxQuery reads the ?sandbox=true toggle a handler still untyped uses to select the
// ledger. It is sandboxOf (typed.go) read off a request — one rule, two readers, so the
// typed ops and the raw handlers beside them can never disagree about which books answer.
func sandboxQuery(c *zip.Ctx) bool { return sandboxOf(c.Query("sandbox")) }
