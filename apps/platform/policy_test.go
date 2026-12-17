package platform

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func setPlatformPaid(t *testing.T, paid bool, err error) {
	t.Helper()
	prev := paidCheck
	paidCheck = func(context.Context, *cloud.Service[state], string, string) (bool, error) {
		return paid, err
	}
	t.Cleanup(func() { paidCheck = prev })
}

func TestFreeBuildTierBoundsAndKataMicroVM(t *testing.T) {
	t.Setenv(buildRuntimeEnv, "")
	k := fakeK8s()

	// Free customer build: strict Kata CLH microVM, 10m deadline, bounded CPU/RAM/disk/emptyDir.
	job := k.buildJobSpec(customer, "pf-free-1", "bld_free1", "acme", "oss", "push-hanzoai",
		"ghcr.io/hanzoai/acme/oss:bld_free1", []any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
	applyBuildTierBounds(job, tierFree)

	assertHardenedPod(t, "free-customer-build", job, microVMRuntime, "buildkit")

	if got := job.GetLabels()[tierLabelKey]; got != string(tierFree) {
		t.Fatalf("tier label = %q, want %q", got, tierFree)
	}
	deadline, found, _ := unstructured.NestedInt64(job.Object, "spec", "activeDeadlineSeconds")
	if !found || deadline != defaultFreeBuildDeadlineSecs {
		t.Fatalf("free activeDeadlineSeconds = %d (found=%v), want %d", deadline, found, defaultFreeBuildDeadlineSecs)
	}

	inits, _, _ := unstructured.NestedSlice(podSpec(job.Object), "initContainers")
	if len(inits) == 0 {
		t.Fatal("customer build must keep buildkit in initContainers")
	}
	res := inits[0].(map[string]any)["resources"].(map[string]any)
	lim := res["limits"].(map[string]any)
	if lim["cpu"] != "2" || lim["memory"] != "4Gi" || lim["ephemeral-storage"] != "8Gi" {
		t.Fatalf("free build limits = %v, want cpu=2 memory=4Gi ephemeral-storage=8Gi", lim)
	}
	if got := capOf(t, job, "buildkitd"); got != freeBuildCacheLimit {
		t.Fatalf("free buildkitd sizeLimit = %v, want %q", got, freeBuildCacheLimit)
	}
	if got := capOf(t, job, "export"); got != freeBuildExportLimit {
		t.Fatalf("free export sizeLimit = %v, want %q", got, freeBuildExportLimit)
	}

	// Paid customer build gets 30m deadline; estate build gets 60m deadline.
	paidJob := k.buildJobSpec(customer, "pf-paid-1", "bld_paid1", "acme", "app", "push-hanzoai",
		"ghcr.io/hanzoai/acme/app:bld_paid1", []any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
	applyBuildTierBounds(paidJob, tierPaid)
	if d, _, _ := unstructured.NestedInt64(paidJob.Object, "spec", "activeDeadlineSeconds"); d != defaultPaidBuildDeadlineSecs {
		t.Fatalf("paid activeDeadlineSeconds = %d, want %d", d, defaultPaidBuildDeadlineSecs)
	}

	estateJob := k.buildJobSpec(estate, "pf-est-1", "bld_est1", "hanzo", "cloud", "push-hanzoai",
		"", []any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
	applyBuildTierBounds(estateJob, tierEstate)
	if d, _, _ := unstructured.NestedInt64(estateJob.Object, "spec", "activeDeadlineSeconds"); d != defaultEstateBuildDeadlineSecs {
		t.Fatalf("estate activeDeadlineSeconds = %d, want %d", d, defaultEstateBuildDeadlineSecs)
	}
}

func TestFreeTierConcurrencyAndQueueCaps(t *testing.T) {
	ctx := context.Background()
	k := fakeK8s()

	// Enqueue 2 free builds (hits defaultFreeMaxQueuedBuilds = 2).
	a := Application{Slug: "oss", RepoURL: "https://github.com/acme/oss.git", RepoBranch: "main"}
	for i, id := range []string{"bld_free_a", "bld_free_b"} {
		if _, err := k.launchBuildJobForTier(ctx, customer, tierFree, "acme", a,
			k.buildImageRef("acme", "oss", "v"+string(rune('1'+i))), "main", id); err != nil {
			t.Fatalf("free build %d failed: %v", i, err)
		}
	}

	// 3rd free build in queue is refused with errBuildQueueFull.
	if _, err := k.launchBuildJobForTier(ctx, customer, tierFree, "acme", a,
		k.buildImageRef("acme", "oss", "v3"), "main", "bld_free_c"); !errors.Is(err, errBuildQueueFull) {
		t.Fatalf("3rd queued free build: got %v, want errBuildQueueFull", err)
	}

	// Even when cluster/org ceiling is 4, resumable only starts 1 concurrent build for free tier.
	lines, err := k.buildLines(ctx, "acme")
	if err != nil {
		t.Fatalf("buildLines: %v", err)
	}
	got := resumable(lines, 4, 10)
	if len(got) != 0 {
		// Note: createBuildJob already dispatched 1; verify at most 1 is resumed (not suspended).
		t.Fatalf("expected 0 additional builds resumable while 1 free build is live, got %d", len(got))
	}
	list, err := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).List(ctx, metav1.ListOptions{LabelSelector: "hanzo.ai/org=acme"})
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	running := 0
	for i := range list.Items {
		if susp, _, _ := unstructured.NestedBool(list.Items[i].Object, "spec", "suspend"); !susp {
			running++
		}
	}
	if running != 1 {
		t.Fatalf("free org running builds = %d, want 1", running)
	}
}

func TestFreeTierPrivateBuildAndAppAndRateGates(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := context.Background()
		t.Setenv("CLOUD_PLATFORM_FREE_MAX_APPS", "2")
		t.Setenv("CLOUD_PLATFORM_FREE_BUILDS_PER_HOUR", "2")
		t.Setenv("CLOUD_PLATFORM_FREE_BUILDS_PER_DAY", "3")

		// Private build gate unit checks (free -> 402, outage -> 503, paid/estate -> nil).
		if err := requirePaidPrivateBuild(tierFree, nil, "building a private repository"); err == nil {
			t.Fatal("free tier admitted private build")
		} else if !strings.Contains(err.Error(), "paid plan") {
			t.Fatalf("unexpected free private error: %v", err)
		}
		if err := requirePaidPrivateBuild(tierFree, errors.New("commerce down"), "building a private repository"); err == nil {
			t.Fatal("billing outage admitted private build")
		}
		if err := requirePaidPrivateBuild(tierPaid, nil, "building a private repository"); err != nil {
			t.Fatalf("paid tier refused private build: %v", err)
		}
		if err := requirePaidPrivateBuild(tierEstate, nil, "building a private repository"); err != nil {
			t.Fatalf("estate tier refused private build: %v", err)
		}

		// Store-backed free app cap and free hourly build rate limit.
		store, err := openStore(t.TempDir(), nil, nil)
		if err != nil {
			t.Fatalf("openStore: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		svc := &cloud.Service[state]{State: state{store: store}}

		// App cap: 0 -> ok, 1 -> ok, 2 -> 402.
		if err := checkFreeAppLimit(svc, ctx, "acme", tierFree); err != nil {
			t.Fatalf("0 apps: %v", err)
		}
		now := time.Now().Unix()
		for _, slug := range []string{"app-1", "app-2"} {
			if err := store.CreateApplication(ctx, Application{
				ID: genID("app"), Org: "acme", ProjectID: "default", Slug: slug, Name: slug,
				Source: "git", RepoURL: "https://github.com/acme/" + slug, Status: "draft",
				CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("CreateApplication %s: %v", slug, err)
			}
		}
		if err := checkFreeAppLimit(svc, ctx, "acme", tierFree); err == nil {
			t.Fatal("free org exceeded CLOUD_PLATFORM_FREE_MAX_APPS=2")
		}
		if err := checkFreeAppLimit(svc, ctx, "acme", tierPaid); err != nil {
			t.Fatalf("paid org blocked by free app cap: %v", err)
		}

		// Build rate limit: 0 -> ok, 2 in last hour -> 429 on free, ok on paid.
		if err := checkFreeBuildRate(svc, ctx, "acme", tierFree); err != nil {
			t.Fatalf("0 builds: %v", err)
		}
		for _, bid := range []string{"bld_r1", "bld_r2"} {
			if err := store.InsertBuild(ctx, Build{
				ID: bid, Org: "acme", Status: "queued", Image: "ghcr.io/hanzoai/acme/oss:" + bid,
				CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatalf("InsertBuild %s: %v", bid, err)
			}
		}
		err = checkFreeBuildRate(svc, ctx, "acme", tierFree)
		if err == nil || !strings.Contains(err.Error(), "2 builds per hour") {
			t.Fatalf("free hourly build cap: got %v, want 429 naming 2 builds per hour", err)
		}
		if err := checkFreeBuildRate(svc, ctx, "acme", tierPaid); err != nil {
			t.Fatalf("paid org blocked by free build rate cap: %v", err)
		}
	})
}

func TestFreeTierCreateAppHTTPEnforcesCap(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		t.Setenv("CLOUD_PLATFORM_FREE_MAX_APPS", "1")
		setPlatformPaid(t, false, nil)
		app := mountApp(t)

		code, body := do(t, app, http.MethodPost, "/v1/platform/projects/default/apps", "acme", map[string]any{
			"name": "oss-1", "source": "git", "repo": map[string]any{"url": "https://github.com/acme/oss-1"},
		})
		if code != http.StatusCreated {
			t.Fatalf("first free app: got %d %s, want 201", code, body)
		}
		code, body = do(t, app, http.MethodPost, "/v1/platform/projects/default/apps", "acme", map[string]any{
			"name": "oss-2", "source": "git", "repo": map[string]any{"url": "https://github.com/acme/oss-2"},
		})
		if code != http.StatusPaymentRequired || !strings.Contains(string(body), "paid_plan_required") {
			t.Fatalf("second free app over cap: got %d %s, want 402 paid_plan_required", code, body)
		}
	})
}
