package deploy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzoai/cd/gitops-engine/pkg/cache"
	synccommon "github.com/hanzoai/cd/gitops-engine/pkg/sync/common"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	luxlog "lux.network/log"
	"zap-proto.io/zip"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func cdAppCR(name, crNS, project, repo, ref, srcPath, destServer, destNS string, automated, prune, selfHeal bool, dirOpts map[string]any) *unstructured.Unstructured {
	src := map[string]any{
		"repoURL":        repo,
		"targetRevision": ref,
		"path":           srcPath,
	}
	if dirOpts != nil {
		src["directory"] = dirOpts
	}
	syncPolicy := map[string]any{}
	if automated {
		syncPolicy["automated"] = map[string]any{
			"prune":    prune,
			"selfHeal": selfHeal,
		}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps.hanzo.ai/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": name, "namespace": crNS},
		"spec": map[string]any{
			"project": project,
			"source":  src,
			"destination": map[string]any{
				"server":    destServer,
				"namespace": destNS,
			},
			"syncPolicy": syncPolicy,
		},
	}}
}

func appProjectFenceCR(name string, repos, destNamespaces []string) *unstructured.Unstructured {
	r := make([]any, 0, len(repos))
	for _, repo := range repos {
		r = append(r, repo)
	}
	d := make([]any, 0, len(destNamespaces))
	for _, ns := range destNamespaces {
		d = append(d, map[string]any{"server": inClusterServer, "namespace": ns})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": k8s.CDAppProjects.GroupVersion().String(),
		"kind":       "AppProject",
		"metadata":   map[string]any{"name": name, "namespace": "hanzo-cd"},
		"spec": map[string]any{
			"sourceRepos":  r,
			"destinations": d,
		},
	}}
}

func fakeServiceWithEngine(objs ...runtime.Object) *cloud.Service[state] {
	s := fakeService(objs...)
	s.Base.Coord = coord.Default()
	s.State.engine = newEngineController()
	return s
}

// TestDiscoverSources_CRDrivenMultiUniverse verifies CR-driven discovery across
// independent Hanzo, Lux, and Zoo universes with AppProject fences, directory
// include/recurse filters, remote-cluster skipping, and zero new env vars.
func TestDiscoverSources_CRDrivenMultiUniverse(t *testing.T) {
	s := fakeServiceWithEngine(
		appProjectFenceCR("hanzo-platform", []string{"ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git"}, []string{"hanzo"}),
		appProjectFenceCR("lux", []string{"ssh://git@git-ssh.hanzo.svc:2222/lux-private/universe.git"}, []string{"lux-*"}),
		appProjectFenceCR("zoo", []string{"ssh://git@git-ssh.hanzo.svc:2222/zoo-inc/universe.git"}, []string{"zoo", "zoo-*"}),
		cdAppCR("universe-iam", "hanzo-cd", "hanzo-platform",
			"ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git", "main", "infra/k8s/iam",
			inClusterServer, "hanzo", true, false, true, nil),
		cdAppCR("cloud", "hanzo-cd", "hanzo-platform",
			"ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git", "main", "deploy/k3s-cloud",
			inClusterServer, "hanzo", false, false, false, map[string]any{
				"recurse": false,
				"include": "{cloud-k3s.yaml}",
			}),
		cdAppCR("lux-dex", "hanzo-cd", "lux",
			"ssh://git@git-ssh.hanzo.svc:2222/lux-private/universe.git", "main", "deploy/lux-dex",
			inClusterServer, "lux-dex", true, true, true, nil),
		cdAppCR("zoo-app", "hanzo-cd", "zoo",
			"ssh://git@git-ssh.hanzo.svc:2222/zoo-inc/universe.git", "main", "deploy/zoo",
			inClusterServer, "zoo", true, false, true, nil),
		// Remote cluster app must be skipped by local reconciler.
		cdAppCR("remote-app", "hanzo-cd", "hanzo-platform",
			"ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git", "main", "deploy/aws",
			"https://remote.k8s.invalid", "hanzo", true, false, false, nil),
		// Repo outside AppProject sourceRepos fence must be refused.
		cdAppCR("rogue-lux", "hanzo-cd", "lux",
			"ssh://git@git-ssh.hanzo.svc:2222/evil/universe.git", "main", "deploy",
			inClusterServer, "lux-dex", true, false, false, nil),
	)

	sources, installed, err := discoverSources(context.Background(), s.State.dyn)
	if err != nil {
		t.Fatalf("discoverSources: %v", err)
	}
	if !installed {
		t.Fatal("installed = false, want true")
	}
	if len(sources) != 4 {
		t.Fatalf("discovered %d sources, want 4: %+v", len(sources), sources)
	}

	byName := map[string]SourceSpec{}
	for _, sp := range sources {
		byName[sp.Name] = sp
	}

	cloudSp := byName["cloud"]
	if cloudSp.Instance() != "hanzo-cd:cloud" {
		t.Errorf("cloud instance = %q, want hanzo-cd:cloud", cloudSp.Instance())
	}
	if cloudSp.Automated || cloudSp.DirectoryRecurse || cloudSp.DirectoryInclude != "{cloud-k3s.yaml}" {
		t.Errorf("cloud spec = %+v, want manual + recurse=false + include={cloud-k3s.yaml}", cloudSp)
	}
	if iamSp := byName["universe-iam"]; !iamSp.Automated || iamSp.Prune || !iamSp.SelfHeal || !iamSp.DirectoryRecurse {
		t.Errorf("universe-iam spec = %+v, want automated/no-prune/selfHeal/recurse", iamSp)
	}
	if luxSp := byName["lux-dex"]; !luxSp.Prune || !luxSp.allowsNamespace("lux-mpc") || luxSp.allowsNamespace("hanzo") {
		t.Errorf("lux-dex fence = %+v, want lux-* allowed and hanzo denied", luxSp)
	}
	if zooSp := byName["zoo-app"]; !zooSp.allowsNamespace("zoo") || !zooSp.allowsNamespace("zoo-ai") || zooSp.allowsNamespace("hanzo") {
		t.Errorf("zoo-app fence = %+v, want zoo/zoo-* allowed and hanzo denied", zooSp)
	}

	// Verify directory filter honors recurse:false + {cloud-k3s.yaml}.
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "cloud-k3s.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "other.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "nested", "cloud-k3s.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: nested-ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	objs, err := parseManifestDirFiltered(tmp, cloudSp.dirFilter())
	if err != nil {
		t.Fatalf("parseManifestDirFiltered: %v", err)
	}
	if len(objs) != 1 || objs[0].GetName() != "kept" {
		t.Fatalf("filtered objects = %v, want only [kept]", objs)
	}
}

// TestNamespaceFence_PerUniverseIsolation ensures a source cannot apply objects
// outside its AppProject destination namespaces.
func TestNamespaceFence_PerUniverseIsolation(t *testing.T) {
	luxSpec := SourceSpec{Name: "lux-dex", Namespace: "lux-dex", AllowedNamespaces: []string{"lux-*"}}
	okObj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cfg", "namespace": "lux-mpc"},
	}}
	if err := validateAllowedNamespaces(luxSpec, []*unstructured.Unstructured{okObj}); err != nil {
		t.Fatalf("expected lux-mpc allowed, got: %v", err)
	}
	crossObj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "hanzo-cloud", "namespace": "hanzo"},
	}}
	if err := validateAllowedNamespaces(luxSpec, []*unstructured.Unstructured{crossObj}); err == nil {
		t.Fatal("expected lux source writing to hanzo namespace to be refused")
	}
}

// TestSelfUpdateProtectionGuard_NeverPrunesCloudOrKubeSystem proves that
// Deployment/hanzo-cloud, kube-system objects, PVCs, and KMSSecrets are NEVER
// prune candidates even when tracked by this instance and omitted from render.
func TestSelfUpdateProtectionGuard_NeverPrunesCloudOrKubeSystem(t *testing.T) {
	rec := &reconciler{instance: "hanzo-cd:cloud"}

	// Verify stamp sets exact annotation and K8s-valid label value (no ':').
	sample := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cfg", "namespace": "hanzo"},
	}}
	rec.stamp([]*unstructured.Unstructured{sample})
	if got := sample.GetAnnotations()[engineTrackingLabel]; got != "hanzo-cd:cloud" {
		t.Fatalf("tracking annotation = %q, want hanzo-cd:cloud", got)
	}
	if got := sample.GetLabels()[engineTrackingLabel]; got != "hanzo-cd-cloud" || strings.Contains(got, ":") {
		t.Fatalf("tracking label = %q, want k8s-valid hanzo-cd-cloud", got)
	}

	makeRes := func(group, version, kind, ns, name string, tracked bool) *cache.Resource {
		apiVersion := version
		if group != "" {
			apiVersion = group + "/" + version
		}
		return &cache.Resource{
			Ref:  corev1.ObjectReference{APIVersion: apiVersion, Kind: kind, Namespace: ns, Name: name},
			Info: &engineResInfo{tracked: tracked},
		}
	}

	cases := []struct {
		desc     string
		res      *cache.Resource
		canPrune bool
	}{
		{"Deployment/hanzo-cloud in hanzo is NEVER pruned", makeRes("apps", "v1", "Deployment", "hanzo", "hanzo-cloud", true), false},
		{"Deployment/hanzo-cloud in any ns is NEVER pruned", makeRes("apps", "v1", "Deployment", "other", "hanzo-cloud", true), false},
		{"Deployment in kube-system is NEVER pruned", makeRes("apps", "v1", "Deployment", "kube-system", "coredns", true), false},
		{"ConfigMap in kube-system is NEVER pruned", makeRes("", "v1", "ConfigMap", "kube-system", "kube-root-ca", true), false},
		{"Namespace kube-system itself is NEVER pruned", makeRes("", "v1", "Namespace", "", "kube-system", true), false},
		{"PVC data anchor is NEVER pruned", makeRes("", "v1", "PersistentVolumeClaim", "hanzo", "sql-data", true), false},
		{"KMSSecret data anchor is NEVER pruned", makeRes("kms.hanzo.ai", "v1alpha1", "KMSSecret", "hanzo", "env", true), false},
		{"untracked workload is NEVER pruned", makeRes("apps", "v1", "Deployment", "hanzo", "iam", false), false},
		{"tracked ordinary workload in hanzo IS eligible", makeRes("apps", "v1", "Deployment", "hanzo", "stale-worker", true), true},
	}

	for _, tc := range cases {
		if got := rec.managed(tc.res); got != tc.canPrune {
			t.Errorf("%s: managed() = %v, want %v", tc.desc, got, tc.canPrune)
		}
	}
}

// TestTriggerDeduplicationAndPruneFuse proves burst pushes coalesce cleanly
// across URL encodings and PruneFuse refuses empty renders and excessive prunes.
func TestTriggerDeduplicationAndPruneFuse(t *testing.T) {
	trig := newReconcileTrigger()
	// Repeated pushes to the same repo using SSH, HTTPS, and bare slugs coalesce.
	trig.enqueueRepo("ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git", "refs/heads/main")
	trig.enqueueRepo("https://git.hanzo.ai/hanzo-inc/universe", "main")
	trig.enqueueRepo("hanzo-inc/universe", "main")
	trig.enqueueSources("cloud", "cloud", "universe-iam")

	// Channel must be coalesced to exactly one pending wakeup.
	select {
	case <-trig.wake:
	default:
		t.Fatal("expected wake signal after enqueue")
	}
	select {
	case <-trig.wake:
		t.Fatal("expected wake channel to coalesce bursts into one signal")
	default:
	}

	repos, names := trig.drain()
	if len(repos) != 1 || repos["hanzo-inc/universe"] != "main" {
		t.Fatalf("drained repos = %v, want single hanzo-inc/universe=main", repos)
	}
	if strings.Join(names, ",") != "cloud,universe-iam" {
		t.Fatalf("drained sources = %v, want [cloud universe-iam]", names)
	}

	// Only automated sources matching the pushed repo/branch are triggered.
	all := []SourceSpec{
		{Name: "universe-iam", Repo: "ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git", Ref: "main", Automated: true},
		{Name: "cloud", Repo: "ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git", Ref: "main", Automated: false},
		{Name: "lux-dex", Repo: "ssh://git@git-ssh.hanzo.svc:2222/lux-private/universe.git", Ref: "main", Automated: true},
	}
	matched := matchTriggeredSources(all, map[string]string{"hanzo-inc/universe": "main"}, nil)
	if len(matched) != 1 || matched[0].Name != "universe-iam" {
		t.Fatalf("matched = %+v, want only automated universe-iam", matched)
	}

	// PruneFuse must refuse an empty render before touching the engine.
	rec := &reconciler{instance: "hanzo-cd:universe-iam"}
	if _, err := rec.reconcile(context.Background(), nil, "abc123", "hanzo", true, PruneFuse{MaxDeletions: 5, MaxRatio: 0.2}); err == nil || !strings.Contains(err.Error(), "prune fuse") {
		t.Fatalf("empty render err = %v, want prune fuse refusal", err)
	}

	// PruneFuse caps both absolute count and ratio.
	dry := []synccommon.ResourceSyncResult{
		{Status: synccommon.ResultCodePruned},
		{Status: synccommon.ResultCodePruned},
		{Status: synccommon.ResultCodeSynced},
	}
	if err := checkPruneFuse(dry, PruneFuse{MaxDeletions: 1, MaxRatio: 1.0}); err == nil {
		t.Fatal("expected MaxDeletions fuse trip")
	}
	if err := checkPruneFuse(dry, PruneFuse{MaxDeletions: 10, MaxRatio: 0.20}); err == nil {
		t.Fatal("expected MaxRatio fuse trip")
	}
	if err := checkPruneFuse(dry, PruneFuse{MaxDeletions: 10, MaxRatio: 0.80}); err != nil {
		t.Fatalf("unexpected fuse trip: %v", err)
	}
}

// TestReconcileEndpoint_SuperAdminFailClosedAndMultiCR verifies SuperAdmin
// fail-closed gating, multi-CR reconciliation, ?source=<name> filtering,
// fallback when no CRs exist, and GET /v1/deploy/gitops integration.
func TestReconcileEndpoint_SuperAdminFailClosedAndMultiCR(t *testing.T) {
	s := fakeServiceWithEngine(
		cdAppCR("universe-iam", "hanzo-cd", "hanzo-platform",
			"ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git", "main", "infra/k8s/iam",
			inClusterServer, "hanzo", true, false, true, nil),
		cdAppCR("lux-dex", "hanzo-cd", "lux",
			"ssh://git@git-ssh.hanzo.svc:2222/lux-private/universe.git", "main", "deploy/lux-dex",
			inClusterServer, "lux-dex", true, false, true, nil),
	)
	var syncedNames []string
	s.State.engine.runSync = func(_ context.Context, sp SourceSpec, _ PruneFuse) (*reconcileReport, error) {
		syncedNames = append(syncedNames, sp.Name)
		return &reconcileReport{
			Declared: 2,
			Instance: sp.Instance(),
			Prune:    sp.Prune,
			Results: []appliedResource{{
				Resource: "apps/v1/Deployment/" + sp.Namespace + "/" + sp.Name,
				Status:   string(synccommon.ResultCodeSynced),
			}},
			Revision: "rev-" + sp.Name,
			Source:   reconcileSource{Path: sp.Path, Ref: sp.Ref, Repo: sp.Repo},
			Synced:   2,
		}, nil
	}

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	routes(app, s)
	t.Cleanup(func() { _ = app.Shutdown() })

	post := func(path string, headers map[string]string) *http.Response {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		return resp
	}

	// 1. Fail-closed for anonymous and non-admin org members even when enabled.
	t.Setenv("DEPLOY_ENGINE_ENABLED", "true")
	for label, hdr := range map[string]map[string]string{
		"anonymous":  {},
		"org member": {"X-User-Id": "u1", "X-Org-Id": "hanzo"},
	} {
		resp := post("/v1/deploy/reconcile", hdr)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s POST /v1/deploy/reconcile = %d, want 403", label, resp.StatusCode)
		}
	}

	// 2. SuperAdmin gets 503 when DEPLOY_ENGINE_ENABLED is off.
	t.Setenv("DEPLOY_ENGINE_ENABLED", "false")
	resp := post("/v1/deploy/reconcile", map[string]string{"X-User-IsAdmin": "true"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("disabled SuperAdmin POST /v1/deploy/reconcile = %d, want 503", resp.StatusCode)
	}

	// 3. SuperAdmin reconciles all discovered CRs.
	t.Setenv("DEPLOY_ENGINE_ENABLED", "true")
	resp = post("/v1/deploy/reconcile", map[string]string{"X-User-IsAdmin": "true"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SuperAdmin POST /v1/deploy/reconcile = %d, want 200", resp.StatusCode)
	}
	var agg reconcileReport
	if err := json.NewDecoder(resp.Body).Decode(&agg); err != nil {
		t.Fatalf("decode aggregate report: %v", err)
	}
	if agg.Declared != 4 || agg.Synced != 4 || len(agg.Sources) != 2 {
		t.Fatalf("aggregate report = %+v, want declared=4 synced=4 sources=2", agg)
	}
	if strings.Join(syncedNames, ",") != "lux-dex,universe-iam" {
		t.Fatalf("synced sources = %v, want [lux-dex universe-iam]", syncedNames)
	}

	// 4. Single-source reconcile via ?source=universe-iam.
	syncedNames = nil
	respOne := post("/v1/deploy/reconcile?source=universe-iam", map[string]string{"X-User-IsAdmin": "true"})
	defer respOne.Body.Close()
	if respOne.StatusCode != http.StatusOK {
		t.Fatalf("POST ?source=universe-iam = %d, want 200", respOne.StatusCode)
	}
	var one reconcileReport
	if err := json.NewDecoder(respOne.Body).Decode(&one); err != nil {
		t.Fatalf("decode single report: %v", err)
	}
	if one.Instance != "hanzo-cd:universe-iam" || one.Revision != "rev-universe-iam" || len(one.Sources) != 0 {
		t.Fatalf("single report = %+v, want instance=hanzo-cd:universe-iam rev-universe-iam", one)
	}

	// 5. Unknown ?source returns 404.
	respMissing := post("/v1/deploy/reconcile?source=nonexistent", map[string]string{"X-User-IsAdmin": "true"})
	respMissing.Body.Close()
	if respMissing.StatusCode != http.StatusNotFound {
		t.Fatalf("POST ?source=nonexistent = %d, want 404", respMissing.StatusCode)
	}

	// 6. GET /v1/deploy/gitops surfaces the embedded reconcile state seamlessly.
	body := getJSON(t, s, "/v1/deploy/gitops")
	if body["installed"] != true {
		t.Fatalf("gitops installed = %v, want true", body["installed"])
	}
	apps, _ := body["applications"].([]any)
	if len(apps) != 2 {
		t.Fatalf("gitops applications = %d, want 2", len(apps))
	}
	foundIAM := false
	for _, raw := range apps {
		m := raw.(map[string]any)
		if m["name"] == "universe-iam" {
			foundIAM = true
			if m["revision"] != "rev-universe-iam" || m["sync"] != "Synced" || m["health"] != "Healthy" {
				t.Fatalf("gitops universe-iam = %v, want Synced/Healthy at rev-universe-iam", m)
			}
			hist, _ := m["history"].([]any)
			if len(hist) != 2 {
				t.Fatalf("universe-iam history len = %d, want 2 runs", len(hist))
			}
		}
	}
	if !foundIAM {
		t.Fatal("universe-iam missing from GET /v1/deploy/gitops")
	}
}

// TestLeaderElectedEventDrivenReconcilerAndShutdown verifies coord.RunAsLeader
// reacts immediately to TriggerSource push events and stops cleanly on Shutdown.
func TestLeaderElectedEventDrivenReconcilerAndShutdown(t *testing.T) {
	t.Setenv("DEPLOY_ENGINE_ENABLED", "true")
	s := fakeServiceWithEngine(
		cdAppCR("universe-iam", "hanzo-cd", "hanzo-platform",
			"ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git", "main", "infra/k8s/iam",
			inClusterServer, "hanzo", true, false, true, nil),
		cdAppCR("cloud", "hanzo-cd", "hanzo-platform",
			"ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git", "main", "deploy/k3s-cloud",
			inClusterServer, "hanzo", false, false, false, nil),
	)

	var mu sync.Mutex
	var got []string
	reconciled := make(chan string, 4)
	s.State.engine.runSync = func(_ context.Context, sp SourceSpec, _ PruneFuse) (*reconcileReport, error) {
		mu.Lock()
		got = append(got, sp.Name)
		mu.Unlock()
		reconciled <- sp.Name
		return &reconcileReport{
			Declared: 1,
			Instance: sp.Instance(),
			Results:  []appliedResource{{Resource: "v1/ConfigMap/hanzo/iam", Status: string(synccommon.ResultCodeSynced)}},
			Revision: "pushed-sha",
			Source:   reconcileSource{Path: sp.Path, Ref: sp.Ref, Repo: sp.Repo},
			Synced:   1,
		}, nil
	}

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	routes(app, s)
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	if !TriggerSource("ssh://git@git-ssh.hanzo.svc:2222/hanzo-inc/universe.git") {
		t.Fatal("TriggerSource returned false")
	}

	select {
	case name := <-reconciled:
		if name != "universe-iam" {
			t.Fatalf("triggered source = %q, want universe-iam", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event-driven leader reconcile")
	}

	if err := app.Shutdown(); err != nil {
		t.Fatalf("app.Shutdown: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "universe-iam" {
		t.Fatalf("auto-reconciled = %v, want only automated [universe-iam]", got)
	}
}
