package cloud_test

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"zap-proto.io/zip"
)

// The tenant boundary ACROSS the internal plane.
//
// An aggregator reads another app's per-org data by asking that app over this
// socket, so "whose data is this?" is answered on the wire rather than by a Go
// call in one address space. That makes it exactly the shape of bug this fleet
// has already shipped once: an org-scoped list that returned 200 with another
// tenant's rows because a scope filter was quietly dropped.
//
// So the boundary is asserted adversarially against the REAL transport — a real
// socket, real ops, real identity forwarding — not a stub. The rule under test
// is the one every org-scoped op must follow:
//
//	the org comes from the CALLER, never from the argument.

// books stands in for any per-org store: a map that must only ever be read at
// the key the caller's identity names.
var books = map[string]int64{"acme": 5000, "initech": 99}

// serveBank publishes an op with the canonical scoping rule on a real socket,
// so what the tests below attack is the real declare/call path.
func serveBank(t *testing.T) {
	t.Helper()
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))

	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, AppName: "bank"})
	app.Post("/bank/balance",
		func(ctx context.Context, in *client.BalanceIn) (*client.Balance, error) {
			// Fail CLOSED on an absent tenant. Answering with a default, the first
			// key, or zero would each be a different way of inventing an answer
			// nobody is authorized to receive.
			who := cloud.Who(ctx).Org
			if who == "" {
				return nil, zip.ErrForbidden("no org on the call")
			}
			return &client.Balance{Amount: client.Money{
				Decimal:  decimalOf(books[who]),
				Currency: "USD",
			}}, nil
		}, zip.WithOperationID("bank_balance"))

	go func() { _ = app.Listen(zip.SocketPath("bank")) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	waitFor(t, "bank")
}

func decimalOf(cents int64) string {
	return strconv.FormatFloat(float64(cents)/100, 'f', 2, 64)
}

func waitFor(t *testing.T, app string) {
	t.Helper()
	for range 200 {
		if c, derr := net.Dial("unix", zip.SocketPath(app)); derr == nil {
			_ = c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never began listening", zip.SocketPath(app))
}

// ask drives one real round trip over the socket.
func ask(ctx context.Context, in *client.BalanceIn) (*client.Balance, error) {
	return cloud.Ask[client.BalanceIn, client.Balance](ctx, "bank", "bank_balance", in)
}

// The adversarial case: a caller acting for acme must NEVER be able to read
// initech, no matter what it puts in the argument or the subject.
func TestTenantScopesTheAnswer(t *testing.T) {
	serveBank(t)

	got, err := ask(cloud.For(context.Background(), "acme"), &client.BalanceIn{Currency: "usd"})
	if err != nil {
		t.Fatalf("acme read: %v", err)
	}
	if got.Amount.Decimal != "50.00" {
		t.Fatalf("acme read %s, want 50.00", got.Amount.Decimal)
	}

	// Every attempt to name the other tenant in the ARGUMENT. None can work,
	// because the input type has no field that names an org — see the structural
	// test below — and the subject is not one.
	for _, subject := range []string{"initech", "initech/admin", "../initech", "acme initech"} {
		got, err := ask(cloud.For(context.Background(), "acme"), &client.BalanceIn{
			Subject: subject, Currency: "usd",
		})
		if err != nil {
			t.Fatalf("subject %q: %v", subject, err)
		}
		if got.Amount.Decimal != "50.00" {
			t.Fatalf("subject %q read %s — it reached another tenant", subject, got.Amount.Decimal)
		}
	}
}

// No caller identity at all is REFUSED, not defaulted. An unattributed call that
// reads the first tenant it finds is the same bug wearing a different hat.
func TestNoTenantIsRefused(t *testing.T) {
	serveBank(t)

	_, err := ask(context.Background(), &client.BalanceIn{Currency: "usd"})
	if err == nil {
		t.Fatal("a call with no org was answered")
	}
	if !strings.Contains(err.Error(), "no org") {
		t.Fatalf("refusal did not name the reason: %v", err)
	}
}

// The STRUCTURAL half of the rule, and the one that keeps holding after every
// future edit: no input on this plane may carry an org. If a field named Org
// ever appears on one, a caller can name the tenant it is answered for, and
// every guard above becomes advisory.
func TestNoPlaneInputCanNameAnOrg(t *testing.T) {
	inputs := []any{
		client.AuthorizeIn{}, client.RecordIn{}, client.BalanceIn{}, client.TxnsIn{},
		client.SecretIn{}, client.FilesIn{}, client.Visibility{}, client.ReserveIn{},
		client.FlagIn{},
		// The platform's own configuration of a product: the org is the reserved
		// platform org, never an argument.
		client.Product{}, client.FleetConfig{},
		// What a run carries of its person and its org: the person and the org
		// are both the caller, so neither op takes an argument at all — and a
		// run's relayed MCP request names a server within the caller's org.
		client.PrefsIn{}, client.KitIn{}, client.RelayIn{},
		// The billing family, which is where the rule is easiest to break: every
		// one of these carries a SUBJECT, and a subject is a wallet inside the
		// org the caller already pinned. One field named Org beside it and the
		// same input would name the tenant instead of an account within it.
		client.SubjectIn{}, client.CallerIn{}, client.HoldersIn{},
		client.TransactionsIn{}, client.InvoicesIn{}, client.RaiseIn{}, client.InvoiceRef{},
		client.AlertSpec{}, client.AlertPatch{}, client.AlertRef{}, client.CapIn{},
		client.CryptoMintIn{}, client.CryptoDepositIn{}, client.WireIn{},
		// A decision's captured states and its corrections: the org that paid for
		// the decision is the caller ai states, never a field.
		client.CaptureIn{}, client.CorrectIn{}, client.DecisionIn{}, client.UncorrectIn{},
		// What a person made, and the background work that made it: the org and
		// the owner are both the caller, so a sibling can file an item or a job
		// for nobody else.
		client.LibraryPutIn{}, client.LibraryRef{}, client.JobTrackIn{},
	}
	for _, in := range inputs {
		typ := reflect.TypeOf(in)
		for field := range typ.Fields() {
			if name := field.Name; name == "Org" || name == "Owner" {
				t.Errorf("%s.%s: a plane input must not name a tenant — the org rides the caller",
					typ.Name(), name)
			}
		}
	}
}

// A refusal crosses with the status the op chose. 402 vs 403 vs 404 vs 503 is
// "unfunded" vs "not yours" vs "no such thing" vs "not ready", and collapsing
// them is how a board ends up lying about why something failed.
func TestStatusCrossesWhole(t *testing.T) {
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, AppName: "moody"})
	app.Post("/moody/refuse",
		func(context.Context, *struct{}) (*struct{}, error) {
			return nil, zip.Errorf(402, "add funds")
		}, zip.WithOperationID("moody_refuse"))
	go func() { _ = app.Listen(zip.SocketPath("moody")) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	waitFor(t, "moody")

	_, err := cloud.Ask[struct{}, struct{}](context.Background(), "moody", "moody_refuse", &struct{}{})
	if err == nil {
		t.Fatal("a refusal was reported as success")
	}
	var he *zip.HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("status did not survive the crossing: %v", err)
	}
	if he.Status != 402 {
		t.Fatalf("status %d, want 402", he.Status)
	}
}

// An app that is not running names the app it could not reach, rather than
// returning a zero value. A zero balance and an unreachable ledger must never
// look alike.
func TestAbsentPeerNamesTheApp(t *testing.T) {
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	_, err := cloud.Ask[struct{}, struct{}](context.Background(), "nowhere", "nowhere_op", &struct{}{})
	if err == nil {
		t.Fatal("a call to an app that is not running succeeded")
	}
	if !strings.Contains(err.Error(), "nowhere") {
		t.Fatalf("error does not name the app: %v", err)
	}
}

// Re-pointing a context that already carries a parked tenant (an admin request
// context or cloud.As) must move BOTH principal.Acting and zip.Caller so a
// co-resident zip.Here callee reading cloud.Tenant never answers the original
// tenant's books.
func TestForMovesBothCallerAndParkedTenant(t *testing.T) {
	serveBank(t)

	// Simulate a validated request parked on "admin" (plus OrgAdmin).
	adminReq := cloud.For(
		zip.WithCaller(context.Background(), zip.Caller{Org: "admin", User: "admin/z", Admin: true, OrgAdmin: true}),
		"admin",
	)
	repointed := cloud.For(adminReq, "acme")
	if got, ok := cloud.Tenant(repointed); !ok || got != "acme" {
		t.Fatalf("cloud.Tenant = %q, %v — want acme, true (parked admin must not shadow)", got, ok)
	}
	if who := cloud.Who(repointed); who.Org != "acme" || who.OrgAdmin {
		t.Fatalf("cloud.Who = %+v — want Org=acme, OrgAdmin=false", who)
	}
	got, err := ask(repointed, &client.BalanceIn{Currency: "usd"})
	if err != nil {
		t.Fatalf("repointed ask: %v", err)
	}
	if got.Amount.Decimal != "50.00" {
		t.Fatalf("repointed ask read %s, want 50.00", got.Amount.Decimal)
	}

	cleared := cloud.For(repointed, "")
	if org, ok := cloud.Tenant(cleared); ok {
		t.Fatalf("cleared cloud.Tenant = %q, true — want none, false", org)
	}
}
