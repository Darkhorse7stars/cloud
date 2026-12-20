package host

// Tests for the ONE spend predicate and the gate that applies it.
//
// They drive real requests through the zip/fiber stack against a fake finance
// ledger published on the SAME process-wide client the ai gate and the edge meter
// resolve through (finance.Publish), so the address the gate reads is the address a
// debit would write. Nothing about the predicate is mocked.

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cloud "hanzo.ai/cloud/sdk"

	"hanzo.ai/account"
	"hanzo.ai/cloud/finance"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/money"
	"zap-proto.io/zip"
)

// ── harness ─────────────────────────────────────────────────────────────────────

// spendLedger is an in-memory finance ledger. It answers every address with the same
// balance (the tables are about the VERDICT), but records the address it was asked
// for so a dedicated test can assert the gate reads the wallet the debit writes.
type spendLedger struct {
	credit  money.Amount
	err     error
	reads   int
	ledger  string // last Balance() org
	account string // last Balance() subject
}

// publishLedger installs a fake ledger as the process-wide money client, restoring the
// prior one on cleanup. nil models a split deploy: no co-resident money layer.
func publishLedger(t *testing.T, f *spendLedger) {
	t.Helper()
	prev := finance.Current()
	if f == nil {
		finance.Publish(nil)
	} else {
		finance.Publish(f)
	}
	t.Cleanup(func() { finance.Publish(prev) })
}

// atto builds an exact 18-decimal credit amount from a whole-atto integer, so the
// admit boundary is asserted at the true unit — no cents, no rounding.
func atto(n int64) money.Amount { return money.FromAtto(big.NewInt(n)) }

// switches installs a platform-switch reader for the duration of a test. This is the
// ONLY way enforcement turns on, which is itself the property under test.
func switches(t *testing.T, on map[string]bool) {
	t.Helper()
	SetSwitchReader(func(k string) bool { return on[k] })
	t.Cleanup(func() { SetSwitchReader(nil) })
}

// planStub is the subscription authority. paid/err drive the licence leg.
type planStub struct {
	paid bool
	err  error
	// CommerceClient is embedded (nil) purely so planStub satisfies the interface
	// SpendGate takes; only ActivePaidPlan is ever called.
	cloud.CommerceClient
}

// spendProbe mounts SpendGate ahead of a terminal 200 handler, so a test asserts the
// verdict by status: 200 = admitted (reached the handler), 402 = refused by the gate.
func spendProbe(commerce cloud.CommerceClient) *zip.App {
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10})
	app.Use(SpendGate(commerce))
	h := func(c *zip.Ctx) error { return c.JSON(200, map[string]string{"ok": "served"}) }
	for _, p := range []string{"/v1/chat/completions", "/v1/models", "/v1/billing/credit", "/v1/ml/train", "/v1/health"} {
		app.Raw(http.MethodPost, p, h)
		app.Raw(http.MethodGet, p, h)
	}
	return app
}

// call drives one request and returns status + body.
func call(t *testing.T, app *zip.App, method, path string, hdr map[string]string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 4096)
	n, _ := resp.Body.Read(buf)
	return resp.StatusCode, buf[:n]
}

// member is a plain validated, non-admin principal in org `hanzo` — precisely the
// self-serve signup shape the free-inference hole lives in.
var member = map[string]string{
	"X-User-Id":    "u_1",
	"X-User-Name":  "stranger",
	"X-Org-Id":     "hanzo",
	"X-User-Owner": "hanzo",
}

// TestBillableIsNotPrice is the regression that names the whole bug. Authorization
// and pricing were ONE int64: DefaultPrice returns 0 for every inference path (so the
// subsystems can self-meter without double-billing) and BillingGate read `cents <= 0`
// as "do not gate". Pricing at zero therefore silently un-AUTHORIZED the path. If
// these two ever agree again, the leak is back.
func TestBillableIsNotPrice(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/ai/chat", "/v1/ml/train"} {
		if priced := cloud.DefaultPrice(http.MethodPost, path); priced != 0 {
			t.Fatalf("%s: DefaultPrice = %d, want 0 (the subsystem self-meters)", path, priced)
		}
		if !Billable(http.MethodPost, path) {
			t.Fatalf("%s: priced at 0 AND not billable — that fusion is the free-inference hole", path)
		}
	}
}

func TestBillable(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
		why          string
	}{
		// The free-inference hole: every path a paid upstream serves.
		{"POST", "/v1/chat/completions", true, "the default chat surface"},
		{"POST", "/v1/messages", true, "the Anthropic-shaped surface zen also claims"},
		{"POST", "/v1/completions", true, "legacy completions"},
		{"POST", "/v1/embeddings", true, "embeddings call a paid upstream too"},
		{"POST", "/v1/responses", true, "the responses surface"},
		{"POST", "/v1/decisions", true, "decisions call the decision service, priced per call"},
		{"POST", "/v1/ai/chat", true, "ai's own tree"},

		// The non-LLM auth-not-balance gap — the same predicate, not a second one.
		{"POST", "/v1/ml/train", true, "provisioned compute"},
		// The address storage actually serves. It read /v1/s3/bucket, singular,
		// which reaches no app: it was billable only because provisioning's row
		// claimed the bare /v1/s3 with no route behind it, so a routing claim
		// nothing served was widening the metered tree over a neighbour's root.
		{"POST", "/v1/s3/buckets", true, "object storage data plane"},
		{"POST", "/v1/agent/run", true, "per-run agent fee"},
		{"POST", "/v1/security/scan", true, "scan fee"},

		// Reads are NEVER billable. Gating them has already caused one outage, and a
		// balance view that 402s is unusable.
		{"GET", "/v1/chat/completions", false, "a read never spends"},
		{"HEAD", "/v1/ml/train", false, "a read never spends"},
		{"OPTIONS", "/v1/chat/completions", false, "CORS preflight must never 402"},

		// Except where the READ IS the paid unit. These four spend a provider's money
		// on GET, so the verb says nothing and the operation says everything.
		{"GET", "/v1/code/ask", true, "the answer is synthesized through the metered AI client"},
		{"GET", "/v1/code/search", true, "the semantic tier embeds the query"},
		{"GET", "/v1/websearch/search", true, "a bought engine's answer is debited"},
		{"GET", "/v1/s3/buckets", true, "the object plane's guard meters every request it wraps"},
		{"GET", "/v1/s3/buckets/acme/objects/deck.pdf", true, "the same guard, deeper in the tree"},
		{"HEAD", "/v1/s3/buckets/acme/objects/deck.pdf", true, "a HEAD reaches the same guard"},
		{"GET", "/V1/CODE/ASK", true, "the router serves it, so the money rule reaches it"},

		// And only there. The neighbours on the same metered surfaces are ordinary
		// reads and stay free, which is what keeps the exception an exception.
		{"GET", "/v1/code/tree", false, "reading the index spends nothing"},
		{"GET", "/v1/code/file", false, "reading a file spends nothing"},
		{"GET", "/v1/s3/health", false, "a probe is never billed"},
		{"GET", "/v1/agent/runs", false, "reading a run back spends nothing"},
		{"GET", "/v1/codex/ask", false, "a neighbour of the name, not the name"},

		// The path to payment, and the surfaces that render it.
		{"POST", "/v1/billing/credit", false, "topping up must not require credit"},
		{"POST", "/v1/billing/webhooks/square", false, "gating an inbound payment webhook loses payments"},
		{"POST", "/v1/commerce/checkout", false, "the checkout plane"},
		{"POST", "/v1/iam/token", false, "you must be able to sign in"},
		{"POST", "/v1/admin/grants", false, "the cockpit holds this gate's kill switch"},
		{"POST", "/v1/signin", false, "session bootstrap"},
		{"POST", "/anything", false, "non-/v1 is the SPA shell"},

		// Sharing a chat spends nothing, under the agent tree that otherwise does:
		// making a link, opening one, the list of chats shared with you, and ending
		// a link or a viewer's access. The round and the record beside them stay
		// billable.
		{"POST", "/v1/agent/chat/conversations/c1/shares", false, "making a link spends nothing"},
		{"DELETE", "/v1/agent/chat/conversations/c1/shares/s1", false, "a revoke is never paywalled"},
		{"DELETE", "/v1/agent/chat/conversations/c1/shares/s1/viewers/v1", false, "removing a viewer is never paywalled"},
		{"POST", "/v1/agent/chat/shares/read", false, "a reader is never charged"},
		{"GET", "/v1/agent/chat/shared/s1", false, "reading a chat shared with you"},
		{"DELETE", "/v1/agent/chat/shares/s1", false, "an admin's revoke is never paywalled"},
		{"DELETE", "/V1/AGENT/CHAT/SHARES/S1/", false, "the route the router matches, whatever the spelling"},
		{"POST", "/v1/agent/chat", true, "the round calls a model"},
		{"POST", "/v1/agent/chat/conversations", true, "the record endpoint is not part of sharing"},
		{"POST", "/v1/agent/chat/conversations//shares", true, "an empty segment names no conversation"},
		{"POST", "/v1/agent/chat/sharesx", true, "a neighbour of the name, not the name"},

		// The other number of a capability's name routes to the same handlers,
		// so it is billed the same, and sharing stays free under it too.
		{"POST", "/v1/agents/chat", true, "the round, spelled plural"},
		{"POST", "/V1/AGENTS/CHAT", true, "the round, plural and upper case"},
		{"POST", "/v1/agents/chat/shares/read", false, "opening a link, spelled plural"},
		{"DELETE", "/v1/agents/chat/conversations/c1/shares/s1", false, "a revoke, spelled plural"},
		{"POST", "/V1/CHAT/COMPLETIONS", true, "the router matches it, so the money rule does"},

		// Not metered: telemetry ingest and liveness spend nobody's money.
		{"POST", "/v1/o11y/ingest", false, "telemetry ingest is not user-billable"},
		{"POST", "/v1/ml/health", false, "a probe is never billed"},
	}
	for _, tc := range cases {
		if got := Billable(tc.method, tc.path); got != tc.want {
			t.Errorf("Billable(%s %s) = %v, want %v — %s", tc.method, tc.path, got, tc.want, tc.why)
		}
	}
}

func TestSpendGate(t *testing.T) {
	broke := errors.New("commerce unreachable")
	cases := []struct {
		name     string
		enforced bool
		plans    *planStub
		ledger   *spendLedger
		hdr      map[string]string
		path     string
		method   string
		want     int
		reason   string
	}{
		{
			name: "DARK by default: a $0 stranger is admitted and NO authority is consulted",
			// This is the shipped posture, and the flip is now safe to make: a new
			// customer org is funded by the rung below the refusal (starter.go), so
			// enforcement no longer 402s a legitimate signup on day one. The caller
			// here is in the SHARED SIGNUP ORG, which the rung deliberately never
			// funds — a login is not an account — so this row's verdict is the same
			// with the rung in place as without it.
			enforced: false, plans: &planStub{}, ledger: &spendLedger{credit: atto(0)},
			hdr: member, want: 200,
		},
		{
			name:     "THE HOLE: enforced, $0 stranger on the default chat surface → 402",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(0)},
			hdr: member, want: http.StatusPaymentRequired, reason: ReasonUnpaid,
		},
		{
			name:     "subscription, no credit → admit",
			enforced: true, plans: &planStub{paid: true}, ledger: &spendLedger{credit: atto(0)},
			hdr: member, want: 200,
		},
		{
			name:     "credit, no subscription → admit (pay-as-you-go)",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(1)},
			hdr: member, want: 200,
		},
		{
			name:     "ONE ATTO admits — the boundary is Sign() > 0, not a cent",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(1)},
			hdr: member, want: 200,
		},
		{
			name:     "zero atto denies",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(0)},
			hdr: member, want: http.StatusPaymentRequired, reason: ReasonUnpaid,
		},

		// UNKNOWN IS NOT UNPAID, AND IT IS NOT ADMITTED: a caller is admitted only on a
		// standing an authority confirmed, and refused with the retry code otherwise.
		{
			name:     "ledger unreadable + plan says no → UNKNOWN, refused unresolved",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{err: broke},
			hdr: member, want: http.StatusPaymentRequired, reason: ReasonUnresolved,
		},
		{
			name:     "no co-resident ledger + plan says no → UNKNOWN, refused unresolved",
			enforced: true, plans: &planStub{}, ledger: nil,
			hdr: member, want: http.StatusPaymentRequired, reason: ReasonUnresolved,
		},
		{
			name:     "commerce unreachable + $0 wallet → no confirmed standing, refused unresolved",
			enforced: true, plans: &planStub{err: broke}, ledger: &spendLedger{credit: atto(0)},
			hdr: member, want: http.StatusPaymentRequired, reason: ReasonUnresolved,
		},
		{
			name:     "commerce unreachable + ledger unreadable → refused unresolved",
			enforced: true, plans: &planStub{err: broke}, ledger: &spendLedger{err: broke},
			hdr: member, want: http.StatusPaymentRequired, reason: ReasonUnresolved,
		},
		{
			name:     "commerce unreachable + no co-resident ledger → refused unresolved",
			enforced: true, plans: &planStub{err: broke}, ledger: nil,
			hdr: member, want: http.StatusPaymentRequired, reason: ReasonUnresolved,
		},
		{
			name:     "commerce unreachable does NOT refuse a caller the ledger confirms FUNDED",
			enforced: true, plans: &planStub{err: broke}, ledger: &spendLedger{credit: atto(1)},
			hdr: member, want: 200,
		},
		{
			name:     "an unreadable ledger does NOT refuse a subscription commerce confirms",
			enforced: true, plans: &planStub{paid: true}, ledger: &spendLedger{err: broke},
			hdr: member, want: 200,
		},
		{
			name:     "commerce unreachable: the anonymous lane is the route's own gate, never a 402",
			enforced: true, plans: &planStub{err: broke}, ledger: nil,
			hdr: map[string]string{"X-Org-Id": "hanzo"}, want: 200,
		},

		// Legitimate zero-balance paths that MUST survive enforcement.
		{
			name:     "SuperAdmin masquerade never 402s",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(0)},
			hdr: map[string]string{
				"X-User-Id": "u_admin", "X-User-Name": "root", "X-Org-Id": "victim",
				"X-User-Owner": "admin", "X-User-IsAdmin": "true",
			},
			want: 200,
		},
		{
			name:     "anonymous is the route's own 401 to make, never a 402",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(0)},
			hdr:  map[string]string{"X-Org-Id": "hanzo"}, // no X-User-Id ⟹ unvalidated
			want: 200,
		},
		{
			name:     "a READ is never gated, even at $0",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(0)},
			hdr: member, method: http.MethodGet, want: 200,
		},
		{
			name:     "the pay path is never gated, even at $0",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(0)},
			hdr: member, path: "/v1/billing/credit", want: 200,
		},
		{
			name:     "the model catalog stays readable at $0",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(0)},
			hdr: member, path: "/v1/models", want: 200,
		},

		// The non-LLM gap closes through the SAME gate, not a second one.
		{
			name:     "non-LLM provisioning is gated by the same predicate",
			enforced: true, plans: &planStub{}, ledger: &spendLedger{credit: atto(0)},
			hdr: member, path: "/v1/ml/train", want: http.StatusPaymentRequired, reason: ReasonUnpaid,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			switches(t, map[string]bool{SwitchPaywallEnforced: tc.enforced})
			publishLedger(t, tc.ledger)

			path := tc.path
			if path == "" {
				path = "/v1/chat/completions"
			}
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			code, body := call(t, spendProbe(tc.plans), method, path, tc.hdr)
			if code != tc.want {
				t.Fatalf("status = %d, want %d (body=%s)", code, tc.want, body)
			}
			if tc.reason != "" {
				var r Refusal
				if err := json.Unmarshal(body, &r); err != nil {
					t.Fatalf("decode Refusal: %v (body=%s)", err, body)
				}
				if r.Reason != tc.reason {
					t.Fatalf("Refusal.Reason = %q, want %q", r.Reason, tc.reason)
				}
				if r.Error != "payment_required" || r.Message == "" || len(r.Cure) == 0 {
					t.Fatalf("refusal must be actionable: %+v", r)
				}
			}
		})
	}
}

// TestSpendGateReadsTheWalletTheDebitWrites is the property every prior recurrence of
// this bug violated: the gate read the ORG POOL while the debit spent the PERSON's
// wallet. In the shared signup org those are different addresses and the pool is
// funded, so a brand-new $0 account read a six-figure balance and sailed through —
// which is the live free-inference hole (apps/zen/zen.go still gates the pool today).
//
// The address must be principal.WalletOf's: ledger "hanzo", account "hanzo/stranger"
// — NOT the bare org slug, which finance resolves to the pool.
func TestSpendGateReadsTheWalletTheDebitWrites(t *testing.T) {
	switches(t, map[string]bool{SwitchPaywallEnforced: true})
	led := &spendLedger{credit: atto(0)}
	publishLedger(t, led)

	code, body := call(t, spendProbe(&planStub{}), http.MethodPost, "/v1/chat/completions", member)
	if code != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402 (body=%s)", code, body)
	}
	if led.reads == 0 {
		t.Fatal("the gate never read a balance — it cannot be gating on one")
	}
	if led.ledger != "hanzo" {
		t.Fatalf("ledger = %q, want %q (the org whose books hold the wallet)", led.ledger, "hanzo")
	}
	if led.account != "hanzo/stranger" {
		t.Fatalf("account = %q, want %q — reading the bare org slug is the POOL, "+
			"and the funded pool of the shared signup org is exactly what admits every "+
			"free rider", led.account, "hanzo/stranger")
	}
}

// TestSpendGateDarkConsultsNothing pins the kill switch's cost and its honesty: OFF
// must not merely admit, it must consult NO authority at all. A dark gate that still
// reads the ledger would make the switch a performance lie and could take the money
// layer's outage into a path that is supposed to be inert.
func TestSpendGateDarkConsultsNothing(t *testing.T) {
	switches(t, map[string]bool{SwitchPaywallEnforced: false})
	led := &spendLedger{credit: atto(0)}
	publishLedger(t, led)

	if code, body := call(t, spendProbe(&planStub{}), http.MethodPost, "/v1/chat/completions", member); code != 200 {
		t.Fatalf("dark gate must admit: status = %d (body=%s)", code, body)
	}
	if led.reads != 0 {
		t.Fatalf("dark gate consulted the ledger %d times — it must touch no authority", led.reads)
	}
}

// TestSpendGateUnmountedSwitchNeverEnforces is the boot-order safety property: before
// the flag engine mounts, Switch reports false. If that ever inverted, every request
// served during startup would 402.
func TestSpendGateUnmountedSwitchNeverEnforces(t *testing.T) {
	SetSwitchReader(nil)
	publishLedger(t, &spendLedger{credit: atto(0)})
	if code, body := call(t, spendProbe(&planStub{}), http.MethodPost, "/v1/chat/completions", member); code != 200 {
		t.Fatalf("no flag engine mounted must mean no enforcement: status = %d (body=%s)", code, body)
	}
}

// TestStandNeverInventsAnUnpaid is the money-correctness invariant: Unpaid requires
// BOTH authorities to have answered no. Anything less is Unknown, and enforcement —
// not this predicate — decides what to do about that.
func TestStandNeverInventsAnUnpaid(t *testing.T) {
	w := account.PayerOf("", "hanzo/stranger")
	cases := []struct {
		name   string
		lic    Licence
		ledger *spendLedger
		want   Standing
	}{
		{"both said no → the only proven refusal", LicenceNone, &spendLedger{credit: atto(0)}, Unpaid},
		{"licence unknown, wallet empty → UNKNOWN, not unpaid", LicenceUnknown, &spendLedger{credit: atto(0)}, Unknown},
		{"licence says no, ledger unreadable → UNKNOWN", LicenceNone, &spendLedger{err: errors.New("down")}, Unknown},
		{"licence says no, no ledger published → UNKNOWN", LicenceNone, nil, Unknown},
		{"active licence short-circuits, ledger untouched", LicenceActive, nil, Subscribed},
		{"one atto is credit", LicenceNone, &spendLedger{credit: atto(1)}, Funded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			publishLedger(t, tc.ledger)
			if got := Stand(context.Background(), tc.lic, AllowanceUnknown, w); got != tc.want {
				t.Fatalf("Stand = %v, want %v", got, tc.want)
			}
			if tc.want == Unknown && Unknown.Admits() {
				t.Fatal("Unknown must never admit on its own merits")
			}
		})
	}
}

// TestStandSubscribedNeverReadsTheLedger pins the cheapest-decisive-first order: an
// entitled caller must not pay a ledger round trip on every request.
func TestStandSubscribedNeverReadsTheLedger(t *testing.T) {
	led := &spendLedger{credit: atto(0)}
	publishLedger(t, led)
	if got := Stand(context.Background(), LicenceActive, AllowanceUnknown, account.PayerOf("", "acme/bob")); got != Subscribed {
		t.Fatalf("Stand = %v, want Subscribed", got)
	}
	if led.reads != 0 {
		t.Fatalf("a subscribed caller read the ledger %d times; the legs are ordered to avoid that", led.reads)
	}
}

// THE ALLOWANCE LEG CAN ONLY EVER REMOVE AN ADMISSION, so every uncertainty must
// still admit. Refusing a paying customer because a counter was unreadable is a
// worse failure than serving one request past a bound, and this ladder already
// takes that side everywhere else.
//
// The shape being pinned is "allowance first, then credit": a plan INCLUDES
// usage, prepaid credit is money bought separately, so a subscriber who has spent
// their included usage falls through to the credit leg and pays as they go. They
// are refused only when they have neither.
func TestAllowanceOnlyEverRemovesAnAdmission(t *testing.T) {
	w := account.PayerOf("", "hanzo/subscriber")

	cases := []struct {
		name   string
		lic    Licence
		allow  Allowance
		ledger *spendLedger
		want   Standing
	}{
		// Uncertainty admits. All three are reachable today: no reader wired, a
		// plan that declares no windows, a ledger that did not answer.
		{"allowance unknown → the subscriber is admitted, as before", LicenceActive, AllowanceUnknown, nil, Subscribed},
		{"inside the windows → admitted without touching the ledger", LicenceActive, AllowanceWithin, nil, Subscribed},

		// Spent allowance falls THROUGH to credit rather than refusing outright.
		{"spent, but funded → pays as they go", LicenceActive, AllowanceSpent, &spendLedger{credit: atto(1)}, Funded},
		{"spent and no credit → the only proven refusal", LicenceActive, AllowanceSpent, &spendLedger{credit: atto(0)}, Unpaid},

		// A spent allowance must never turn an UNREADABLE ledger into a refusal:
		// that would refuse a subscriber on the strength of one broken read.
		{"spent, ledger unreadable → UNKNOWN, never unpaid", LicenceActive, AllowanceSpent, &spendLedger{err: errors.New("down")}, Unknown},
		{"spent, no ledger published → UNKNOWN", LicenceActive, AllowanceSpent, nil, Unknown},

		// The leg says nothing about a caller who has no subscription at all.
		{"no licence, allowance irrelevant → unchanged", LicenceNone, AllowanceSpent, &spendLedger{credit: atto(0)}, Unpaid},
		{"no licence but funded → unchanged", LicenceNone, AllowanceSpent, &spendLedger{credit: atto(1)}, Funded},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			publishLedger(t, tc.ledger)
			if got := Stand(context.Background(), tc.lic, tc.allow, w); got != tc.want {
				t.Fatalf("Stand(%v, %v) = %v, want %v", tc.lic, tc.allow, got, tc.want)
			}
		})
	}
}

// Every spelling the host routes to a capability — the other grammatical number
// of its name — is billed exactly as the published address is, at the root and
// under it. The host rewrites the spelling before routing; Billable reads the
// same rewrite, so the answer never depends on which runs first.
func TestEverySpellingIsBilledAsItsAddress(t *testing.T) {
	checked := 0
	for _, a := range manifest.Apps {
		spellings := []string{manifest.Plural(a.Name)}
		if strings.HasSuffix(a.Name, "s") {
			spellings = append(spellings, strings.TrimSuffix(a.Name, "s"))
		}
		for _, p := range a.Prefixes {
			for _, other := range spellings {
				segs := strings.Split(p, "/")
				for i, seg := range segs {
					if seg == a.Name {
						segs[i] = other
					}
				}
				alias := strings.Join(segs, "/")
				if alias == p || manifest.Normalize(alias) != p {
					continue
				}
				checked++
				for _, tail := range []string{"", "/x", "/x/y"} {
					for _, method := range []string{http.MethodPost, http.MethodGet} {
						if got, want := Billable(method, alias+tail), Billable(method, p+tail); got != want {
							t.Errorf("Billable(%s %s) = %v, but %s%s answers %v", method, alias+tail, got, p, tail, want)
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no spelling the host rewrites was found; the table checked nothing")
	}
	t.Logf("%d spellings checked", checked)
}

func (f *spendLedger) Balance(_ context.Context, org, subject, _ string, _ bool) (money.Amount, error) {
	f.reads++
	f.ledger, f.account = org, subject
	if f.err != nil {
		return money.Zero(), f.err
	}
	return f.credit, nil
}

func (f *spendLedger) Deposit(context.Context, money.DepositInput) (string, error) { return "", nil }

func (f *spendLedger) RecordUsage(context.Context, money.UsageInput) error { return nil }

func (f *spendLedger) SumUsageSince(context.Context, string, bool, string, string, int64) (int64, error) {
	return 0, nil
}

func (p *planStub) ActivePaidPlan(context.Context, string) (string, bool, error) {
	if p.err != nil {
		return "", false, p.err
	}
	return "pro", p.paid, nil
}
