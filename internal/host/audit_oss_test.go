package host

import (
	"context"
	"errors"
	"testing"

	"hanzo.ai/cloud/client"
	adminpeer "hanzo.ai/cloud/client/admin"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"zap-proto.io/zip"
)

func TestHoldsTrail_OSSAuditHoldsWhenAdminAbsent(t *testing.T) {
	orig := probeAuditAdmin
	t.Cleanup(func() { probeAuditAdmin = orig })

	// Enterprise: admin plugin always holds the trail.
	if !holdsTrail([]cloud.Plugin{{Name: adminpeer.App}}) {
		t.Fatal("admin plugin must always hold the audit trail")
	}

	// Sibling plugins (e.g. account) never hold the trail.
	probeAuditAdmin = func(context.Context) error { return cloud.ErrNoPeer }
	if holdsTrail([]cloud.Plugin{{Name: "account"}}) {
		t.Fatal("non-audit sibling plugin must not hold the trail")
	}

	// OSS: audit plugin holds the trail when admin is absent (ErrNoPeer).
	if !holdsTrail([]cloud.Plugin{{Name: auditApp}}) {
		t.Fatal("audit plugin must hold the trail in OSS when admin is absent (ErrNoPeer)")
	}

	// Enterprise: audit plugin must NOT hold a second store when admin is present.
	probeAuditAdmin = func(context.Context) error { return nil }
	if holdsTrail([]cloud.Plugin{{Name: auditApp}}) {
		t.Fatal("audit plugin must not hold a competing trail when admin is present")
	}

	// Outage: a non-ErrNoPeer probe failure must NOT treat admin as absent.
	probeAuditAdmin = func(context.Context) error { return errors.New("admin dial timeout") }
	if holdsTrail([]cloud.Plugin{{Name: auditApp}}) {
		t.Fatal("audit plugin must not take ownership on a transient admin outage")
	}
}

func TestAuditPeer_RoutesToAuditInOSSAndFailsClosedInProd(t *testing.T) {
	origAppend, origQuery := auditAppendPeer, auditQueryPeer
	t.Cleanup(func() {
		auditAppendPeer = origAppend
		auditQueryPeer = origQuery
	})

	t.Run("routes to OSS audit plugin when admin returns ErrNoPeer", func(t *testing.T) {
		t.Setenv("CLOUD_ENV", "local")
		var called []string
		auditAppendPeer = func(_ context.Context, app string, in *client.AuditRecord) (*client.AuditRecord, error) {
			called = append(called, app)
			if app == adminpeer.App {
				return nil, cloud.ErrNoPeer
			}
			cp := *in
			cp.Seq = 1
			cp.Hash = "sha256:sealed-by-audit"
			cp.PrevHash = "genesis"
			return &cp, nil
		}
		auditQueryPeer = func(_ context.Context, app string, _ *client.AuditQueryIn) (*client.AuditQueryOut, error) {
			if app == adminpeer.App {
				return nil, cloud.ErrNoPeer
			}
			return &client.AuditQueryOut{
				Records: []client.AuditRecord{{Org: "hanzo", Action: "POST /v1/account/keys", Hash: "sha256:sealed-by-audit"}},
				Total:   1,
			}, nil
		}

		sealed, err := (auditPeer{}).Append(context.Background(), audit.Record{
			Actor:  audit.Actor{Org: "hanzo", Sub: "u1"},
			Action: "POST /v1/account/keys",
		})
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		if sealed.Hash != "sha256:sealed-by-audit" {
			t.Fatalf("sealed.Hash = %q, want sha256:sealed-by-audit", sealed.Hash)
		}
		if len(called) != 2 || called[0] != adminpeer.App || called[1] != auditApp {
			t.Fatalf("append routing = %v, want [admin audit]", called)
		}

		rows, total, err := (auditPeer{}).Query(context.Background(), audit.Filter{Org: "hanzo"})
		if err != nil || total != 1 || len(rows) != 1 {
			t.Fatalf("Query: rows=%d total=%d err=%v", len(rows), total, err)
		}
	})

	t.Run("fails closed when admin is deployed but unreachable (non-ErrNoPeer)", func(t *testing.T) {
		t.Setenv("CLOUD_ENV", "local")
		auditFallbackCalled := false
		auditAppendPeer = func(_ context.Context, app string, _ *client.AuditRecord) (*client.AuditRecord, error) {
			if app == auditApp {
				auditFallbackCalled = true
			}
			return nil, errors.New("admin socket timeout")
		}
		if _, err := (auditPeer{}).Append(context.Background(), audit.Record{Action: "POST /v1/account/keys"}); err == nil {
			t.Fatal("expected fail-closed error when admin fails with non-ErrNoPeer error")
		}
		if auditFallbackCalled {
			t.Fatal("must not fall back to audit when admin returned a real outage error")
		}
	})

	t.Run("fails closed when audit plugin is deployed in OSS but errors", func(t *testing.T) {
		t.Setenv("CLOUD_ENV", "local")
		auditAppendPeer = func(_ context.Context, app string, _ *client.AuditRecord) (*client.AuditRecord, error) {
			if app == adminpeer.App {
				return nil, cloud.ErrNoPeer
			}
			return nil, errors.New("disk full")
		}
		if _, err := (auditPeer{}).Append(context.Background(), audit.Record{Action: "POST /v1/account/keys"}); err == nil {
			t.Fatal("expected fail-closed error when OSS audit plugin fails")
		}
	})

	t.Run("allows local dev when neither admin nor audit is deployed, refuses in prod", func(t *testing.T) {
		auditAppendPeer = func(_ context.Context, _ string, _ *client.AuditRecord) (*client.AuditRecord, error) {
			return nil, cloud.ErrNoPeer
		}
		auditQueryPeer = func(_ context.Context, _ string, _ *client.AuditQueryIn) (*client.AuditQueryOut, error) {
			return nil, cloud.ErrNoPeer
		}

		t.Setenv("CLOUD_ENV", "local")
		if _, err := (auditPeer{}).Append(context.Background(), audit.Record{Action: "POST /v1/account/keys"}); err != nil {
			t.Fatalf("local dev without admin/audit should not 503: %v", err)
		}
		if rows, total, err := (auditPeer{}).Query(context.Background(), audit.Filter{Org: "hanzo"}); err != nil || total != 0 || len(rows) != 0 {
			t.Fatalf("local dev Query: rows=%d total=%d err=%v", len(rows), total, err)
		}

		for _, envVal := range []string{"mainnet", "prod", "production"} {
			t.Setenv("CLOUD_ENV", envVal)
			if _, err := (auditPeer{}).Append(context.Background(), audit.Record{Action: "POST /v1/account/keys"}); err == nil {
				t.Fatalf("CLOUD_ENV=%s must fail closed when no audit holder is deployed", envVal)
			}
		}
	})
}

func TestExposeAuditPlane_RoundTripsAppendAndQuery(t *testing.T) {
	rec, err := audit.Open(t.TempDir(), audit.Name(auditApp), nil)
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = rec.Close() })

	planeApp := zip.New(zip.Config{ReadBufferSize: 16 << 10, AppName: auditApp, DisableStartupMessage: true})
	exposeAuditPlane(planeApp, rec)

	in := adminpeer.PlaneRecord(audit.Record{
		Actor:    audit.Actor{Org: "hanzo", Sub: "dev-user"},
		Action:   "POST /v1/account/keys",
		Resource: audit.Resource{Type: "apikey", ID: "k-1"},
		Outcome:  audit.Outcome{Result: "success", Status: 201},
	})
	sealed, err := zip.Here[client.AuditRecord, client.AuditRecord](context.Background(), planeApp, client.AdminAuditAppend, in)
	if err != nil {
		t.Fatalf("AdminAuditAppend: %v", err)
	}
	if sealed.Hash == "" || sealed.PrevHash == "" {
		t.Fatalf("expected sealed hash chain on record, got %+v", sealed)
	}

	// Org-scoped query for hanzo returns the record; another org sees nothing.
	hanzoCtx := cloud.For(context.Background(), "hanzo")
	out, err := zip.Here[client.AuditQueryIn, client.AuditQueryOut](hanzoCtx, planeApp, client.AdminAuditQuery, &client.AuditQueryIn{})
	if err != nil || out.Total != 1 || len(out.Records) != 1 {
		t.Fatalf("AdminAuditQuery(hanzo): out=%+v err=%v", out, err)
	}

	otherCtx := cloud.For(context.Background(), "other")
	otherOut, err := zip.Here[client.AuditQueryIn, client.AuditQueryOut](otherCtx, planeApp, client.AdminAuditQuery, &client.AuditQueryIn{})
	if err != nil || otherOut.Total != 0 || len(otherOut.Records) != 0 {
		t.Fatalf("AdminAuditQuery(other): cross-tenant leak or error: out=%+v err=%v", otherOut, err)
	}
}
