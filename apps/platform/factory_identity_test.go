package platform

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk/forgetest"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// holdAudience stands in for a forge reached at factory.hanzo.ai that named aud
// at discovery: bindForge answers from it without asking.
func holdAudience(t *testing.T, aud string) {
	t.Helper()
	keepDoor(t)
	door.Lock()
	door.image = mintImage
	door.forge = forge.Authority{Origin: "https://factory.hanzo.ai", Audience: aud, Advertised: true}
	door.at, door.retry, door.wait, door.err = time.Now(), time.Time{}, 0, nil
	door.Unlock()
}

// forgetAudience is a deployment whose forge has never named its audience.
func forgetAudience(t *testing.T) {
	t.Helper()
	holdAudience(t, "")
	door.Lock()
	door.forge, door.at = forge.Authority{}, time.Time{}
	door.Unlock()
}

// keepDoor restores the binding as it was when the test ends.
func keepDoor(t *testing.T) {
	t.Helper()
	door.Lock()
	image, f, at := door.image, door.forge, door.at
	door.Unlock()
	t.Cleanup(func() {
		door.Lock()
		door.image, door.forge, door.at, door.retry, door.wait, door.err = image, f, at, time.Time{}, 0, nil
		door.Unlock()
	})
}

func TestNativeFactoryBuildUsesNativeIAMAndKeepsAssertionOutOfSolve(t *testing.T) {
	was := forgeHost
	forgeHost = "factory.hanzo.ai"
	t.Cleanup(func() { forgeHost = was })
	holdAudience(t, "https://factory.hanzo.ai")
	k := fakeK8s()
	job := k.buildJobSpec(estate, "test", "bld_test", "hanzo", "git", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, defaultArch, solveSecrets(estate, "https://factory.hanzo.ai/hanzoai/git.git#main", false))
	pod := podSpec(job.Object)
	if pod["serviceAccountName"] != "hanzo-reader" {
		t.Fatalf("serviceAccountName = %v, want hanzo's own reader", pod["serviceAccountName"])
	}
	if pod["automountServiceAccountToken"] != false {
		t.Fatal("automountServiceAccountToken must be false")
	}
	inits := pod["initContainers"].([]any)
	if len(inits) != 1 {
		t.Fatal("factory-identity initContainer must run before the solve")
	}
	init := inits[0].(map[string]any)
	if init["name"] != "factory-identity" {
		t.Fatalf("initContainer name = %v, want factory-identity", init["name"])
	}
	cmd, _, _ := unstructured.NestedStringSlice(init, "command")
	wantCmd := []string{"/cloud", "secret", "token", "--out", factoryTokenPath, "--scope", "read:repository read:package", "--resource", "https://factory.hanzo.ai"}
	if !slices.Equal(cmd, wantCmd) {
		t.Fatalf("factory-identity command = %v, want %v", cmd, wantCmd)
	}
	// factory-identity initContainer must remain strictly confined.
	sc, _ := init["securityContext"].(map[string]any)
	if ape, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); !found || ape {
		t.Fatalf("factory-identity allowPrivilegeEscalation = %v (found=%v), want false", ape, found)
	}
	if drop, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
		t.Fatalf("factory-identity capabilities.drop = %v, want [ALL]", drop)
	}
	if sp, _, _ := unstructured.NestedString(sc, "seccompProfile", "type"); sp != "RuntimeDefault" {
		t.Fatalf("factory-identity seccompProfile.type = %q, want RuntimeDefault", sp)
	}
	solve := pod["containers"].([]any)[0].(map[string]any)
	raw, _ := json.Marshal(solve)
	for _, forbidden := range []string{"factory-assertion", "forge-assertion", "forge-token", "forge-registry-token", "FORGE_TRACKER"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("solve leaked %s", forbidden)
		}
	}
	for _, required := range []string{"id=GIT_AUTH_TOKEN,src=" + factoryTokenPath, "id=REGISTRY_TOKEN,src=" + factoryTokenPath} {
		if !strings.Contains(string(raw), required) {
			t.Fatalf("no native factory secret %s: command=%v", required, solve["command"])
		}
	}
	customer := k.buildJobSpec(customer, "customer", "bld_customer", "tenant", "app", "push-hanzoai", "ghcr.io/hanzoai/test:1", []any{"buildctl-daemonless.sh"}, defaultArch, nil)
	raw, _ = json.Marshal(customer.Object)
	if strings.Contains(string(raw), "factory-identity") || strings.Contains(string(raw), "factory-assertion") {
		t.Fatal("customer acquired estate identity")
	}
}

// EACH ORG'S BUILD READS AS THAT ORG. An estate build runs as its own org's
// reader, which IAM maps to that org alone, so a lux build's token is lux's and
// reads only what the forge seats lux's reader in.
func TestAnEstateBuildReadsAsItsOwnOrg(t *testing.T) {
	holdAudience(t, "https://factory.hanzo.ai")
	k := fakeK8s()
	for _, org := range []string{"hanzo", "lux", "zoo", "adnexus"} {
		job := k.buildJobSpec(estate, "test", "bld_sa_"+org, org, "git", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, defaultArch, []solveSecret{forgeRead})
		if got := podSpec(job.Object)["serviceAccountName"]; got != org+"-reader" {
			t.Errorf("%s build runs as %v, want %s-reader", org, got, org)
		}
	}
}

// The build door's token is read-only, whatever the deployment's own forge client
// holds: it runs inside a tenant's solve, so it clones and reads packages and never
// carries an admin scope (write:admin makes an application token a forge site
// administrator, with Sudo).
func TestTheBuildDoorScopeIsReadOnlyAndNeverAdmin(t *testing.T) {
	if buildScope != "read:repository read:package" {
		t.Fatalf("buildScope = %q, want %q", buildScope, "read:repository read:package")
	}
	for _, s := range strings.Fields(buildScope) {
		if !strings.HasPrefix(s, "read:") || strings.HasSuffix(s, ":admin") || s == "all" {
			t.Fatalf("buildScope asks %q", s)
		}
	}
}

// THE BUILD TOKEN IS MINTED FOR THE FORGE'S OWN ORIGIN. The door dials one
// address and the forge names that same origin as its audience, so the rendered
// mint carries the forge's own answer.
func TestTheBuildDoorMintsForTheForgesOwnOrigin(t *testing.T) {
	srv := forgetest.Serve(t, http.NotFoundHandler())
	t.Setenv("CLOUD_IAM_ISSUER", srv.URL)
	was := forgeHost
	forgeHost = srv.URL
	t.Cleanup(func() { forgeHost = was })
	forgetAudience(t)
	if err := fakeK8s().bindForge(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, f := held(); f.Audience != srv.URL || !f.Advertised {
		t.Fatalf("held %+v, want the forge's own origin %s as it advertised", f, srv.URL)
	}
	job := fakeK8s().buildJobSpec(estate, "test", "bld_aud", "hanzo", "git", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, defaultArch, []solveSecret{forgeRead})
	init := podSpec(job.Object)["initContainers"].([]any)[0].(map[string]any)
	cmd, _, _ := unstructured.NestedStringSlice(init, "command")
	if i := slices.Index(cmd, "--resource"); i < 0 || i+1 >= len(cmd) || cmd[i+1] != srv.URL {
		t.Fatalf("factory-identity command = %v, want --resource %s", cmd, srv.URL)
	}
}

// An estate build carries the identity only when its solve is handed a forge
// credential; the index build, which executes nothing, mints no token.
func TestOnlyABuildHandedTheForgeCarriesTheIdentity(t *testing.T) {
	holdAudience(t, "https://git.hanzo.ai")
	job := fakeK8s().buildJobSpec(estate, "idx", "bld_idx", "hanzo", "runner", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, "", nil)
	raw, _ := json.Marshal(job.Object)
	if strings.Contains(string(raw), "factory-identity") || strings.Contains(string(raw), "factory-assertion") {
		t.Fatal("a build handed no forge credential carries the build identity")
	}
}

// ownPod is this process's pod as the kubelet reports it: its `cloud` container
// pulled at imageID.
func ownPod(imageID string, names ...string) *unstructured.Unstructured {
	if len(names) == 0 {
		names = []string{"cloud"}
	}
	var statuses []any
	for _, n := range names {
		statuses = append(statuses, map[string]any{"name": n, "imageID": imageID})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "cloud-evo-x", "namespace": "hanzo"},
		"status":   map[string]any{"containerStatuses": statuses},
	}}
}

// THE MINT IS THIS PROCESS'S OWN IMAGE, as the digest the kubelet pulled, so the
// init container that runs `cloud secret token` is the same commit as the server
// that rendered its flags. A tag, a short digest, a pod with no cloud container,
// or no pod at all names no mint, and the build is refused.
func TestTheMintIsThisProcessesOwnImage(t *testing.T) {
	const pulled = "ghcr.io/hanzo-inc/cloud@sha256:592c96c5e21b2c0ae43630b52e1bfa28111f41c0e466562674f8511f60bca5fb"
	for name, c := range map[string]struct {
		pod  *unstructured.Unstructured
		self self
		want string
	}{
		"its own container":           {pod: ownPod("docker-pullable://" + pulled), self: self{"cloud-evo-x", "hanzo"}, want: pulled},
		"its only container":          {pod: ownPod(pulled, "app"), self: self{"cloud-evo-x", "hanzo"}, want: pulled},
		"a tag":                       {pod: ownPod("ghcr.io/hanzo-inc/cloud:sha-97c14d723"), self: self{"cloud-evo-x", "hanzo"}},
		"a short digest":              {pod: ownPod("ghcr.io/hanzo-inc/cloud@sha256:592c"), self: self{"cloud-evo-x", "hanzo"}},
		"two containers, none cloud":  {pod: ownPod(pulled, "a", "b"), self: self{"cloud-evo-x", "hanzo"}},
		"not a pod":                   {pod: ownPod(pulled), self: self{}},
		"a pod that is somebody else": {pod: ownPod(pulled), self: self{"cloud-evo-y", "hanzo"}},
	} {
		t.Run(name, func(t *testing.T) {
			keepDoor(t)
			door.Lock()
			door.image = ""
			door.Unlock()
			k := fakeK8s(c.pod)
			k.self = c.self
			err := k.bindImage(t.Context())
			image, _ := held()
			if c.want == "" {
				if err == nil || image != "" {
					t.Fatalf("bound mint image %q from %s", image, name)
				}
				return
			}
			if err != nil || image != c.want {
				t.Fatalf("mint image = %q, %v; want %s", image, err, c.want)
			}
			pod := map[string]any{"volumes": []any{}}
			addFactoryIdentity(pod, "hanzo")
			if got := pod["initContainers"].([]any)[0].(map[string]any)["image"]; got != c.want {
				t.Fatalf("factory-identity runs %v, want this process's image %s", got, c.want)
			}
		})
	}
}

// standDiscovery is a forge whose identity authority answers status (200 with
// the document, anything else bare), counting asks; hold, when set, keeps each
// ask open until it is closed.
func standDiscovery(t *testing.T, status int, hold chan struct{}) *atomic.Int32 {
	t.Helper()
	var asks atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asks.Add(1)
		if hold != nil {
			<-hold
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": srv.URL})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CLOUD_IAM_ISSUER", srv.URL)
	was := forgeHost
	forgeHost = srv.URL
	t.Cleanup(func() { forgeHost = was })
	forgetAudience(t)
	return &asks
}

// THE FORGE IS ASKED ONCE AT A TIME. Launches that arrive while it is asked wait
// for that one answer; none dials the forge itself, and none holds the others
// behind its own dial.
func TestTheForgeIsAskedOnceAtATime(t *testing.T) {
	hold := make(chan struct{})
	asks := standDiscovery(t, http.StatusOK, hold)
	k := fakeK8s()
	errs := make(chan error, 8)
	for range 8 {
		go func() { errs <- k.bindForge(t.Context()) }()
	}
	for asks.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(hold)
	for range 8 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := asks.Load(); n != 1 {
		t.Fatalf("the forge was asked %d times for one answer", n)
	}
	if _, f := held(); f.Audience == "" || f.Advertised {
		t.Fatalf("held %+v, want the dialed origin of a forge that names no audience", f)
	}
}

// A FAILED ASK WAITS BEFORE THE NEXT. An unreachable forge is asked once per
// wait, which doubles with each failure, and every launch in between is refused
// at once rather than dialing again.
func TestAFailedAskWaitsBeforeTheNext(t *testing.T) {
	asks := standDiscovery(t, http.StatusBadGateway, nil)
	k := fakeK8s()
	for range 3 {
		if err := k.bindForge(t.Context()); err == nil {
			t.Fatal("bound a build to a forge that did not answer")
		}
	}
	if n := asks.Load(); n != 1 {
		t.Fatalf("the forge was asked %d times inside one wait", n)
	}
	door.Lock()
	first := door.wait
	door.retry = time.Time{}
	door.Unlock()
	if err := k.bindForge(t.Context()); err == nil || asks.Load() != 2 {
		t.Fatalf("after the wait: err %v, %d asks; want a second ask, refused", err, asks.Load())
	}
	door.Lock()
	second := door.wait
	door.Unlock()
	if first != retryFloor || second != 2*retryFloor {
		t.Fatalf("waits %v then %v, want %v then %v", first, second, retryFloor, 2*retryFloor)
	}
}

// A HELD ANSWER SERVES ONE MORE INTERVAL AT MOST. While the forge cannot be asked,
// the answer it last gave is used until it is two intervals old, and then the
// build is refused rather than bound to an answer nobody can confirm.
func TestAHeldAnswerServesOneMoreIntervalAtMost(t *testing.T) {
	asks := standDiscovery(t, http.StatusBadGateway, nil)
	holdAudience(t, "https://git.hanzo.ai")
	k := fakeK8s()
	door.Lock()
	door.at = time.Now().Add(-audienceTTL * 3 / 2)
	door.Unlock()
	if err := k.bindForge(t.Context()); err != nil {
		t.Fatalf("an answer inside its extra interval was refused: %v", err)
	}
	if asks.Load() != 1 {
		t.Fatal("an expired answer was used without asking the forge again")
	}
	door.Lock()
	door.at, door.retry = time.Now().Add(-audienceTTL*5/2), time.Time{}
	door.Unlock()
	if err := k.bindForge(t.Context()); err == nil {
		t.Fatal("an answer two intervals old bound a build while the forge was down")
	}
}

// A pod on the host network shares the node's hostname, so the pod is named by
// the downward API alone, CLOUD_POD_NAME before POD_NAME, and with neither the
// process does not know its pod rather than naming the node.
func TestThePodIsNamedByTheDownwardAPIAndNeverByTheHost(t *testing.T) {
	for _, c := range []struct{ cloud, pod, want string }{
		{"hanzo-cloud-69c88cc49-8s9mg", "", "hanzo-cloud-69c88cc49-8s9mg"},
		{"", "cloud-evo-x", "cloud-evo-x"},
		{"hanzo-cloud-69c88cc49-8s9mg", "cloud-evo-x", "hanzo-cloud-69c88cc49-8s9mg"},
		{"", "", ""},
	} {
		t.Setenv("CLOUD_POD_NAME", c.cloud)
		t.Setenv("POD_NAME", c.pod)
		if got := selfPod().name; got != c.want {
			t.Errorf("CLOUD_POD_NAME=%q POD_NAME=%q: pod %q, want %q", c.cloud, c.pod, got, c.want)
		}
	}
}
