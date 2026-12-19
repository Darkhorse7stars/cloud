// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/auto"
	"hanzo.ai/cloud/apps/notify"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/once"
	"hanzo.ai/cloud/sdk/plane"
	"hanzo.ai/cloud/sdk/secret"
	commercestore "hanzo.ai/commerce/api/store"
	billingworkflows "hanzo.ai/commerce/billing/workflows"
	commercedatastore "hanzo.ai/commerce/datastore"
	commercemail "hanzo.ai/commerce/mail"
	commerceorder "hanzo.ai/commerce/models/order"
	commerceorg "hanzo.ai/commerce/models/organization"
	commercepay "hanzo.ai/commerce/models/payment"
	"hanzo.ai/commerce/payment/processor"
	"hanzo.ai/commerce/secrets"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	tasks "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type fakeSecretStore map[string]string

func (f fakeSecretStore) GetSecret(_ context.Context, ref string) ([]byte, error) {
	v, ok := f[ref]
	if !ok {
		// A secret the store does not hold is secret.ErrNone to every reader of the
		// store, and commerce's own sentinel to commerce.
		return nil, fmt.Errorf("%w (%w)", secret.ErrNone, secrets.ErrNotFound)
	}
	return []byte(v), nil
}

func (f fakeSecretStore) PutSecret(_ context.Context, ref string, v []byte) error {
	f[ref] = string(v)
	return nil
}

func (f fakeSecretStore) DeleteSecret(_ context.Context, ref string) error {
	delete(f, ref)
	return nil
}

func (f fakeSecretStore) Sign(context.Context, string, []byte) ([]byte, error) {
	return nil, errors.New("sign unsupported")
}

func TestCheckoutHost_CrossTenantStripeIsolationThroughMountedCloud(t *testing.T) {
	_ = surfaceApp(t)

	prevSecrets := secrets.Get()
	t.Cleanup(func() { secrets.Set(prevSecrets) })

	// Platform-level Stripe accounts exist in the process; a tenant store with
	// no Stripe keys of its own must NEVER inherit or advertise them.
	restoreAccounts := processor.SetAccounts(processor.Stripe, []processor.Account{
		{ID: "test", Secrets: map[string]string{"secretKey": "sk_test_platform_only", "publishableKey": "pk_test_platform_only"}},
		{ID: "live", Secrets: map[string]string{"secretKey": "sk_live_platform_only", "publishableKey": "pk_live_platform_only"}},
	})
	t.Cleanup(restoreAccounts)

	// Another org (acme) has its own Stripe keys in KMS; carbon has none.
	secrets.Set(fakeSecretStore{
		"orgs/acme/stripe/STRIPE_TEST_ACCESS_TOKEN":    "sk_test_acme_only",
		"orgs/acme/stripe/STRIPE_TEST_PUBLISHABLE_KEY": "pk_test_acme_only",
	})

	for _, mode := range []string{"test", "live"} {
		carbon := &commerceorg.Organization{Name: "carbon", NativeCheckout: mode}
		if _, err := commercestore.PaymentsFor(context.Background(), carbon); !errors.Is(err, commercestore.ErrPaymentsNotConfigured) {
			t.Fatalf("mode=%s: PaymentsFor(carbon) = %v, want ErrPaymentsNotConfigured", mode, err)
		}
		provs, err := commercestore.StorefrontPaymentProviders(context.Background(), carbon)
		if err != nil {
			t.Fatalf("mode=%s: StorefrontPaymentProviders(carbon): %v", mode, err)
		}
		for _, p := range provs {
			if p.ID == "pp_stripe_stripe" {
				t.Fatalf("mode=%s: carbon advertised Stripe without owning Stripe keys: %+v", mode, provs)
			}
		}
	}

	// Verify acme (which DOES own its KMS test key) still resolves cleanly in test mode.
	acme := &commerceorg.Organization{Name: "acme", NativeCheckout: "test"}
	if _, err := commercestore.PaymentsFor(context.Background(), acme); err != nil {
		t.Fatalf("PaymentsFor(acme) failed despite owning KMS test key: %v", err)
	}
}

// approveMessage is what the store does for one queued message: ask, then consume,
// through the host's gate.
func approveMessage(org *commerceorg.Organization, digest, key string) (bool, error) {
	ap := commercestore.Approvals
	ref, err := ap.Request(context.Background(), org, commercestore.ApprovalRequest{Scope: "customer.message", Key: key, Digest: digest})
	if err != nil {
		return false, err
	}
	return ap.Consume(context.Background(), org, ref, "customer.message")
}

func TestCheckoutHost_ApproveMessageAuthoritativeConsume(t *testing.T) {
	prevApprove := commercestore.Approvals
	prevConsume := consumeAutoApproval
	commercestore.Approvals = autoApprover{}
	t.Cleanup(func() {
		commercestore.Approvals = prevApprove
		consumeAutoApproval = prevConsume
	})

	_ = surfaceApp(t)

	carbon := &commerceorg.Organization{Name: "carbon"}
	other := &commerceorg.Organization{Name: "other-org"}
	const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	// 1. Fail-closed when Auto peer plane is unavailable.
	consumeAutoApproval = func(context.Context, *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
		return nil, errors.New("auto plane unavailable")
	}
	if ok, err := approveMessage(carbon, digest, "ord_1:confirmation"); ok || err == nil {
		t.Fatalf("unavailable plane = (%v, %v), want (false, err)", ok, err)
	}

	// 2. Authoritative single-use consume state (tenant-bound, digest-bound, replay-resistant).
	var (
		mu          sync.Mutex
		consumedBy  string
		consumeCall int
	)
	consumeAutoApproval = func(ctx context.Context, in *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
		mu.Lock()
		defer mu.Unlock()
		consumeCall++
		org, ok := cloud.Tenant(ctx)
		if !ok || org != "carbon" {
			return nil, zip.ErrForbidden("approval_unknown: cross-org refused")
		}
		if in.Operation != "customer.message" || in.Digest != digest {
			return nil, zip.ErrConflict("approval_payload_hash_mismatch")
		}
		if consumedBy != "" {
			if in.IdempotencyKey == consumedBy {
				return &client.ApprovalConsumeOut{
					Status: "consumed", ReceiptID: "rcpt_1", ApprovalID: "appr_1",
					OrgID: org, Action: in.Operation, PayloadHash: digest, Signature: "sig_1",
				}, nil
			}
			return nil, zip.ErrConflict("approval_already_consumed")
		}
		consumedBy = in.IdempotencyKey
		return &client.ApprovalConsumeOut{
			Status: "consumed", ReceiptID: "rcpt_1", ApprovalID: "appr_1",
			OrgID: org, Action: in.Operation, PayloadHash: digest, Signature: "sig_1",
		}, nil
	}

	// Cross-org denied -> withheld.
	if ok, err := approveMessage(other, digest, "ord_1:confirmation"); ok || err != nil {
		t.Fatalf("cross-org = (%v, %v), want (false, nil)", ok, err)
	}
	// Forged digest denied -> withheld.
	if ok, err := approveMessage(carbon, "forged", "ord_1:confirmation"); ok || err != nil {
		t.Fatalf("forged digest = (%v, %v), want (false, nil)", ok, err)
	}
	// Valid approval -> consumed once and allowed.
	if ok, err := approveMessage(carbon, digest, "ord_1:confirmation"); !ok || err != nil {
		t.Fatalf("valid approval = (%v, %v), want (true, nil)", ok, err)
	}
	// Exact same key crash-retry -> idempotent true.
	if ok, err := approveMessage(carbon, digest, "ord_1:confirmation"); !ok || err != nil {
		t.Fatalf("same-key retry = (%v, %v), want (true, nil)", ok, err)
	}
	// Replay under a different order key -> 409 Conflict -> withheld.
	if ok, err := approveMessage(carbon, digest, "ord_2:confirmation"); ok || err != nil {
		t.Fatalf("replay with different key = (%v, %v), want (false, nil)", ok, err)
	}
	// A self-approval or machine decider (403) and an expired approval (403) are
	// refused by Auto and withheld here.
	for _, msg := range []string{"self_or_machine_approval_forbidden: requester cannot approve own action", "approval_expired: approval has expired", "approval_not_approved: approval is still pending"} {
		consumeAutoApproval = func(context.Context, *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
			return nil, zip.ErrForbidden(msg)
		}
		if ok, err := approveMessage(carbon, digest, "ord_4:confirmation"); ok || err != nil {
			t.Fatalf("%s = (%v, %v), want (false, nil)", msg, ok, err)
		}
	}
	// Unsigned receipt -> fail-closed.
	consumeAutoApproval = func(ctx context.Context, in *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
		return &client.ApprovalConsumeOut{Status: "consumed", OrgID: "carbon", Action: in.Operation, Signature: ""}, nil
	}
	if ok, err := approveMessage(carbon, digest, "ord_3:confirmation"); ok || err != nil {
		t.Fatalf("unsigned receipt = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestCheckoutHost_RegisterAndScheduleCheckoutReleaseOnEmbeddedTasks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := kit.Sockets(t)
	addr := filepath.Join(dir, "tasks.sock")
	eng, err := tasks.Embed(ctx, tasks.EmbedConfig{
		Address:   addr,
		Namespace: checkoutReleaseNS,
		DataDir:   dir,
	})
	if err != nil {
		t.Fatalf("tasks.Embed: %v", err)
	}
	t.Cleanup(func() { _ = eng.Stop(context.Background()) })

	var swept atomic.Int32
	prevWait, prevSweep := waitEmbeddedTasks, sweepCheckouts
	waitEmbeddedTasks = func(context.Context) *tasks.Embedded { return eng }
	sweepCheckouts = func(context.Context, time.Time) (int, error) {
		swept.Add(1)
		return 1, nil
	}
	t.Cleanup(func() {
		waitEmbeddedTasks = prevWait
		sweepCheckouts = prevSweep
	})

	host := &checkoutReleaseHost{lg: luxlog.New("test")}
	if err := host.attach(ctx, eng); err != nil {
		t.Fatalf("checkoutReleaseHost.attach: %v", err)
	}
	t.Cleanup(host.stop)

	// Scheduling a second time on the same engine is idempotent (one recurring workflow).
	cli, err := tasksclient.Dial(tasksclient.Options{
		Address:   eng.Address(),
		Namespace: checkoutReleaseNS,
		Identity:  "commerce-test",
	})
	if err != nil {
		t.Fatalf("tasksclient.Dial: %v", err)
	}
	t.Cleanup(cli.Close)

	if err := billingworkflows.ScheduleCheckoutRelease(ctx, cli); err != nil {
		t.Fatalf("idempotent ScheduleCheckoutRelease: %v", err)
	}

	// Execute one immediate run of CheckoutReleaseWorkflow against the registered
	// host worker to prove RegisterCheckoutRelease wired both workflow & activity.
	run, err := cli.ExecuteWorkflow(ctx, tasksclient.StartWorkflowOptions{
		ID:        "commerce:checkout:release:verify-once",
		TaskQueue: billingworkflows.TaskQueue,
	}, billingworkflows.CheckoutReleaseWorkflow)
	if err != nil {
		t.Fatalf("ExecuteWorkflow(CheckoutReleaseWorkflow): %v", err)
	}
	if err := run.Get(ctx, nil); err != nil {
		t.Fatalf("CheckoutReleaseWorkflow failed: %v", err)
	}
	if swept.Load() < 1 {
		t.Fatalf("swept = %d, want >= 1", swept.Load())
	}
}

// localFakeSMTP is an in-process localhost TCP SMTP server so mounted E2E
// tests exercise real apps/notify -> mail SMTP delivery with ZERO real mail.
type localFakeSMTP struct {
	ln       net.Listener
	host     string
	port     string
	mu       sync.Mutex
	accepted []string
	onData   func(n int, conn net.Conn) bool
	wg       sync.WaitGroup
}

func startLocalFakeSMTP(t *testing.T) *localFakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake smtp: %v", err)
	}
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	f := &localFakeSMTP{ln: ln, host: host, port: port}
	f.wg.Add(1)
	go f.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	return f
}

func (f *localFakeSMTP) serve() {
	defer f.wg.Done()
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.wg.Add(1)
		go f.handle(conn)
	}
}

func (f *localFakeSMTP) handle(conn net.Conn) {
	defer f.wg.Done()
	defer conn.Close()

	r := bufio.NewReader(conn)
	_, _ = conn.Write([]byte("220 127.0.0.1 ESMTP\r\n"))
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			_, _ = conn.Write([]byte("250-127.0.0.1\r\n250 AUTH PLAIN\r\n"))
		case strings.HasPrefix(cmd, "AUTH"):
			_, _ = conn.Write([]byte("235 OK\r\n"))
		case strings.HasPrefix(cmd, "MAIL FROM"), strings.HasPrefix(cmd, "RCPT TO"):
			_, _ = conn.Write([]byte("250 OK\r\n"))
		case cmd == "DATA":
			_, _ = conn.Write([]byte("354 Go ahead\r\n"))
			var body strings.Builder
			for {
				dl, derr := r.ReadString('\n')
				if derr != nil {
					return
				}
				if strings.TrimRight(dl, "\r\n") == "." {
					break
				}
				body.WriteString(dl)
			}
			f.mu.Lock()
			f.accepted = append(f.accepted, body.String())
			n := len(f.accepted)
			hook := f.onData
			f.mu.Unlock()
			if hook != nil && hook(n, conn) {
				return
			}
			_, _ = conn.Write([]byte("250 OK\r\n"))
		case cmd == "QUIT":
			_, _ = conn.Write([]byte("221 Bye\r\n"))
			return
		default:
			_, _ = conn.Write([]byte("250 OK\r\n"))
		}
	}
}

func (f *localFakeSMTP) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.accepted)
}

func (f *localFakeSMTP) setOnData(fn func(n int, conn net.Conn) bool) {
	f.mu.Lock()
	f.onData = fn
	f.mu.Unlock()
}

type mountedCustomerMailEnv struct {
	t      *testing.T
	dir    string
	smtp   *localFakeSMTP
	carbon *commerceorg.Organization
	acme   *commerceorg.Organization
}

func seedAutoApproval(t *testing.T, st *auto.Store, orgName, approvalID, digest string) {
	t.Helper()
	now := time.Now().UTC()
	a, err := st.RequestApproval(context.Background(), auto.Approval{
		ID:            approvalID,
		Org:           orgName,
		RunID:         "run-" + approvalID,
		Step:          "customer-mail",
		Operation:     auto.ScopeCustomerMessage,
		Actor:         "agent:commerce-checkout",
		Target:        "order/confirmation",
		ParamsDigest:  digest,
		Params:        "{}",
		PolicyVersion: 1,
		Approver:      "org:admin",
		Reason:        "approve customer order confirmation",
		Created:       now.Add(-time.Minute).UnixMilli(),
		ExpiresAt:     now.Add(time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("RequestApproval(%s): %v", approvalID, err)
	}
	ok, err := st.DecideApproval(context.Background(), a, "approved", "human:owner@"+orgName+".test", "approved", now.UnixMilli(), 1, digest)
	if err != nil || !ok {
		t.Fatalf("DecideApproval(%s): ok=%v err=%v", approvalID, ok, err)
	}
}

func mountCustomerMailStack(t *testing.T, seedAuto func(st *auto.Store)) *mountedCustomerMailEnv {
	t.Helper()
	t.Setenv(locus.Env, "")
	dir := t.TempDir()
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", dir)

	// Seed the encrypted automations SQLite envelope and close it BEFORE
	// auto.Use opens its single-writer handle so auto.Use sees every approval row.
	if seedAuto != nil {
		st, err := auto.OpenStore(dir)
		if err != nil {
			t.Fatalf("auto.OpenStore: %v", err)
		}
		seedAuto(st)
		if err := st.Close(); err != nil {
			t.Fatalf("auto.Store.Close: %v", err)
		}
	}

	plane.Unbind()
	t.Cleanup(plane.Unbind)
	cloud.ResetPlane()
	t.Cleanup(cloud.ResetPlane)

	smtp := startLocalFakeSMTP(t)
	kms := fakeSecretStore{
		"orgs/hanzo/notify/mail/smtp-host":    smtp.host,
		"orgs/hanzo/notify/mail/smtp-port":    smtp.port,
		"orgs/hanzo/notify/mail/sender-email": "orders@hanzo.test",
	}
	deps := cloud.Deps{KMS: kms, MasterKey: testMaster}

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())

	if err := auto.Use(app, deps); err != nil {
		t.Fatalf("auto.Use: %v", err)
	}
	t.Cleanup(func() { _ = auto.Shutdown(context.Background()) })

	if err := notify.Use(app, deps); err != nil {
		t.Fatalf("notify.Use: %v", err)
	}
	t.Cleanup(func() { _ = notify.Shutdown() })

	if err := Use(app, deps); err != nil {
		t.Fatalf("commerce.Use: %v", err)
	}
	t.Cleanup(func() { stopEmbedded(t) })

	prevConsume := consumeAutoApproval
	prevNotify := sendNotifyMail
	prevApprovals := commercestore.Approvals
	prevKeyed := commercestore.SendOrderMailKeyed
	t.Cleanup(func() {
		consumeAutoApproval = prevConsume
		sendNotifyMail = prevNotify
		commercestore.Approvals = prevApprovals
		commercestore.SendOrderMailKeyed = prevKeyed
	})

	// Route peer calls directly onto the mounted in-process plane app (exact
	// co-resident zip.Here path used by plane.Call in fused binaries).
	consumeAutoApproval = func(ctx context.Context, in *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
		return zip.Here[client.ApprovalConsumeIn, client.ApprovalConsumeOut](ctx, cloud.Plane(), client.AutoApprovalConsume, in)
	}
	sendNotifyMail = func(ctx context.Context, in *client.Send) (*client.Sent, error) {
		return zip.Here[client.Send, client.Sent](ctx, cloud.Plane(), client.NotifySend, in)
	}
	commercestore.Approvals = autoApprover{}
	commercestore.SendOrderMailKeyed = (notifyMail{}).SendKeyed

	sysDB := commercedatastore.New(context.Background())
	seedOrg := func(name string) *commerceorg.Organization {
		o := commerceorg.New(sysDB)
		o.Name = name
		o.FullName = strings.ToUpper(name[:1]) + name[1:]
		o.NativeCheckout = "test"
		o.PlatformServices = []string{"mail"}
		if err := o.Create(); err != nil {
			t.Fatalf("create org %s: %v", name, err)
		}
		return o
	}

	return &mountedCustomerMailEnv{
		t:      t,
		dir:    dir,
		smtp:   smtp,
		carbon: seedOrg("carbon"),
		acme:   seedOrg("acme"),
	}
}

func (e *mountedCustomerMailEnv) seedPaidOrderWithOutbox(org *commerceorg.Organization, orderID, to, subject, body string) string {
	e.t.Helper()
	db := commercedatastore.NewNamespaced(org.Namespaced(context.Background()))
	o := commerceorder.New(db)
	if err := o.SetKey(db.NewKey(o.Kind(), orderID, 0, nil)); err != nil {
		e.t.Fatalf("order SetKey: %v", err)
	}
	o.Status = commerceorder.Open
	o.PaymentStatus = commercepay.Paid
	o.Email = to
	digest := commercestore.OutboundMessageDigest(to, subject, body)
	effectKey := commercestore.MessageEffectKey(org.Name, orderID, "confirmation", digest)
	o.Metadata = map[string]any{
		"_checkout": "confirmed",
		"_outbox": map[string]any{
			"confirmation": map[string]any{
				"org":       org.Name,
				"to":        to,
				"subject":   subject,
				"body":      body,
				"digest":    digest,
				"effectKey": effectKey,
				"state":     commercestore.OutboundStatePending,
			},
		},
	}
	if err := o.Create(); err != nil {
		e.t.Fatalf("create order %s: %v", orderID, err)
	}
	return digest
}

func (e *mountedCustomerMailEnv) loadOrder(org *commerceorg.Organization, orderID string) *commerceorder.Order {
	e.t.Helper()
	db := commercedatastore.NewNamespaced(org.Namespaced(context.Background()))
	o := commerceorder.New(db)
	if err := o.Get(db.NewKey(o.Kind(), orderID, 0, nil)); err != nil {
		e.t.Fatalf("load order %s: %v", orderID, err)
	}
	return o
}

// TestCheckoutHost_MountedCustomerMessageRecoveryE2E proves all 6 customer-message
// recovery guarantees end-to-end across mounted apps/commerce + apps/auto +
// apps/notify + fake localhost SMTP transport (zero real mail).
func TestCheckoutHost_MountedCustomerMessageRecoveryE2E(t *testing.T) {
	ctx := context.Background()

	// Case 6: Normal happy-path approved send executes exactly once, persists
	// provider receipt, preserves Auto receipt replay, and replays cached Notify
	// receipt on same Idempotency-Key.
	t.Run("happy_path_single_send_persists_receipt_and_replays_auto_approval", func(t *testing.T) {
		const orderID = "ord_e2e_happy"
		const to, sub, body = "buyer@example.ie", "Your order", "Order ord_e2e_happy confirmed"
		digest := commercestore.OutboundMessageDigest(to, sub, body)
		env := mountCustomerMailStack(t, func(st *auto.Store) {
			seedAutoApproval(t, st, "carbon", "appr-happy", digest)
		})
		_ = env.seedPaidOrderWithOutbox(env.carbon, orderID, to, sub, body)

		t0 := time.Now().UTC()
		var wg sync.WaitGroup
		var totalSent atomic.Int32
		for range 6 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				n, err := commercestore.SendApprovedMessagesAt(ctx, env.carbon, t0)
				if err != nil {
					t.Errorf("SendApprovedMessagesAt: %v", err)
				}
				totalSent.Add(int32(n))
			}()
		}
		wg.Wait()

		st, ok := commercestore.OutboxState(env.loadOrder(env.carbon, orderID), "confirmation")
		if totalSent.Load() != 1 || env.smtp.count() != 1 {
			t.Fatalf("totalSent=%d smtp=%d outbox=(%v %+v), want 1 and 1", totalSent.Load(), env.smtp.count(), ok, st)
		}
		wantKey := commercestore.MessageEffectKey("carbon", orderID, "confirmation", digest)
		if !ok || st.State != commercestore.OutboundStateSent || st.Receipt.Provider != "mail" || st.Receipt.MessageID == "" || st.Receipt.IdempotencyKey != wantKey {
			t.Fatalf("outbox state = %+v, want sent with mail receipt + key %s", st, wantKey)
		}

		// Auto receipt replay for recovery remains intact on exact same key and caller.
		rcpt, err := consumeAutoApproval(cloud.ForCaller(ctx, "carbon", checkoutMailCallerSubject), &client.ApprovalConsumeIn{
			Operation:      auto.ScopeCustomerMessage,
			Digest:         digest,
			IdempotencyKey: orderID + ":confirmation",
			ConsumerKey:    orderID + ":confirmation",
		})
		if err != nil || rcpt.Status != "consumed" || rcpt.Signature == "" {
			t.Fatalf("AutoApprovalConsume same-key replay = (%+v, %v), want consumed receipt", rcpt, err)
		}

		// Direct NotifySend replay with the same Idempotency-Key returns the exact
		// cached provider receipt with ZERO additional SMTP deliveries.
		replayed, err := sendNotifyMail(ctx, &client.Send{
			Org: mailOrg, Channel: "email", To: to, Subject: sub, Body: body, IdempotencyKey: wantKey,
		})
		if err != nil || replayed.Provider != "mail" || replayed.MessageID != st.Receipt.MessageID {
			t.Fatalf("NotifySend same-key replay = (%+v, %v), want cached %s", replayed, err, st.Receipt.MessageID)
		}
		if env.smtp.count() != 1 {
			t.Fatalf("NotifySend replay caused duplicate SMTP delivery: %d", env.smtp.count())
		}
	})

	// Case 1: Provider acceptance -> simulated SIGKILL before Commerce checkpoint ->
	// recovery does NOT send a second email (marks uncertain, and NotifySend itself
	// also guarantees at-most-once via notify_keys).
	t.Run("provider_accept_then_crash_before_checkpoint_never_resends", func(t *testing.T) {
		const orderID = "ord_e2e_crash"
		const to, sub, body = "buyer@example.ie", "Your order", "Order ord_e2e_crash confirmed"
		digest := commercestore.OutboundMessageDigest(to, sub, body)
		env := mountCustomerMailStack(t, func(st *auto.Store) {
			seedAutoApproval(t, st, "carbon", "appr-crash", digest)
		})
		_ = env.seedPaidOrderWithOutbox(env.carbon, orderID, to, sub, body)

		realKeyed := commercestore.SendOrderMailKeyed
		sigkill := errors.New("simulated SIGKILL after notify acceptance")
		commercestore.SendOrderMailKeyed = func(c context.Context, req commercemail.DispatchRequest) (commercemail.DeliveryReceipt, error) {
			if _, err := realKeyed(c, req); err != nil {
				t.Fatalf("real notify failed before simulated crash: %v", err)
			}
			panic(sigkill)
		}

		t0 := time.Now().UTC()
		func() {
			defer func() {
				if r := recover(); r != sigkill {
					t.Fatalf("unexpected panic: %v", r)
				}
			}()
			_, _ = commercestore.SendApprovedMessagesAt(ctx, env.carbon, t0)
		}()

		if env.smtp.count() != 1 {
			t.Fatalf("smtp after crash = %d, want 1", env.smtp.count())
		}
		if cur, _ := commercestore.OutboxState(env.loadOrder(env.carbon, orderID), "confirmation"); cur.State != commercestore.OutboundStateInFlight {
			t.Fatalf("state immediately after crash = %q, want in_flight", cur.State)
		}

		// Restore real SendOrderMailKeyed and sweep past the 2-minute lease.
		commercestore.SendOrderMailKeyed = realKeyed
		if _, err := commercestore.SweepCheckouts(ctx, t0.Add(3*time.Minute)); err != nil {
			t.Fatalf("SweepCheckouts recovery: %v", err)
		}
		if env.smtp.count() != 1 {
			t.Fatalf("recovery sent duplicate email! smtp=%d", env.smtp.count())
		}
		if cur, _ := commercestore.OutboxState(env.loadOrder(env.carbon, orderID), "confirmation"); cur.State != commercestore.OutboundStateUncertain {
			t.Fatalf("post-recovery state = %q, want uncertain", cur.State)
		}
	})

	// Case 2: Ambiguous transport drop/timeout after provider acceptance ->
	// explicit uncertain/held state in Commerce AND 409 idempotency_key_stuck in Notify,
	// zero blind resend.
	t.Run("ambiguous_transport_timeout_marks_uncertain_no_blind_resend", func(t *testing.T) {
		const orderID = "ord_e2e_timeout"
		const to, sub, body = "buyer@example.ie", "Your order", "Order ord_e2e_timeout confirmed"
		digest := commercestore.OutboundMessageDigest(to, sub, body)
		env := mountCustomerMailStack(t, func(st *auto.Store) {
			seedAutoApproval(t, st, "carbon", "appr-timeout", digest)
		})
		_ = env.seedPaidOrderWithOutbox(env.carbon, orderID, to, sub, body)

		// Fake SMTP accepts DATA then drops TCP before 250 OK.
		env.smtp.setOnData(func(_ int, conn net.Conn) bool {
			_ = conn.Close()
			return true
		})

		t0 := time.Now().UTC()
		if n, err := commercestore.SendApprovedMessagesAt(ctx, env.carbon, t0); err != nil || n != 0 {
			t.Fatalf("initial send = (%d, %v), want (0, nil)", n, err)
		}
		if env.smtp.count() != 1 {
			t.Fatalf("smtp = %d, want 1", env.smtp.count())
		}
		if cur, _ := commercestore.OutboxState(env.loadOrder(env.carbon, orderID), "confirmation"); cur.State != commercestore.OutboundStateUncertain {
			t.Fatalf("state after ambiguous drop = %q, want uncertain", cur.State)
		}

		// Even after SMTP heals, subsequent sweeps must NEVER resend.
		env.smtp.setOnData(nil)
		if _, err := commercestore.SweepCheckouts(ctx, t0.Add(3*time.Minute)); err != nil {
			t.Fatalf("SweepCheckouts: %v", err)
		}
		if env.smtp.count() != 1 {
			t.Fatalf("sweep resent ambiguous email! smtp=%d", env.smtp.count())
		}

		// And direct NotifySend with the same IdempotencyKey returns 409 idempotency_key_stuck.
		wantKey := commercestore.MessageEffectKey("carbon", orderID, "confirmation", digest)
		_, err := sendNotifyMail(ctx, &client.Send{
			Org: mailOrg, Channel: "email", To: to, Subject: sub, Body: body, IdempotencyKey: wantKey,
		})
		var he *zip.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusConflict || he.Code != once.Stuck {
			t.Fatalf("NotifySend retry after ambiguous drop = %v, want 409 %s", err, once.Stuck)
		}
		if env.smtp.count() != 1 {
			t.Fatalf("NotifySend retry caused duplicate SMTP delivery: %d", env.smtp.count())
		}
	})

	// Case 3: Failed completion write after provider acceptance -> recovery does NOT resend.
	t.Run("failed_completion_write_after_provider_accept_never_resends", func(t *testing.T) {
		const orderID = "ord_e2e_failckpt"
		const to, sub, body = "buyer@example.ie", "Your order", "Order ord_e2e_failckpt confirmed"
		digest := commercestore.OutboundMessageDigest(to, sub, body)
		env := mountCustomerMailStack(t, func(st *auto.Store) {
			seedAutoApproval(t, st, "carbon", "appr-failckpt", digest)
		})
		_ = env.seedPaidOrderWithOutbox(env.carbon, orderID, to, sub, body)

		t0 := time.Now().UTC()
		if n, err := commercestore.SendApprovedMessagesAt(ctx, env.carbon, t0); err != nil || n != 1 {
			t.Fatalf("initial send = (%d, %v), want (1, nil)", n, err)
		}
		if env.smtp.count() != 1 {
			t.Fatalf("smtp = %d, want 1", env.smtp.count())
		}

		// Simulate that the final checkpoint write failed after provider acceptance
		// by rolling the order's outbox record back to its pre-checkpoint in_flight state.
		db := commercedatastore.NewNamespaced(env.carbon.Namespaced(ctx))
		o := env.loadOrder(env.carbon, orderID)
		raw := o.Metadata["_outbox"].(map[string]any)["confirmation"].(map[string]any)
		raw["state"] = commercestore.OutboundStateInFlight
		raw["leaseToken"] = "att-1-lost"
		raw["leaseUntil"] = t0.Add(2 * time.Minute).Unix()
		delete(raw, "receipt")
		delete(o.Metadata, "_fx")
		if err := o.Update(); err != nil {
			t.Fatalf("rollback order to in_flight: %v", err)
		}
		_ = db

		// Recovery within lease holds in_flight; recovery past lease moves to uncertain.
		if n, err := commercestore.SendApprovedMessagesAt(ctx, env.carbon, t0.Add(30*time.Second)); err != nil || n != 0 {
			t.Fatalf("within lease = (%d, %v)", n, err)
		}
		if _, err := commercestore.SweepCheckouts(ctx, t0.Add(3*time.Minute)); err != nil {
			t.Fatalf("past lease sweep: %v", err)
		}
		if env.smtp.count() != 1 {
			t.Fatalf("recovery after lost checkpoint caused duplicate SMTP send! smtp=%d", env.smtp.count())
		}
		if cur, _ := commercestore.OutboxState(env.loadOrder(env.carbon, orderID), "confirmation"); cur.State != commercestore.OutboundStateUncertain {
			t.Fatalf("post-recovery state = %q, want uncertain", cur.State)
		}
	})

	// Case 4: Slow worker overlapping 2-minute lease expiry -> stale claim fenced,
	// at most 1 accepted SMTP delivery.
	t.Run("slow_worker_lease_overlap_fenced", func(t *testing.T) {
		const orderID = "ord_e2e_slow"
		const to, sub, body = "buyer@example.ie", "Your order", "Order ord_e2e_slow confirmed"
		digest := commercestore.OutboundMessageDigest(to, sub, body)
		env := mountCustomerMailStack(t, func(st *auto.Store) {
			seedAutoApproval(t, st, "carbon", "appr-slow", digest)
		})
		_ = env.seedPaidOrderWithOutbox(env.carbon, orderID, to, sub, body)

		entered := make(chan struct{})
		release := make(chan struct{})
		var onceEnter sync.Once
		env.smtp.setOnData(func(_ int, _ net.Conn) bool {
			onceEnter.Do(func() { close(entered) })
			<-release
			return false
		})

		t0 := time.Now().UTC()
		doneW1 := make(chan int, 1)
		go func() {
			n, _ := commercestore.SendApprovedMessagesAt(ctx, env.carbon, t0)
			doneW1 <- n
		}()

		select {
		case <-entered:
		case n := <-doneW1:
			t.Fatalf("worker 1 exited (sent=%d) before entering fake SMTP DATA; outbox=%+v", n, commercestore.InspectOutbox(env.loadOrder(env.carbon, orderID)))
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for worker 1 to enter fake SMTP DATA")
		}
		// Worker 2 sweeps past 2-minute lease while Worker 1 is still in SMTP DATA.
		if _, err := commercestore.SweepCheckouts(ctx, t0.Add(3*time.Minute)); err != nil {
			t.Fatalf("worker 2 sweep: %v", err)
		}
		if cur, _ := commercestore.OutboxState(env.loadOrder(env.carbon, orderID), "confirmation"); cur.State != commercestore.OutboundStateUncertain {
			t.Fatalf("after worker 2 fence state = %q, want uncertain", cur.State)
		}

		// Unblock Worker 1: completion write MUST be fenced, total SMTP sends == 1.
		close(release)
		if nW1 := <-doneW1; nW1 != 0 {
			t.Fatalf("fenced worker 1 reported sent=%d, want 0", nW1)
		}
		if env.smtp.count() != 1 {
			t.Fatalf("smtp count = %d, want 1", env.smtp.count())
		}
		if cur, _ := commercestore.OutboxState(env.loadOrder(env.carbon, orderID), "confirmation"); cur.State != commercestore.OutboundStateUncertain {
			t.Fatalf("stale worker overwrote uncertain state: %+v", cur)
		}
	})

	// Case 5: Cross-tenant isolation and changed-digest rejection across real Auto + Notify.
	t.Run("cross_tenant_isolation_and_changed_digest_rejected", func(t *testing.T) {
		const orderID = "ord_e2e_iso"
		const to, sub, body = "buyer@example.ie", "Your order", "Order ord_e2e_iso confirmed"
		digest := commercestore.OutboundMessageDigest(to, sub, body)
		env := mountCustomerMailStack(t, func(st *auto.Store) {
			seedAutoApproval(t, st, "carbon", "appr-iso-carbon", digest)
		})
		_ = env.seedPaidOrderWithOutbox(env.carbon, orderID, to, sub, body)
		// Seed identical order in acme, but approve ONLY in carbon.
		_ = env.seedPaidOrderWithOutbox(env.acme, orderID, to, sub, body)

		t0 := time.Now().UTC()
		// acme cannot consume carbon's approval -> 0 sends.
		if n, err := commercestore.SendApprovedMessagesAt(ctx, env.acme, t0); err != nil || n != 0 {
			t.Fatalf("acme cross-tenant send = (%d, %v), want (0, nil)", n, err)
		}
		if env.smtp.count() != 0 {
			t.Fatalf("cross-tenant send hit SMTP! count=%d", env.smtp.count())
		}

		// Tamper with carbon's queued body (digest mismatch) -> refused before send.
		o := env.loadOrder(env.carbon, orderID)
		o.Metadata["_outbox"].(map[string]any)["confirmation"].(map[string]any)["body"] = "TAMPERED BODY"
		if err := o.Update(); err != nil {
			t.Fatalf("tamper order: %v", err)
		}
		if n, err := commercestore.SendApprovedMessagesAt(ctx, env.carbon, t0); err != nil || n != 0 {
			t.Fatalf("tampered send = (%d, %v), want (0, nil)", n, err)
		}
		if env.smtp.count() != 0 {
			t.Fatalf("tampered message hit SMTP! count=%d", env.smtp.count())
		}
		if cur, _ := commercestore.OutboxState(env.loadOrder(env.carbon, orderID), "confirmation"); cur.State != commercestore.OutboundStateRefused {
			t.Fatalf("tampered state = %q, want refused", cur.State)
		}

		// Also verify NotifySend refuses a reused IdempotencyKey with a changed body (409).
		key := commercestore.MessageEffectKey("carbon", "ord_e2e_notify_iso", "confirmation", digest)
		if _, err := sendNotifyMail(ctx, &client.Send{
			Org: mailOrg, Channel: "email", To: to, Subject: sub, Body: body, IdempotencyKey: key,
		}); err != nil {
			t.Fatalf("seed notify key: %v", err)
		}
		_, err := sendNotifyMail(ctx, &client.Send{
			Org: mailOrg, Channel: "email", To: to, Subject: sub, Body: "MUTATED PAYLOAD", IdempotencyKey: key,
		})
		var he *zip.HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusConflict {
			t.Fatalf("reused notify key with mutated body = %v, want 409 Conflict", err)
		}
		if env.smtp.count() != 1 {
			t.Fatalf("mutated notify payload hit SMTP! count=%d", env.smtp.count())
		}
	})
}
