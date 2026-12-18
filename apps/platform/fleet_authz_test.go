package platform

// authz_test.go — the IAM authorization + tenant-confinement contract for the
// /v1/platform/fleet board, the twin of apps/platform/runner_test.go. Every route
// is now authorized off ONE IAM identity (SuperAdmin or org-confined OrgAdmin);
// these tests pin that a plain login is refused, an OrgAdmin sees ONLY its own
// org's namespaces, a SuperAdmin sees the fleet, and the deploy path performs a
// real rolling restart bounded by the same confinement.
//
// Identity is injected exactly as runner_test.go's postRunnerAs does: the headers
// SanitizeIdentity mints from a signature-verified JWT (X-User-Id ⇒ Validated,
// X-Org-Id ⇒ Org, X-User-IsOrgAdmin / X-User-IsAdmin for the role). In production
// these are unforgeable (stripped on ingress, re-minted only from validated
// claims); the harness sets them directly, the same trust model the tenant()-gated
// tests use.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/k8s"

	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/internal/sqltest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// deploymentObj builds a real-shaped Deployment for the fake cluster — the running
// workload behind a Service CR, the object a rolling restart patches.
func deploymentObj(name, ns, image string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{"name": name},
				"spec":     map[string]any{"containers": []any{map[string]any{"name": name, "image": image}}},
			},
		},
	}}
}

// paasApp builds a paas Service over a fake cluster seeded with objs, mounts the
// real routes (so the live guard runs), and returns the app to drive.
func paasApp(t *testing.T, objs ...runtime.Object) (*zip.App, *cloud.Service[fleetState]) {
	t.Helper()
	s := fakeService(objs...)
	s.Base.Log = luxlog.New("test")
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	fleetRoutes(app, s)
	return app, s
}

// doAs drives a request as a validated IAM principal with the given role headers.
func fleetDoAs(t *testing.T, app *zip.App, method, path, user, org string, orgAdmin, superAdmin bool) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if user != "" {
		req.Header.Set("X-User-Id", user)
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
	}
	if orgAdmin {
		req.Header.Set("X-User-IsOrgAdmin", "true")
	}
	if superAdmin {
		req.Header.Set("X-User-IsAdmin", "true")
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// fleet seeds a realistic hanzo-brand board: two apps in prod, one in test.
func fleet() []runtime.Object {
	return []runtime.Object{
		appCRObj("iam", "hanzo", "ghcr.io/hanzoai/iam", "v1.28.16"),
		deploymentObj("iam", "hanzo", "ghcr.io/hanzoai/iam:v1.28.16"),
		appCRObj("kms", "hanzo", "ghcr.io/hanzoai/kms", "v1.11.7"),
		deploymentObj("kms", "hanzo", "ghcr.io/hanzoai/kms:v1.11.7"),
		appCRObj("chat", "hanzo-testnet", "ghcr.io/hanzoai/chat", "v0.9.0"),
		deploymentObj("chat", "hanzo-testnet", "ghcr.io/hanzoai/chat:v0.9.0"),
	}
}

func appsTotal(t *testing.T, body []byte) int {
	t.Helper()
	var out struct {
		Apps    []AppView `json:"apps"`
		Summary struct {
			Total int `json:"total"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode apps: %v (%s)", err, body)
	}
	return out.Summary.Total
}

// ── the guard: role gate ─────────────────────────────────────────────────────

// An unauthenticated request (no validated principal) is refused — the board never
// serves an anonymous caller, exactly as before the broadening.
func TestGuard_Unauthenticated_403(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := paasApp(t, fleet()...)
		if code, _ := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet", "", "", false, false); code != http.StatusForbidden {
			t.Fatalf("anonymous: want 403, got %d", code)
		}
	})
}

// A validated principal who is a plain member (no admin bit) is refused: a login is
// necessary but not sufficient — the board is an operator surface.
func TestGuard_NonAdminMember_403(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := paasApp(t, fleet()...)
		if code, _ := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet", "u-plain", "hanzo", false, false); code != http.StatusForbidden {
			t.Fatalf("plain member: want 403, got %d", code)
		}
	})
}

// ── listApps: tenant confinement ─────────────────────────────────────────────

// The ORG ADMIN of the brand org sees NOTHING here. It is a customer-org admin,
// not a platform operator.
//
// This test asserted the opposite — "an OrgAdmin of the platform org sees its
// own org's whole board (all hanzo* ns)" — and that expectation WAS the
// privilege bug, found by red on the third pass. `hanzo` is an IAM org like any
// other, and the namespaces it appeared to "own" are the platform tier every
// tenant runs on: iam, kms, gateway. A per-org isAdmin is never
// platform-privileged (HIP-0519, and the CTO rule at the top of CLAUDE.md), and
// this file's own deploy tests below already apply exactly that reasoning to
// RESTARTING one of these services. Observing them is the same class of act,
// only quieter — which is why it survived here while the mutation route was
// gated correctly.
//
// The board is not lost: a SuperAdmin sees the whole fleet
// (TestListApps_SuperAdmin_SeesFleet), which is who should.
func TestListApps_BrandOrgAdmin_SeesNothing(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := paasApp(t, fleet()...)
		code, body := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet", "z-uuid", "hanzo", true, false)
		if code != http.StatusOK {
			t.Fatalf("hanzo org-admin: want 200, got %d (%s)", code, body)
		}
		if n := appsTotal(t, body); n != 0 {
			t.Fatalf("PRIVILEGE: the brand org's admin was handed %d platform apps (%s)", n, body)
		}
	})
}

// A foreign OrgAdmin (owns no scanned namespace) sees an EMPTY board — never the
// platform fleet. This is the cross-tenant-leak guard.
func TestListApps_ForeignOrgAdmin_EmptyBoard(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := paasApp(t, fleet()...)
		code, body := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet", "acme-admin", "acme", true, false)
		if code != http.StatusOK {
			t.Fatalf("acme org-admin: want 200, got %d (%s)", code, body)
		}
		if n := appsTotal(t, body); n != 0 {
			t.Fatalf("acme org-admin must see 0 hanzo apps, got %d (%s)", n, body)
		}
	})
}

// A forged X-Org-Id cannot widen the view: a foreign OrgAdmin passing ?org=hanzoai
// (the image namespace) still sees nothing — confinement is at the namespace scan,
// keyed on the validated org, before the query filter runs.
func TestListApps_ForeignOrgAdmin_QueryCannotWiden(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := paasApp(t, fleet()...)
		code, body := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet?org=hanzoai", "acme-admin", "acme", true, false)
		if code != http.StatusOK {
			t.Fatalf("want 200, got %d (%s)", code, body)
		}
		if n := appsTotal(t, body); n != 0 {
			t.Fatalf("?org=hanzoai must not widen an acme admin's view: got %d apps (%s)", n, body)
		}
	})
}

// A SuperAdmin sees the whole fleet regardless of its own org.
func TestListApps_SuperAdmin_SeesFleet(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := paasApp(t, fleet()...)
		code, body := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet", "root", "admin", false, true)
		if code != http.StatusOK {
			t.Fatalf("superadmin: want 200, got %d (%s)", code, body)
		}
		if n := appsTotal(t, body); n != 3 {
			t.Fatalf("superadmin: want the whole fleet (3), got %d (%s)", n, body)
		}
	})
}

// ── getApp: tenant confinement ───────────────────────────────────────────────

// A foreign OrgAdmin cannot read one of the platform's apps — a clean 404, no
// existence leak.
func TestGetApp_ForeignOrgAdmin_404(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := paasApp(t, fleet()...)
		if code, _ := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet/iam", "acme-admin", "acme", true, false); code != http.StatusNotFound {
			t.Fatalf("acme admin reading hanzo/iam: want 404, got %d", code)
		}
	})
}

// The brand org's admin cannot read a platform service either — a clean 404,
// the same answer any other customer-org admin gets, with no existence leak. It
// asserted 200 before; see TestListApps_BrandOrgAdmin_SeesNothing for why that
// expectation was the bug rather than the contract.
func TestGetApp_BrandOrgAdmin_404(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := paasApp(t, fleet()...)
		if code, _ := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet/iam", "z-uuid", "hanzo", true, false); code != http.StatusNotFound {
			t.Fatalf("PRIVILEGE: the brand org's admin read a platform service: want 404, got %d", code)
		}
		// A SuperAdmin still reads it.
		if code, _ := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet/iam", "root", "admin", false, true); code != http.StatusOK {
			t.Fatalf("superadmin reading iam: want 200, got %d", code)
		}
	})
}

// ── deploy: rolling restart — SUPERADMIN-only, explicit env ──────────────────

// restartedAt reads the pod-template restart annotation off the live Deployment in
// the fake, "" when absent.
func restartedAt(t *testing.T, s *cloud.Service[fleetState], ns, name string) string {
	t.Helper()
	obj, err := s.State.dyn.Resource(k8s.Deployments).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment %s/%s: %v", ns, name, err)
	}
	v, _, _ := unstructured.NestedString(obj.Object, "spec", "template", "metadata", "annotations", restartedAtAnnotation)
	return v
}

// RED H1 regression: a brand-org ("hanzo") OrgAdmin — who READS the platform board
// (guard) — is REFUSED the mutating restart (operatorGuard) with 403, and the
// Deployment is UNTOUCHED. Restarting a shared platform service is a superadmin
// (platform-operator) action, not a customer-org-admin one. This is the DoS-lever
// closed: no hanzo-org-admin JWT can loop-restart prod iam/kms/gateway.
func TestDeploy_OrgAdmin_403_Platform(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, s := paasApp(t, fleet()...)
		code, _ := fleetDoAs(t, app, http.MethodPost, "/v1/platform/fleet/iam/deploy?env=main", "z-uuid", "hanzo", true, false)
		if code != http.StatusForbidden {
			t.Fatalf("hanzo ORG-admin (not superadmin) deploy iam: want 403, got %d", code)
		}
		if got := restartedAt(t, s, "hanzo", "iam"); got != "" {
			t.Fatalf("a refused deploy must not mutate the Deployment; got restart stamp %q", got)
		}
	})
}

// A plain member is refused the mutate too (necessary-but-not-sufficient login).
func TestDeploy_NonAdmin_403(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, _ := paasApp(t, fleet()...)
		if code, _ := fleetDoAs(t, app, http.MethodPost, "/v1/platform/fleet/iam/deploy?env=main", "u", "hanzo", false, false); code != http.StatusForbidden {
			t.Fatalf("plain member deploy: want 403, got %d", code)
		}
	})
}

// A SUPERADMIN rolling-restarts a platform service: 202 + the Deployment carries a
// fresh restartedAt annotation (the kubectl rollout restart mechanism).
func TestDeploy_SuperAdmin_RollingRestart(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, s := paasApp(t, fleet()...)
		if got := restartedAt(t, s, "hanzo", "iam"); got != "" {
			t.Fatalf("precondition: iam should have no restart stamp, got %q", got)
		}
		code, body := fleetDoAs(t, app, http.MethodPost, "/v1/platform/fleet/iam/deploy?env=main", "root", "admin", false, true)
		if code != http.StatusAccepted {
			t.Fatalf("superadmin deploy iam: want 202, got %d (%s)", code, body)
		}
		var resp struct {
			OK          bool   `json:"ok"`
			App         string `json:"app"`
			Namespace   string `json:"namespace"`
			RestartedAt string `json:"restartedAt"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("decode deploy resp: %v (%s)", err, body)
		}
		if !resp.OK || resp.App != "iam" || resp.Namespace != "hanzo" || resp.RestartedAt == "" {
			t.Fatalf("unexpected deploy resp: %+v", resp)
		}
		if got := restartedAt(t, s, "hanzo", "iam"); got != resp.RestartedAt {
			t.Fatalf("Deployment restart stamp = %q, want %q (the patch must land)", got, resp.RestartedAt)
		}
	})
}

// RED L1: a deploy with NO ?env is refused 400 — it never silently targets prod.
func TestDeploy_RequiresExplicitEnv(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, s := paasApp(t, fleet()...)
		code, _ := fleetDoAs(t, app, http.MethodPost, "/v1/platform/fleet/iam/deploy", "root", "admin", false, true)
		if code != http.StatusBadRequest {
			t.Fatalf("deploy with no env: want 400, got %d", code)
		}
		if got := restartedAt(t, s, "hanzo", "iam"); got != "" {
			t.Fatalf("a rejected (no-env) deploy must not mutate; got %q", got)
		}
	})
}

// ?env selects the namespace: a superadmin restarts the test-env app by naming it.
func TestDeploy_SuperAdmin_EnvSelectsNamespace(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, s := paasApp(t, fleet()...)
		code, body := fleetDoAs(t, app, http.MethodPost, "/v1/platform/fleet/chat/deploy?env=test", "root", "admin", false, true)
		if code != http.StatusAccepted {
			t.Fatalf("deploy chat @test: want 202, got %d (%s)", code, body)
		}
		if got := restartedAt(t, s, "hanzo-testnet", "chat"); got == "" {
			t.Fatalf("chat in hanzo-testnet should carry a restart stamp")
		}
	})
}

// ── unit: the namespace→org map ──────────────────────────────────────────────

func TestNsOrg(t *testing.T) {
	cases := map[string]string{
		"hanzo":         "hanzo",
		"hanzo-testnet": "hanzo",
		"hanzo-devnet":  "hanzo",
	}
	for ns, want := range cases {
		if got := nsOrg(ns); got != want {
			t.Errorf("nsOrg(%q) = %q, want %q", ns, got, want)
		}
	}
}

// TestFleetListWithoutK8sIs503Not500 pins the production bug the paas→platform
// fold carried its fix for: GET /v1/platform/fleet (was /v1/paas/apps) 500'd for a
// valid org-admin when the dynamic client was nil — no kubeconfig, or an apiserver
// the kubeconfig could not reach. listFleet now calls fleetReady first, so an
// unconfigured cluster fails CLOSED with a 503 the caller can read, never a
// nil-deref the caller cannot. Reproduces the exact caller (org-admin, own org).
func TestFleetListWithoutK8sIs503Not500(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		// A service with NO objects and, deliberately, a nil dyn client — the state a
		// pod in a cluster it cannot reach boots into.
		s := fakeService()
		s.State.dyn = nil
		s.State.initErr = "no kubeconfig"
		s.Base.Log = luxlog.New("test")
		app := zip.New(zip.Config{Logger: luxlog.New("test")})
		compose(app)
		fleetRoutes(app, s)

		code, body := fleetDoAs(t, app, http.MethodGet, "/v1/platform/fleet", "acme-admin", "acme", true, false)
		if code != http.StatusServiceUnavailable {
			t.Fatalf("nil k8s client: got %d, want 503 (the 500 this fold fixes); body=%s", code, body)
		}
	})
}
