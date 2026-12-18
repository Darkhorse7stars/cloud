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
	if pod["serviceAccountName"] != "hanzo-pusher" {
		t.Fatalf("serviceAccountName = %v, want hanzo's single workload identity (hanzo-pusher)", pod["serviceAccountName"])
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
// single workload identity (`<org>-pusher`), which IAM maps to that org alone
// and narrows to read-only buildScope at token mint, so a lux build's token is
// lux's and reads only what the forge seats lux in.
func TestAnEstateBuildReadsAsItsOwnOrg(t *testing.T) {
	holdAudience(t, "https://factory.hanzo.ai")
	k := fakeK8s()
	for _, org := range []string{"hanzo", "lux", "zoo", "adnexus"} {
		job := k.buildJobSpec(estate, "test", "bld_sa_"+org, org, "git", "push-hanzoai", "", []any{"buildctl-daemonless.sh"}, defaultArch, []solveSecret{forgeRead})
		if got := podSpec(job.Object)["serviceAccountName"]; got != org+"-pusher" {
			t.Errorf("%s build runs as %v, want %s-pusher", org, got, org)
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

// pushScope is strictly write:package — never repository writes, never admin,
// and never widens buildScope (which remains read-only).
func TestOCIPushScopeIsWritePackageOnlyAndNeverAdmin(t *testing.T) {
	if pushScope != "write:package" {
		t.Fatalf("pushScope = %q, want %q", pushScope, "write:package")
	}
	for _, s := range strings.Fields(pushScope) {
		if strings.HasSuffix(s, ":admin") || strings.Contains(s, "repository") || s == "all" {
			t.Fatalf("pushScope asks forbidden scope %q", s)
		}
	}
}

// Builds targeting oci.hanzo.ai authenticate exclusively via short-lived native
// Hanzo IAM tokens (write:package) written to Docker config.json on a
// memory-backed emptyDir — zero static Secret/push-* mounted.
func TestOCIPushUsesNativeIAMDockerConfigWithZeroStaticPushSecret(t *testing.T) {
	was := forgeHost
	forgeHost = "factory.hanzo.ai"
	t.Cleanup(func() { forgeHost = was })
	holdAudience(t, "https://factory.hanzo.ai")
	t.Setenv(buildRuntimeEnv, "")

	k := fakeK8s()

	// buildPushSecret validates ownership and returns empty secret name for oci.hanzo.ai.
	if s, err := buildPushSecret("oci.hanzo.ai/hanzo-inc/cloud:v1"); err != nil || s != "" {
		t.Fatalf("buildPushSecret(oci.hanzo.ai) = (%q, %v), want (\"\", nil)", s, err)
	}
	if _, err := buildPushSecret("oci.hanzo.ai/globex/evil:v1"); err == nil {
		t.Fatal("buildPushSecret must fail closed for unowned oci.hanzo.ai namespace")
	}

	// Estate build with forge read + oci.hanzo.ai push preserves read/write separation.
	job := k.buildJobSpec(estate, "pf-oci-est", "bld_oci_est", "hanzo", "cloud", "",
		"oci.hanzo.ai/hanzo-inc/cloud:v1", []any{"buildctl-daemonless.sh", "build"}, defaultArch,
		solveSecrets(estate, "https://factory.hanzo.ai/hanzo-inc/cloud.git#main", false))
	assertHardenedPod(t, "estate-oci-push", job, microVMRuntime, "buildkit")

	pod := podSpec(job.Object)
	if pod["serviceAccountName"] != "hanzo-pusher" {
		t.Fatalf("serviceAccountName = %v, want hanzo-pusher", pod["serviceAccountName"])
	}
	inits, mains := containersOf(job)
	if len(inits) != 2 || inits[0]["name"] != "factory-identity" || inits[1]["name"] != "oci-push-identity" {
		t.Fatalf("initContainers = %v, want [factory-identity oci-push-identity]", inits)
	}
	readCmd, _, _ := unstructured.NestedStringSlice(inits[0], "command")
	wantRead := []string{"/cloud", "secret", "token", "--out", factoryTokenPath, "--scope", "read:repository read:package", "--resource", "https://factory.hanzo.ai"}
	if !slices.Equal(readCmd, wantRead) {
		t.Fatalf("factory-identity command = %v, want %v", readCmd, wantRead)
	}
	pushCmd, _, _ := unstructured.NestedStringSlice(inits[1], "command")
	wantPush := []string{"/cloud", "secret", "token", "--out", registryConfigFile, "--scope", "write:package", "--resource", "https://factory.hanzo.ai", "--docker-config", "oci.hanzo.ai"}
	if !slices.Equal(pushCmd, wantPush) {
		t.Fatalf("oci-push-identity command = %v, want %v", pushCmd, wantPush)
	}
	if ro, _, _ := unstructured.NestedBool(inits[1], "securityContext", "readOnlyRootFilesystem"); !ro {
		t.Fatal("oci-push-identity must run with readOnlyRootFilesystem=true")
	}
	if uid, _, _ := unstructured.NestedInt64(inits[1], "securityContext", "runAsUser"); uid != buildkitUID {
		t.Fatalf("estate oci-push-identity runAsUser = %d, want %d", uid, buildkitUID)
	}

	// Zero static Secret/push-* anywhere on the pod; ghcr volume is memory emptyDir.
	foundMemDockerCfg := false
	for _, v := range asAnyList(pod["volumes"]) {
		vm := v.(map[string]any)
		if sec, ok := vm["secret"].(map[string]any); ok {
			if name, _ := sec["secretName"].(string); strings.HasPrefix(name, buildPushSecretPrefix) {
				t.Fatalf("oci.hanzo.ai build mounted static push Secret %q", name)
			}
		}
		if vm["name"] == "ghcr" {
			ed, ok := vm["emptyDir"].(map[string]any)
			if !ok || ed["medium"] != "Memory" || ed["sizeLimit"] == nil {
				t.Fatalf("ghcr volume = %v, want Memory emptyDir with sizeLimit", vm)
			}
			foundMemDockerCfg = true
		}
	}
	if !foundMemDockerCfg {
		t.Fatal("oci.hanzo.ai build missing memory emptyDir ghcr volume for DOCKER_CONFIG")
	}

	// Solve container must never mount either projected SA assertion.
	rawSolve, _ := json.Marshal(mains[0])
	for _, forbidden := range []string{"factory-assertion", "oci-push-assertion", "push-hanzo"} {
		if strings.Contains(string(rawSolve), forbidden) {
			t.Fatalf("buildkit container leaked %s", forbidden)
		}
	}

	// Each org's oci.hanzo.ai push uses that org's own pusher ServiceAccount.
	for _, tc := range []struct {
		org, image, wantSA string
	}{
		{"hanzo", "oci.hanzo.ai/hanzoai/cloud:v1", "hanzo-pusher"},
		{"hanzo", "oci.hanzo.ai/hanzo-inc/cloud:v1", "hanzo-pusher"},
		{"lux", "oci.hanzo.ai/luxfi/node:v1", "lux-pusher"},
		{"zoo", "oci.hanzo.ai/zooai/node:v1", "zoo-pusher"},
		{"adnexus", "oci.hanzo.ai/adnexustech/app:v1", "adnexus-pusher"},
	} {
		j := k.buildJobSpec(estate, "pf-oci-"+tc.org, "bld_"+tc.org, tc.org, "runner", "", tc.image, []any{"buildctl-daemonless.sh"}, defaultArch, nil)
		if got := podSpec(j.Object)["serviceAccountName"]; got != tc.wantSA {
			t.Errorf("image %s: serviceAccountName = %v, want %s", tc.image, got, tc.wantSA)
		}
	}

	// Index build to oci.hanzo.ai uses oci-push-identity alone (no factory-identity, no static Secret).
	idxName, err := k.launchIndexBuild(t.Context(), "hanzo", "oci.hanzo.ai/hanzoai/app:v1", "bld_oci_idx", []string{"linux/amd64", "linux/arm64"})
	if err != nil {
		t.Fatalf("launchIndexBuild(oci.hanzo.ai): %v", err)
	}
	idxJob := jobForBuild(t, k, idxName)
	idxInits, _ := containersOf(idxJob)
	if len(idxInits) != 1 || idxInits[0]["name"] != "oci-push-identity" {
		t.Fatalf("index initContainers = %v, want [oci-push-identity]", idxInits)
	}
	noFabricSecret(t, "oci index Job", idxJob)
}

func jobForBuild(t *testing.T, k *k8sClient, name string) *unstructured.Unstructured {
	t.Helper()
	return job(t, k, name)
}

// On the customer lane, an oci.hanzo.ai build runs the untrusted solve FIRST
// with zero credentials, then mints the write:package Docker config.json as
// crane's UID (65532) after the solve exits, then pushes via crane with zero
// static Secret/push-*.
func TestCustomerOCIPushKeepsCredentialsOutOfSolveAndUsesNativeIAM(t *testing.T) {
	holdAudience(t, "https://factory.hanzo.ai")
	t.Setenv(buildRuntimeEnv, "")

	k := fakeK8s()
	k.imagePrefix = "oci.hanzo.ai/hanzoai"
	img := k.buildImageRef("acme", "api", "main")
	name, err := k.launchBuildJob(t.Context(), customer, "acme",
		Application{Slug: "api", RepoURL: "https://github.com/acme/api", RepoBranch: "main", Dockerfile: "Dockerfile"},
		img, "main", "bld_cust_oci")
	if err != nil {
		t.Fatalf("launchBuildJob(customer, oci.hanzo.ai): %v", err)
	}
	j := job(t, k, name)
	customerShape(t, "acme oci.hanzo.ai build", j)
	noFabricSecret(t, "acme oci.hanzo.ai build", j)
	assertHardenedPod(t, "customer-oci-push", j, microVMRuntime, "")

	pod := podSpec(j.Object)
	if pod["serviceAccountName"] != "hanzo-pusher" {
		t.Fatalf("customer oci.hanzo.ai serviceAccountName = %v, want hanzo-pusher (registry namespace owner)", pod["serviceAccountName"])
	}
	inits, mains := containersOf(j)
	if len(inits) != 2 || inits[0]["name"] != "buildkit" || inits[1]["name"] != "oci-push-identity" {
		t.Fatalf("customer oci.hanzo.ai initContainers = %v, want [buildkit oci-push-identity]", inits)
	}
	if len(mains) != 1 || mains[0]["name"] != "push" {
		t.Fatalf("customer oci.hanzo.ai containers = %v, want [push]", mains)
	}
	// Customer solve must never touch any assertion or docker config.
	rawSolve, _ := json.Marshal(inits[0])
	for _, forbidden := range []string{"oci-push-assertion", "factory-assertion", "factory-identity", "DOCKER_CONFIG", "/ghcr", "push-hanzo"} {
		if strings.Contains(string(rawSolve), forbidden) {
			t.Fatalf("customer solve leaked %s", forbidden)
		}
	}
	// oci-push-identity runs as crane's UID so 0400 config.json is readable by crane alone.
	if uid, _, _ := unstructured.NestedInt64(inits[1], "securityContext", "runAsUser"); uid != pushUID {
		t.Fatalf("customer oci-push-identity runAsUser = %d, want %d", uid, pushUID)
	}
	pushCmd, _, _ := unstructured.NestedStringSlice(inits[1], "command")
	wantCmd := []string{"/cloud", "secret", "token", "--out", registryConfigFile, "--scope", "write:package", "--resource", "https://factory.hanzo.ai", "--docker-config", "oci.hanzo.ai"}
	if !slices.Equal(pushCmd, wantCmd) {
		t.Fatalf("customer oci-push-identity command = %v, want %v", pushCmd, wantCmd)
	}
	// Push container reads DOCKER_CONFIG from Memory emptyDir with zero static push Secret.
	if held := heldBy(j, mains[0]); !slices.Contains(held, "DOCKER_CONFIG") {
		t.Fatalf("customer push holds %v, want DOCKER_CONFIG", held)
	}
	rawJob, _ := json.Marshal(j.Object)
	if strings.Contains(string(rawJob), "push-hanzoai") || strings.Contains(string(rawJob), "factory-identity") {
		t.Fatalf("customer oci.hanzo.ai Job leaked static secret or factory-identity: %s", rawJob)
	}
}

// Launching an oci.hanzo.ai build (estate, customer, or index) fails closed
// before creating any Job when the forge audience cannot be bound.
func TestOCIPushRefusesLaunchWhenForgeIsUnbound(t *testing.T) {
	forgetAudience(t)
	was := forgeHost
	forgeHost = "http://forge.internal:3000"
	t.Cleanup(func() { forgeHost = was })

	k := fakeK8s()
	if _, err := k.launchBuildJob(t.Context(), customer, "acme",
		Application{Slug: "api", RepoURL: "https://github.com/acme/api", RepoBranch: "main", Dockerfile: "Dockerfile"},
		"oci.hanzo.ai/hanzoai/tenant-acme/api:main", "main", "bld_unbind_1"); err == nil {
		t.Fatal("customer oci.hanzo.ai build launched with unbound forge")
	}
	if _, err := k.launchDirectBuild(t.Context(), estate, "hanzo", "", "https://github.com/hanzoai/app", "main",
		"oci.hanzo.ai/hanzoai/app:v1", "Dockerfile", "", "", "bld_unbind_2", nil, nil); err == nil {
		t.Fatal("direct oci.hanzo.ai build launched with unbound forge")
	}
	if _, err := k.launchIndexBuild(t.Context(), "hanzo", "oci.hanzo.ai/hanzoai/app:v1", "bld_unbind_3", []string{"linux/amd64", "linux/arm64"}); err == nil {
		t.Fatal("index oci.hanzo.ai build launched with unbound forge")
	}
	if n := len(jobs(t, k)); n != 0 {
		t.Fatalf("unbound oci.hanzo.ai launches left %d Jobs behind", n)
	}
}
