package sandbox

// The TRUST half of the derivation: who owns the code a sandbox runs, and what
// that buys it.
//
// These are not input-hygiene cases. runc IS the node's kernel, so getting this
// wrong does not lose a volume — it puts a stranger's prompt one kernel bug away
// from the node every other tenant's sandbox is on. The refusal has to happen in
// runtimeFor because there is no later moment at which it could: by the time the
// pod exists the boundary has already been chosen.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	luxlog "lux.network/log"
	"hanzo.ai/account"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"zap-proto.io/zip"
)

// leased is a sandbox as api.go builds one: the org is the CALLER's, the volume
// comes from the project. Both facts arrive here already decided, which is why
// runtimeFor asks the Sandbox and never its own arguments.
func leased(org, volume string) Sandbox {
	return Sandbox{ID: "m_1", Org: org, Class: "dev", Project: "p", Volume: volume}
}

// The reserved org receives the same restrictions as every tenant,
// including clusters that still advertise a dedicated runc pool.
func TestOnlyMatchingKataClassCanBeLeased(t *testing.T) {
	t.Setenv("SANDBOX_KATA_FC", "true")
	for _, org := range []string{"acme", authz.AdminOrg} {
		for _, volume := range []string{"", "project"} {
			for _, fleet := range append([]string{""}, sorted()...) {
				r := &runtime{pools: everywhere(), bare: "runc", fast: "visor"}
				for _, want := range append([]string{"", "unknown"}, sorted()...) {
					got, err := r.runtimeFor(leased(org, volume), want, fleet)
					expected := leaseClass(volume, "")
					if want == "" || want == expected {
						if err != nil || got != expected {
							t.Fatalf("org=%q fleet=%q request=%q: got %q, %v", org, fleet, want, got, err)
						}
					} else if want == kvmClass {
						if err != nil || got != kvmClass {
							t.Fatalf("org=%q fleet=%q request=%q: got %q, %v", org, fleet, want, got, err)
						}
					} else if err == nil || got != "" {
						t.Fatalf("org=%q fleet=%q request=%q: accepted %q", org, fleet, want, got)
					}
				}
			}
		}
	}
}

func TestNoOrgReachesTheNodesKernel(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		orgs := []string{authz.AdminOrg, "acme", "hanzo", "zoo", "Admin", "admin ", "admin\n", ""}
		asks := append([]string{""}, sorted()...)
		for _, org := range orgs {
			for _, deploy := range append([]string{""}, sorted()...) {
				for _, ask := range asks {
					for _, vol := range []string{"", "m-acme-p-abc"} {
						for _, contained := range []bool{false, true} {
							r := &runtime{}
							if contained {
								r.bare = bare()
							}
							got, err := r.runtimeFor(leased(org, vol), ask, deploy)
							if err != nil {
								continue // refused, which is the other acceptable answer
							}
							if (got != leaseClass(vol, "") && got != kvmClass) || !runtimes[got].kernel {
								t.Fatalf("org=%q deploy=%q ask=%q vol=%q contained=%v answered %q, "+
									"which is the node's own kernel", org, deploy, ask, vol, contained, got)
							}
						}
					}
				}
			}
		}
	})
}

// THE INVARIANT ACROSS BOTH PATHS, and the one that catches what a table of
// cases cannot: whatever runtimeFor answers, this deployment can actually place
// it. A boundary with a kernel of its own may be named anywhere; the one without
// exists only where the cluster keeps it to nodes of its own.
//
// It is written as a property because the gap it found was a gap of SYMMETRY —
// the derived path consulted the topology and the by-name path did not, so the
// one caller entitled to ask for the node's kernel was the one caller who could
// get it on a pool it did not own. Two paths, one fact, checked here.
func TestRuntimeForNeverAnswersABoundaryTheClusterCannotPlace(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		for _, org := range []string{"acme", authz.AdminOrg} {
			for _, deploy := range append([]string{""}, sorted()...) {
				for _, ask := range append([]string{""}, sorted()...) {
					for _, vol := range []string{"", "m-acme-p-abc"} {
						for _, contained := range []bool{false, true} {
							r := &runtime{}
							if contained {
								r.bare = bare()
							}
							got, err := r.runtimeFor(leased(org, vol), ask, deploy)
							if err != nil || got == "" {
								continue
							}
							if !runtimes[got].kernel && got != r.bare {
								t.Fatalf("org=%q deploy=%q ask=%q contained=%v answered %q, which this "+
									"cluster does not keep to a pool of its own", org, deploy, ask, contained, got)
							}
						}
					}
				}
			}
		}
	})
}

// NEGATIVE CONTROL (c), first half: there is nothing on a request that could
// name an org or a runtime.
//
// A reflective test rather than a prose promise, because the field that gets
// added later is exactly the one nobody re-reads this comment for. Spec.ID and
// Spec.RuntimeClass are what a Go caller in this process may state; the WIRE
// types carry neither an org nor a runtime, so no request can reach either
// axis of the derivation.
// IDENTITY IS NOT A REQUEST, and that is the whole of this rule.
//
// An org on the body would BE the escalation. There is no second source of
// truth to check it against — the value the derivation reads would be the value
// the caller typed — so accepting the field is accepting the claim, and no code
// downstream can undo it. Hence: never on the wire, enforced by shape rather
// than by remembering.
//
// A RUNTIME IS A DIFFERENT AXIS and it is deliberately not in this list, though
// it was. The server holds the entire policy: runtimeFor derives `kernel` from
// m.Org — the validated principal, never a field — and `shares` from the volume,
// and answers a request it cannot honour with a refusal rather than with a
// substitution. So a caller may ASK for runc and cannot GET it, which is not the
// same shape of hazard at all.
//
// Barring the field outright had a cost and no benefit. The benefit was
// imaginary: `want` still flows into runtimeFor from the deployment, and every
// refusal branch under `want != ""` — the two runc ones directly above — became
// unreachable by any real caller, which is to say untested in production
// forever. The cost was real: comparing two boundaries on one task needed a
// redeploy, so nobody compared them.
//
// What replaces it is the test below, which asserts the thing actually worth
// asserting — that asking does not get.
func TestNoWireFieldCanNameAnOrg(t *testing.T) {
	for _, in := range []any{client.LeaseIn{}, createBody{}} {
		ty := reflect.TypeOf(in)
		for field := range ty.Fields() {
			switch n := strings.ToLower(field.Name); {
			case strings.Contains(n, "org"), strings.Contains(n, "owner"),
				strings.Contains(n, "tenant"):
				t.Fatalf("%s.%s would let a caller state its own %s", ty.Name(), field.Name, n)
			}
		}
	}
}

// ASKING IS NOT GETTING — the trust axis, held at the ENDPOINT.
//
// runc is the node's own kernel. The derivation refuses it to anyone outside the
// reserved org, and this proves the refusal survives the trip through a request
// body: a stranger POSTing `{"runtime":"runc"}` is answered 400 with the reason,
// not 201 with a pod beside every other tenant's.
//
// The controls are what make it a proof rather than a coincidence. The SAME body
// from the SAME org without `runtime` reaches the cluster (503, there is none
// here) — so the 400 is a refusal of the ASK and not of the route or the org. And
// the reserved org is refused too, because this cluster keeps no pool of its own
// (`bare` is empty), which is the second half of the derivation: even ours only
// gets that boundary where the topology holds.
func TestAskingForTheNodesKernelOverHTTPDoesNotGetIt(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := endpoint(t)
		for _, c := range []struct {
			name, org, body string
			want            int
		}{
			{"a stranger asks for the node's kernel", "acme", `{"class":"exec","runtime":"runc"}`, http.StatusBadRequest},
			{"ours asks, on a cluster that keeps no pool", authz.AdminOrg, `{"class":"exec","runtime":"runc"}`, http.StatusBadRequest},
			{"an invented runtime", "acme", `{"class":"exec","runtime":"firecracker"}`, http.StatusBadRequest},
			{"a volume under a boundary that shares nothing", "acme", `{"class":"dev","project":"p","runtime":"kata-fc"}`, http.StatusBadRequest},

			// THE CONTROLS. Both reach the cluster, which this test does not have —
			// so 503 is "the request was fine", and it is what makes every 400 above
			// a statement about the runtime rather than about the request at large.
			{"the control: no runtime named", "acme", `{"class":"exec"}`, http.StatusServiceUnavailable},
			{"a legacy runtime", "acme", `{"class":"exec","runtime":"visor"}`, http.StatusBadRequest},
			{"the explicit allowed boundary", "acme", `{"class":"exec","runtime":"kata-clh"}`, http.StatusServiceUnavailable},
			{"the canonical kvm boundary", "acme", `{"class":"exec","runtime":"kvm"}`, http.StatusServiceUnavailable},
			{"the canonical kvm boundary with a project volume", "acme", `{"class":"dev","project":"p","runtime":"kvm"}`, http.StatusServiceUnavailable},
		} {
			t.Run(c.name, func(t *testing.T) {
				if code := ask(t, app, c.org, "u-"+c.org, c.body); code != c.want {
					t.Fatalf("POST /v1/sandbox org=%q body=%s = %d, want %d", c.org, c.body, code, c.want)
				}
			})
		}
	})
}

// NEGATIVE CONTROL (c), second half: naming the reserved org on the wire does
// not put a caller in it.
//
// The org rides a VALIDATED principal. A client that sends X-Org-Id: admin with
// nothing to back it is anonymous, and an anonymous caller has no org at all —
// so the request is refused before a sandbox exists to have a boundary. This is
// the whole reason runtimeFor reads m.Org: the value it reads has already been
// through here.
func TestClaimingTheReservedOrgWithoutAPrincipalIsRefused(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := endpoint(t)
		for _, c := range []struct {
			name, org, user string
			want            int
		}{
			{"the reserved org, unvalidated", authz.AdminOrg, "", http.StatusUnauthorized},
			{"any org, unvalidated", "acme", "", http.StatusUnauthorized},
			// The CONTROL. The same request with a principal is accepted as far as
			// the cluster — 503, because these tests have none — which is what makes
			// the 401 above a refusal of the CLAIM and not of the route.
			{"the reserved org, validated", authz.AdminOrg, "u-admin", http.StatusServiceUnavailable},
			{"another org, validated", "acme", "u-acme", http.StatusServiceUnavailable},
		} {
			t.Run(c.name, func(t *testing.T) {
				if code := ask(t, app, c.org, c.user, `{"class":"exec"}`); code != c.want {
					t.Fatalf("POST /v1/sandbox org=%q user=%q = %d, want %d", c.org, c.user, code, c.want)
				}
			})
		}
	})
}

// The RESUME path returns a row before the derivation runs, so a sandbox
// created under one boundary outlives a deployment that changed its mind. That
// is correct for the pod — a running pod's runtime cannot be changed by
// answering differently — and it cannot cross the trust axis, which is what
// this proves: the store is opened PER ORG, so the only rows a caller can name
// are ones its own org created, and a row created for us is not in another
// org's store to be resumed at all.
func TestResumeCannotCrossTheTrustBoundary(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		away(t)
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		s, err := New(cloud.Deps{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx := context.Background()

		// A running sandbox of OURS, on the boundary only we may take.
		store, err := storeFor(s, authz.AdminOrg)
		if err != nil {
			t.Fatalf("storeFor: %v", err)
		}
		m := Sandbox{ID: "m_ours", Org: authz.AdminOrg, Kind: KindSandbox, Class: "exec",
			Runtime: shared, Status: "running", Pod: podName("m_ours"), CreatedAt: time.Now().Unix()}
		if err := store.Put(ctx, m); err != nil {
			t.Fatalf("Put: %v", err)
		}

		// The CONTROL: we can resume it, so the id is real and the row is live.
		//
		// `super` is false even though the org IS the reserved one, because these are
		// two different facts and this test is about the first. The org names WHOSE
		// store a row lives in; the SuperAdmin attestation says who the caller is. A
		// test that conflated them would pass for the wrong reason.
		got, err := Lease(s, ctx, authz.AdminOrg, account.Org(authz.AdminOrg), false, "", Spec{ID: m.ID})
		if err != nil || got.ID != m.ID {
			t.Fatalf("Lease(admin, resume) = %+v, %v — the control did not resume", got, err)
		}

		// ANOTHER ORG NAMING THE SAME ID gets a sandbox of its own, never ours. It
		// fails at the cluster (there is none here), which is already past the point
		// where a resume would have handed over a running pod.
		if _, err = Lease(s, ctx, "acme", account.Org("acme"), false, "", Spec{ID: m.ID}); err == nil {
			t.Fatal("Lease(acme) resumed a sandbox belonging to the reserved org")
		}
		if !strings.Contains(err.Error(), "start sandbox") {
			t.Fatalf("Lease(acme) failed with %v, want the failure of a NEW sandbox's start", err)
		}
		out, err := List(s, ctx, "acme", "", "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, row := range out {
			if row.ID == m.ID {
				t.Fatalf("acme's store holds %s, which belongs to %s", row.ID, authz.AdminOrg)
			}
		}
	})
}

// confine is the containment requirement, and it is the reason runc is a table
// entry rather than a switch. Each case is a topology that has been mistaken for
// containment.
func TestConfineRequiresAPoolOfItsOwn(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		pool := func(k, v string) map[string]any { return map[string]any{k: v} }
		taint := []any{map[string]any{"key": "dedicated", "operator": "Equal",
			"value": "sandbox", "effect": "NoSchedule"}}

		for _, c := range []struct {
			name    string
			classes []*unstructured.Unstructured
			want    bool
		}{
			{"no such class", nil, false},
			{"a class with no scheduling at all",
				[]*unstructured.Unstructured{runtimeClass("runc", nil, nil)}, false},
			{"a pool with no taint — anything may join it",
				[]*unstructured.Unstructured{runtimeClass("runc", pool("pool", "sandbox"), nil)}, false},
			{"a taint with no pool — it may still land anywhere",
				[]*unstructured.Unstructured{runtimeClass("runc", nil, taint)}, false},
			{"a pool of its own",
				[]*unstructured.Unstructured{runtimeClass("runc", pool("pool", "sandbox"), taint)}, true},
			{"a pool it shares with a boundary other tenants take",
				[]*unstructured.Unstructured{
					runtimeClass("runc", pool("pool", "code-exec"), taint),
					runtimeClass("visor", pool("pool", "code-exec"), taint),
				}, false},
			{"its own pool, beside a boundary on another",
				[]*unstructured.Unstructured{
					runtimeClass("runc", pool("pool", "sandbox"), taint),
					runtimeClass("visor", pool("pool", "code-exec"), taint),
				}, true},
			{"its own pool, beside a boundary pinned nowhere",
				[]*unstructured.Unstructured{
					runtimeClass("runc", pool("pool", "sandbox"), taint),
					runtimeClass("kata-clh", nil, nil),
				}, true},
		} {
			t.Run(c.name, func(t *testing.T) {
				r := &runtime{dyn: fakeClasses(c.classes...)}
				if got := r.confine(context.Background(), "runc"); got != c.want {
					t.Fatalf("confine = %v, want %v", got, c.want)
				}
			})
		}

		// NO ANSWER IS A NO. A cluster we cannot read — no client, or an RBAC grant
		// we do not have — leaves our boundary unoffered rather than assumed.
		if (&runtime{}).confine(context.Background(), "runc") {
			t.Fatal("confine said yes with no cluster client")
		}
		if (&runtime{dyn: fakeClasses()}).confine(context.Background(), "") {
			t.Fatal("confine said yes for a boundary with no name")
		}
	})
}

// runtimeClass builds a RuntimeClass as the apiserver stores it.
func runtimeClass(name string, sel map[string]any, tol []any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1",
		"kind":       "RuntimeClass",
		"metadata":   map[string]any{"name": name},
		"handler":    name,
	}}
	s := map[string]any{}
	if len(sel) > 0 {
		s["nodeSelector"] = sel
	}
	if len(tol) > 0 {
		s["tolerations"] = tol
	}
	if len(s) > 0 {
		u.Object["scheduling"] = s
	}
	return u
}

func fakeClasses(objs ...*unstructured.Unstructured) *dynamicfake.FakeDynamicClient {
	list := map[schema.GroupVersionResource]string{k8s.RuntimeClasses: "RuntimeClassList"}
	os := make([]k8sruntime.Object, 0, len(objs))
	for _, o := range objs {
		os = append(os, o)
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(k8sruntime.NewScheme(), list, os...)
}

// away puts the cluster out of REACH for the length of a test, and it is not
// tidiness. Every case in this file is decided before the first call to one, so
// a developer's own kubeconfig makes that claim untestable — and it does worse
// than that: the first run of these tests created real pods in the real sandbox
// namespace and sat two minutes each waiting for them. A test that proves a
// refusal must not be able to succeed.
func away(t *testing.T) {
	t.Helper()
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "none"))
}

// endpoint mounts the HTTP surface with no cluster behind it, which is all these
// need: every case is decided before the first call to one.
func endpoint(t *testing.T) *zip.App {
	t.Helper()
	away(t)
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use:  %v", err)
	}
	// Use starts the reaper, and nothing stops it: it outlives this test and sweeps
	// whatever store CLOUD_SQL_DSN names when it next wakes, which is a later test's.
	// An open store there asks for that test's leases under its own holder and takes
	// them, so the later test's park is refused as "no longer this replica's". The
	// drain closes the stores, and a closed store sweeps nothing and owns nothing.
	t.Cleanup(func() { _ = Shutdown() })
	return app
}

func ask(t *testing.T, app *zip.App, org, user, body string) int {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/sandbox", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if org != "" {
		r.Header.Set("X-Org-Id", org)
	}
	if user != "" {
		r.Header.Set("X-User-Id", user)
	}
	resp, err := app.Test(r, zip.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("POST /v1/sandbox: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

func TestResumeHonorsStoredNetwork(t *testing.T) {
	t.Setenv("SANDBOX_KATA_FC", "true")
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		away(t)
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		s, err := New(cloud.Deps{})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		const org = "acme"
		store, err := storeFor(s, org)
		if err != nil {
			t.Fatal(err)
		}
		m := Sandbox{ID: "m_resume", Org: org, Kind: KindSandbox, Class: "exec", Network: networkZT,
			Runtime: shared, Status: statusRunning, Pod: podName("m_resume"), CreatedAt: time.Now().Unix()}
		if err := store.Put(ctx, m); err != nil {
			t.Fatal(err)
		}
		resume := func(spec Spec) (Sandbox, error) {
			spec.ID = m.ID
			return Lease(s, ctx, org, account.Org(org), false, "", spec)
		}
		if got, err := resume(Spec{}); err != nil || got.ID != m.ID || got.Network != networkZT || got.Runtime != shared {
			t.Fatalf("ZT resume lost the stored network or class: %+v, %v", got, err)
		}
		if _, err := resume(Spec{Runtime: preferred}); err == nil {
			t.Fatal("accepted Firecracker on a resumed ZT lease")
		}
		m.Network, m.Runtime = "", preferred
		if err := store.Put(ctx, m); err != nil {
			t.Fatal(err)
		}
		if _, err := resume(Spec{Network: networkZT}); err == nil {
			t.Fatal("accepted a new ZT tunnel on a running Firecracker lease")
		}
	})
}
