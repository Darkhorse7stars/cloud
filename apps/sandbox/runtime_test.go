package sandbox

// The derivation that picks a sandbox's isolation boundary.
//
// These cases are a DATA-LOSS boundary, not input hygiene. kata-fc has no
// shared filesystem, so a sandbox that mounts a project volume under it writes
// into a tmpfs the VM destroys on exit — and nothing in Kubernetes reports
// that. The refusal has to happen here because there is no later moment at
// which it could.

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/account"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"zap-proto.io/zip"
)

func TestRuntimeForAsksTheVolumeNotTheClass(t *testing.T) {
	t.Setenv("SANDBOX_KATA_FC", "true")
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		// api.go sets Volume from the PROJECT, never from the class. These three are
		// the shapes that reach runtimeFor.
		dev := Sandbox{ID: "m_1", Class: "dev", Project: "p", Volume: "m-acme-p-abc"}
		// THE CASE A class→runtime TABLE WOULD HAVE LOST. `exec` is the class the
		// fast runtime exists for, and an exec sandbox that names a project carries
		// a volume exactly like a dev one. Keyed on class, this row silently threw
		// the org's checkout away.
		execVol := Sandbox{ID: "m_2", Class: "exec", Project: "p", Volume: "m-acme-p-abc"}
		keeps := Sandbox{ID: "m_3", Class: "exec"}

		for _, c := range []struct {
			name string
			// deploy is the fleet's own setting: what the deployment states.
			deploy string
			// ask is the caller's explicit request, empty for none.
			ask     string
			m       Sandbox
			want    string
			wantErr string
		}{
			{"empty preference", "", "", keeps, preferred, ""},
			{"legacy preference", "visor", "", dev, shared, ""},
			{"legacy preference with project", "kata-fc", "", execVol, shared, ""},
			{"explicit clh", "visor", "kata-clh", dev, shared, ""},
			{"invalid volume boundary", "", "kata-fc", dev, "", "cannot mount project volume"},
			{"explicit fc", "", "kata-fc", keeps, preferred, ""},
			{"wrong class", "", "kata-clh", keeps, "", "is not one we run"},
			{"no alternative kernel", "", "visor", keeps, "", "is not one we run"},
			{"unknown runtime", "", "runsc", keeps, "", "is not one we run"},
			{"case matters", "", "KATA-CLH", keeps, "", "is not one we run"},
		} {
			t.Run(c.name, func(t *testing.T) {
				r := &runtime{pools: everywhere()}
				got, err := r.runtimeFor(c.m, c.ask, c.deploy)
				if c.wantErr != "" {
					if err == nil {
						t.Fatalf("runtimeFor(%+v, %q) = %q, want a refusal", c.m, c.ask, got)
					}
					if !strings.Contains(err.Error(), c.wantErr) {
						t.Fatalf("refusal %q does not say %q", err, c.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("runtimeFor(%+v, %q): %v", c.m, c.ask, err)
				}
				if got != c.want {
					t.Fatalf("runtimeFor(%+v, %q) = %q, want %q", c.m, c.ask, got, c.want)
				}
			})
		}
	})
}

// THE INVARIANT, stated once and independent of the table above: whatever
// runtimeFor answers for a sandbox that mounts a volume, that runtime can hold
// one. Every case that reaches a pod goes through here, so this is the property
// that makes the silent-tmpfs failure unreachable rather than merely untested.
// It holds across the TRUST axis too, and that is the point of running both
// orgs through it: a boundary chosen for who owns the code still has to be one
// that can hold what the sandbox keeps. Two facts, one answer, no order in
// which one of them gets forgotten.
func TestRuntimeForNeverPutsAVolumeOnARuntimeThatCannotHoldIt(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		for _, org := range []string{"acme", authz.AdminOrg} {
			m := Sandbox{ID: "m_1", Org: org, Class: "dev", Project: "p", Volume: "m-acme-p-abc"}
			for _, deploy := range append([]string{""}, sorted()...) {
				for _, want := range append([]string{""}, sorted()...) {
					for _, contained := range []bool{false, true} {
						r := &runtime{}
						if contained {
							r.bare = bare()
						}
						got, err := r.runtimeFor(m, want, deploy)
						if err != nil {
							continue // refused, which is the other acceptable answer
						}
						if got == "" {
							// The node's own runtime shares a filesystem like any
							// ordinary pod, so a volume is safe there — but only the
							// deployment may ask for it. Deriving it from under a
							// deployment that NAMED a boundary would be the silent
							// downgrade this test exists to make unreachable.
							if deploy != "" {
								t.Fatalf("org=%q deploy=%q want=%q answered the node default, which the deployment did not ask for",
									org, deploy, want)
							}
							continue
						}
						if !runtimes[got].shares {
							t.Fatalf("org=%q deploy=%q want=%q = %q, which has no shared filesystem — the volume would be a tmpfs",
								org, deploy, want, got)
						}
					}
				}
			}
		}
	})
}

// THE REFUSAL REACHES THE ENDPOINT, not just the derivation.
//
// Lease is where a forced runtime would do its damage, and it refuses before it
// writes a row, creates a PVC or asks the cluster for anything — so a request
// that cannot be honoured leaves nothing behind to clean up. No cluster needed
// to prove it, which is the point: the refusal happens before the first call to
// one.
func TestLeaseRefusesAForcedRuntimeBeforeItBuildsAnything(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		s, err := New(cloud.Deps{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx := context.Background()
		const org = "acme"

		_, err = Lease(s, ctx, org, account.Org(org), false, "", Spec{Class: "dev", Project: "p", Runtime: "kata-fc"})
		if err == nil {
			t.Fatal("Lease accepted kata-fc for a sandbox that mounts a volume")
		}
		he, ok := err.(*zip.HTTPError)
		if !ok || he.Status != http.StatusBadRequest {
			t.Fatalf("refusal is %v, want a 400 — the request is wrong, not the cluster", err)
		}
		if !strings.Contains(err.Error(), "cannot mount project volume") {
			t.Fatalf("refusal %q does not say what is wrong with the request", err)
		}

		// NOTHING WAS BUILT. A refusal that still wrote the row would leave an
		// operator reading a sandbox that never existed, and would hold the
		// one-live-sandbox-per-project slot against a caller who asked correctly.
		out, err := List(s, ctx, org, "", "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(out) != 0 {
			t.Fatalf("refused lease left %d row(s) behind: %+v", len(out), out)
		}
	})
}

// THE REFUSAL REACHES THE WIRE. The test above proves the domain refuses; this
// one proves a CLIENT cannot get around it, which is a different claim and the
// one that matters now that `runtime` is a field on the request body.
//
// A browser lets somebody pick a runtime, and a browser can be made to send
// anything. So the question is not whether the picker offers a safe set — it is
// whether the endpoint does. It asks for the combination that loses data (a project
// volume under a runtime with no shared filesystem) the way a crafted client
// would, straight at the route, and requires a 400 carrying cloud's own sentence
// rather than a 201 carrying a substituted runtime.
//
// A SILENT SUBSTITUTION IS THE FAILURE BEING TESTED FOR, not merely a lost
// refusal. Handing back gvisor to someone who asked for kata-fc reads as success
// everywhere: the sandbox starts, the commands run, the files persist — and the
// person measuring the two runtimes writes down Firecracker's name beside
// gVisor's numbers. That is why the assertion is on the status AND on the
// absence of a row, and why the granted runtime is reported at all.
func TestTheEndpointRefusesARuntimeAClientCraftedForItself(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := zip.New(zip.Config{Logger: luxlog.New("test")})
		app.Use(cloud.Bridge())
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		s, err := New(cloud.Deps{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		Routes(app, s)
		const org = "acme"

		code, body := req(t, app, http.MethodPost, "/v1/sandbox", org,
			`{"class":"dev","project":"p","runtime":"kata-fc"}`)
		if code != http.StatusBadRequest {
			t.Fatalf("POST /v1/sandbox with a volume + kata-fc = %d %s, want 400 — "+
				"a client must not be able to obtain a runtime the policy refuses", code, body)
		}
		// The reason has to be READABLE, because a person is going to read it. A bare
		// 400 sends them to the logs of a service they cannot see.
		if !strings.Contains(string(body), "cannot mount project volume") {
			t.Fatalf("refusal body %s does not say why the request is wrong", body)
		}

		// And it refused BEFORE building anything: no row, so no sandbox an operator
		// has to explain and no project slot held against the next honest request.
		code, body = req(t, app, http.MethodGet, "/v1/sandbox", org, "")
		if code != http.StatusOK {
			t.Fatalf("GET /v1/sandbox = %d %s", code, body)
		}
		var listed struct {
			Sandboxes []Sandbox `json:"sandboxes"`
		}
		if err := json.Unmarshal(body, &listed); err != nil {
			t.Fatalf("shape: %v (%s)", err, body)
		}
		if len(listed.Sandboxes) != 0 {
			t.Fatalf("a refused lease left %d row(s) behind: %+v", len(listed.Sandboxes), listed.Sandboxes)
		}

		// The unknown-runtime refusal is the same shape, and it is the one a typo
		// produces: without it the pod sits Pending forever with nothing said.
		if code, body = req(t, app, http.MethodPost, "/v1/sandbox", org,
			`{"class":"exec","runtime":"firecracker"}`); code != http.StatusBadRequest ||
			!strings.Contains(string(body), "is not one we run") {
			t.Fatalf("POST with an invented runtime = %d %s, want 400 naming the set we run", code, body)
		}
	})
}

// THE SANDBOX SAYS WHICH RUNTIME IT GOT, and the point of the field is that it
// can differ from the one asked for. A caller that can only read back its own
// request learns nothing; the derivation is allowed to answer something else,
// and the answer is the only honest label for a measurement.
//
// No cluster is needed to prove the reporting, only the lease that fails to
// reach one: Lease writes the row with the granted runtime BEFORE it calls the
// cluster, so the row it leaves behind on a 503 carries exactly the value the
// pod spec would have been built from.
func TestASandboxReportsTheRuntimeItGotNotTheOneItAskedFor(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		t.Setenv("CLOUD_DATA_DIR", t.TempDir())
		s, err := New(cloud.Deps{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		// A fleet set to the fast runtime. A dev sandbox cannot have it — it mounts a
		// volume — so the deployment preference is derived down to the shared one,
		// and that, not "kata-fc", is what the row must say.
		serveFleet(t, "kata-fc")
		// No cluster, said once and immediately. A developer machine may well have a
		// kubeconfig, and then this test spends the full start timeout waiting for a
		// pod it does not need — the row is written before the cluster is asked, so
		// the answer is already there.
		s.State.rt.dyn = nil
		ctx := context.Background()
		const org = "acme"

		if _, err = Lease(s, ctx, org, account.Org(org), false, "", Spec{Class: "dev", Project: "p"}); err == nil {
			t.Fatal("Lease reached a cluster in a unit test")
		}
		out, err := List(s, ctx, org, "", "")
		if err != nil || len(out) != 1 {
			t.Fatalf("List = %+v, %v — want the one row Lease recorded", out, err)
		}
		if out[0].Runtime != shared {
			t.Fatalf("row says runtime %q, but a volume-bearing sandbox on a kata-fc fleet gets %q",
				out[0].Runtime, shared)
		}
	})
}

// archIn is the architectures a pod spec's required node affinity admits, nil
// when it states none.
func archIn(t *testing.T, spec map[string]any) []string {
	t.Helper()
	terms, _, _ := unstructured.NestedSlice(spec, "affinity", "nodeAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	if len(terms) == 0 {
		return nil
	}
	if len(terms) != 1 {
		t.Fatalf("want one node selector term, got %v", terms)
	}
	exprs, _, _ := unstructured.NestedSlice(terms[0].(map[string]any), "matchExpressions")
	var arch []map[string]any
	for _, x := range exprs {
		e := x.(map[string]any)
		switch e["key"] {
		case "kubernetes.io/arch":
			arch = append(arch, e)
		case k8s.DiskLabel: // every sandbox avoids disk pressure; TestASandboxAvoidsDiskPressure
		default:
			t.Fatalf("the affinity is not an architecture: %v", e)
		}
	}
	if len(arch) == 0 {
		return nil
	}
	if len(arch) != 1 || arch[0]["operator"] != "In" {
		t.Fatalf("want one architecture expression, got %v", exprs)
	}
	e := arch[0]
	var out []string
	for _, v := range e["values"].([]any) {
		out = append(out, v.(string))
	}
	return out
}

// EVERY PINNED IMAGE RUNS ONLY WHERE ITS BYTES RUN. The pools are amd64 and
// arm64 and the images are amd64, so a pod with no constraint lands on arm64 and
// fails its first exec. Quantified over the table and the admin substitution, so
// a class added later is covered without being named here.
func TestAPinnedImageIsKeptToItsArchitecture(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := &runtime{ns: "hanzo-sandboxes", image: "oci.hanzo.ai/hanzoai/sandbox", tag: "1.3.4"}
		for _, super := range []bool{false, true} {
			for _, class := range classNames() {
				m := Sandbox{ID: "m_1", Class: class, Pod: "m-1", Org: "acme", Image: r.imageFor(class, super)}
				spec := r.podSpec(m, cred{}).Object["spec"].(map[string]any)
				if got := archIn(t, spec); !slices.Equal(got, []string{"amd64"}) {
					t.Fatalf("%s (super=%v, %s): architectures %v, want [amd64]", class, super, m.Image, got)
				}
			}
		}
	})
}

// AN IMAGE PUBLISHED FOR BOTH SAYS SO, per image and beside its digest.
func TestAMultiArchPinAdmitsBoth(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		t.Setenv("SANDBOX_IMAGE_DIGEST_DEV", "sha256:abc")
		t.Setenv("SANDBOX_IMAGE_ARCH_DEV", "amd64, arm64")
		r := &runtime{ns: "hanzo-sandboxes", image: "oci.hanzo.ai/hanzoai/sandbox", tag: "1.3.4"}
		dev := r.podSpec(Sandbox{Class: "dev", Pod: "m-1", Org: "acme", Image: r.imageFor("dev", false)}, cred{})
		if got := archIn(t, dev.Object["spec"].(map[string]any)); !slices.Equal(got, []string{"amd64", "arm64"}) {
			t.Fatalf("dev architectures %v, want [amd64 arm64]", got)
		}
		exec := r.podSpec(Sandbox{Class: "exec", Pod: "m-2", Org: "acme", Image: r.imageFor("exec", false)}, cred{})
		if got := archIn(t, exec.Object["spec"].(map[string]any)); !slices.Equal(got, []string{"amd64"}) {
			t.Fatalf("exec took dev's architectures: %v", got)
		}
	})
}

// A SANDBOX STAYS OFF A NODE UNDER DISK PRESSURE, whatever its image: it writes
// to its node's disk like a build does.
func TestASandboxAvoidsDiskPressure(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := &runtime{ns: "hanzo-sandboxes", image: "oci.hanzo.ai/hanzoai/sandbox", tag: "1.3.4"}
		for _, image := range []string{r.imageFor("exec", false), "oci.hanzo.ai/acme/tool:1"} {
			spec := r.podSpec(Sandbox{Class: "exec", Pod: "m-1", Org: "acme", Image: image}, cred{}).Object["spec"].(map[string]any)
			terms, _, _ := unstructured.NestedSlice(spec, "affinity", "nodeAffinity",
				"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
			if len(terms) != 1 {
				t.Fatalf("%s: terms %v", image, terms)
			}
			exprs, _, _ := unstructured.NestedSlice(terms[0].(map[string]any), "matchExpressions")
			found := false
			for _, x := range exprs {
				e := x.(map[string]any)
				found = found || e["key"] == k8s.DiskLabel && e["operator"] == "NotIn"
			}
			if !found {
				t.Fatalf("%s: no %s NotIn requirement in %v", image, k8s.DiskLabel, exprs)
			}
		}
	})
}

// A CALLER-NAMED IMAGE IS NOT GUESSED AT. Its architecture is unknown, so it
// carries no constraint rather than one that might refuse it.
func TestACallerNamedImageCarriesNoArchitecture(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		r := &runtime{ns: "hanzo-sandboxes", image: "oci.hanzo.ai/hanzoai/sandbox", tag: "1.3.4"}
		u := r.podSpec(Sandbox{Class: "exec", Pod: "m-1", Org: "acme", Image: "oci.hanzo.ai/acme/tool:1"}, cred{})
		if got := archIn(t, u.Object["spec"].(map[string]any)); got != nil {
			t.Fatalf("a caller-named image was constrained to %v", got)
		}
	})
}
