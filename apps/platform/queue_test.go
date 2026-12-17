package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	providerpeer "hanzo.ai/cloud/client/provider"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"hanzo.ai/cloud/sdk/plane"
	luxlog "github.com/luxfi/log"
	"zap-proto.io/zip"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// A job the forge still holds queued gets a runner, oldest first, on its owner's
// registration token, asked once a pass. A job that has its runner, a namespace no org
// owns and a platform no node serves are passed over, and, while a GitHub job
// waits for room, the forge's half of the quota refuses the rest — six pods,
// three of them the forge's across every architecture.
func TestQueuedStartsWhatTheDeliveriesDidNot(t *testing.T) {
	s := quotaService(t, runnerQuota(map[string]any{"pods": "6"}))
	ctx := context.Background()
	s.State.rivals.wait("github", "", time.Now())
	if _, err := launch(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/gui", ID: 1,
		Labels: []string{"linux-arm64"}, URL: "https://git.hanzo.ai", Token: "reg"}); err != nil {
		t.Fatalf("the runner job 1's delivery started: %v", err)
	}
	queue := []struct {
		id                 int
		owner, repo, label string
	}{
		{1, "hanzoai", "gui", "linux-arm64"},     // has its runner
		{2, "hanzo-apps", "chat", "linux-amd64"}, // started
		{3, "lux", "node", "linux-amd64"},        // non-existent brand alias is not a namespace here
		{4, "hanzoai", "app", "macos-arm64"},     // a host's job, not a pod's
		{5, "charts", "app", "linux-amd64"},      // started, and the forge's half is full
		{6, "hanzoai", "web", "linux-amd64"},     // refused: the rest is GitHub's
		{7, "hanzoai", "site", "linux-amd64"},    // waits behind it in its pool
	}
	tokens := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if owner, ok := ownerToken(r); ok {
			tokens[owner]++
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "reg-" + owner})
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/admin/actions/jobs":
			jobs := []map[string]any{}
			for _, j := range queue {
				jobs = append(jobs, map[string]any{"id": j.id, "labels": []string{j.label},
					"url": fmt.Sprintf("https://git.hanzo.ai/v1/repos/%s/%s/actions/jobs/%d", j.owner, j.repo, j.id)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": jobs, "total_count": len(jobs)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	fc, err := forge.New(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}

	if n := queued(s, ctx, fc.Machine()); n != 2 {
		t.Fatalf("started %d, want 2", n)
	}
	list, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, j := range list.Items {
		names = append(names, j.GetName())
	}
	slices.Sort(names)
	if want := []string{"runner-factory-app-5", "runner-factory-chat-2", "runner-factory-gui-1"}; !slices.Equal(names, want) {
		t.Fatalf("runners %v, want %v", names, want)
	}
	// Each runner registers with its owner's token, never the site's: a runner of
	// one owner's pool takes only that owner's jobs.
	if want := map[string]int{"hanzoai": 1, "hanzo-apps": 1, "charts": 1}; !maps.Equal(tokens, want) {
		t.Fatalf("registration tokens asked %v, want %v: one per owner for the pass", tokens, want)
	}
	for name, owner := range map[string]string{"runner-factory-chat-2": "hanzo-apps", "runner-factory-app-5": "charts"} {
		sec, err := s.State.k8s.dyn.Resource(secretsGVR).Namespace("hanzo").Get(ctx, registrationSecret(t, s, name), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if tok := sec.Object["stringData"].(map[string]any)["token"]; tok != "reg-"+owner {
			t.Fatalf("%s registers with %v, want %s's token", name, tok, owner)
		}
	}
}

// ownerToken reports whether r asks the forge for an owner's runner
// registration token, and whose.
func ownerToken(r *http.Request) (string, bool) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/orgs/")
	if !ok || r.Method != http.MethodPost {
		return "", false
	}
	return strings.CutSuffix(rest, "/actions/runners/registration-token")
}

// A pass that finds no room for a runner of the least size reads no queue and
// makes no Job, and says why: each node's reason and each quota's.
func TestAFullClusterSaysWhyItsJobsWait(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	objs := measuredLAN()
	for _, o := range objs {
		u := o.(*unstructured.Unstructured)
		switch {
		case u.GetName() == "dgx":
			_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": "True"},
				map[string]any{"type": "MemoryPressure", "status": "True"}}, "status", "conditions")
		case u.GetKind() == "ResourceQuota":
			_ = unstructured.SetNestedStringMap(u.Object, map[string]string{"limits.memory": "509Gi"}, "status", "used")
		}
	}
	s := clusterService(t, nil, objs...)
	var buf bytes.Buffer
	s.Log = luxlog.New("test").Output(&buf)
	dial := forgeDial
	t.Cleanup(func() { forgeDial = dial })
	forgeDial = func(context.Context) (*forge.Client, error) {
		t.Error("a full cluster read the forge's queue")
		return nil, errors.New("not dialed")
	}
	ctx := context.Background()
	drain(s, ctx, true)
	want := `"why":"dgx: MemoryPressure; quota hanzo-ci-quota limits.memory: 14Gi asked, 3Gi free"`
	if logs := buf.String(); !strings.Contains(logs, "runner queue: no room for a runner; queued jobs wait") || !strings.Contains(logs, want) {
		t.Fatalf("a full pass logged:\n%s\nwant %s", logs, want)
	}
	if jobs, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(ctx, metav1.ListOptions{}); err != nil || len(jobs.Items) != 0 {
		t.Fatalf("a full pass made Jobs: %v, %v", jobs, err)
	}
}

// A full arm64 node does not end the pass. The older arm64 job waits, and so
// does the one behind it in its lane, while the newer amd64 job starts: the
// queue is oldest first, so ending the pass at the first refusal left every
// amd64 job behind arm64 legs that could not run.
func TestAFullArm64NodeDoesNotHoldBackAnAmd64Job(t *testing.T) {
	s := jobService(t)
	ctx := context.Background()
	// dgx: 117.7Gi, 80% of it for runners, a 16Gi microVM a runner.
	for id := int64(1); id <= 5; id++ {
		if _, err := launch(s, ctx, cloud.JobEvent{Org: "acme", Provider: "github", Repo: "acme/gui", ID: id,
			Labels: []string{"linux-arm64"}, Token: "jit"}); err != nil {
			t.Fatalf("arm64 runner %d of 5: %v", id, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/admin/actions/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 3, "jobs": []map[string]any{
				{"id": 4, "labels": []string{"linux-arm64"}, "url": "https://git.hanzo.ai/v1/repos/hanzo-inc/cloud/actions/jobs/4"},
				{"id": 5, "labels": []string{"linux-arm64"}, "url": "https://git.hanzo.ai/v1/repos/hanzo-inc/cloud/actions/jobs/5"},
				{"id": 6, "labels": []string{"linux-amd64"}, "url": "https://git.hanzo.ai/v1/repos/hanzo-inc/cloud/actions/jobs/6"},
			}})
		case "POST /v1/orgs/hanzo-inc/actions/runners/registration-token", "POST /v1/orgs/hanzoai/actions/runners/registration-token":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "reg"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	fc, err := forge.New(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	before := len(s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient).Actions())
	if n := queued(s, ctx, fc.Machine()); n != 1 {
		t.Fatalf("started %d, want 1 (the amd64 job)", n)
	}
	if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, "runner-factory-cloud-6", metav1.GetOptions{}); err != nil {
		t.Fatalf("the amd64 job got no runner: %v", err)
	}
	// Job 5 waited behind job 4 without reading the cluster, and job 6 was
	// placed on job 4's read: one read for the pass, which made no Job before.
	nodes := 0
	for _, a := range s.State.k8s.dyn.(*dynamicfake.FakeDynamicClient).Actions()[before:] {
		if a.GetVerb() == "list" && a.GetResource() == k8s.Nodes {
			nodes++
		}
	}
	if nodes != 1 {
		t.Fatalf("%d cluster reads, want 1", nodes)
	}
}

// A job whose workload peaked above the most memory any node of its
// architecture gives one runner holds no lane: no room that frees would admit
// it, so the newer job behind it in the amd64 lane, of another workload (its
// labels differ), starts at its own size, and the pass says why the older one
// waits.
func TestAnOutgrownJobDoesNotHoldBackItsLane(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, nil, measuredLAN()...)
	var buf bytes.Buffer
	s.Log = luxlog.New("test").Output(&buf)
	ctx := context.Background()
	org, err := forge.Org("hanzo-inc")
	if err != nil {
		t.Fatal(err)
	}
	// van, the one amd64 node of the microVM runtime, gives a runner 28413Mi at
	// most: 80% of its 54.68Gi, less its 10Gi serving pod, less the 6Gi overhead.
	labels := []string{"linux-amd64"}
	if err := s.State.store.recordRun(ctx, record{org: org, workload: workload("forge", "hanzo-inc/big", labels), arch: "amd64", pod: "b0",
		cpu: 1000, cpuPeak: 2000, mem: 38 * gi, samples: 40}, recent(0)); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/admin/actions/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 2, "jobs": []map[string]any{
				{"id": 4, "labels": labels, "url": "https://git.hanzo.ai/v1/repos/hanzo-inc/big/actions/jobs/4"},
				{"id": 5, "labels": []string{"heavy-linux-amd64"}, "url": "https://git.hanzo.ai/v1/repos/hanzo-inc/cloud/actions/jobs/5"},
			}})
		case "POST /v1/orgs/hanzo-inc/actions/runners/registration-token":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "reg"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	fc, err := forge.New(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if n := queued(s, ctx, fc.Machine()); n != 1 {
		t.Fatalf("started %d, want 1 (job 5)\n%s", n, buf.String())
	}
	if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, "runner-factory-cloud-5", metav1.GetOptions{}); err != nil {
		t.Fatalf("job 5 got no runner behind the outgrown job 4: %v", err)
	}
	if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, "runner-factory-big-4", metav1.GetOptions{}); err == nil {
		t.Fatal("job 4 got a runner below its 38Gi peak")
	}
	if want := "van: no room above its largest peak: 43776Mi needed, 28413Mi at most"; !strings.Contains(buf.String(), want) {
		t.Fatalf("the pass logged:\n%s\nwant %s", buf.String(), want)
	}
}

// A job too big for the room its nodes have now holds back its own pool, whose
// jobs are sized alike, and not its lane: a smaller job of another pool behind
// it takes the room. van has 34560Mi for runners beside its serving pod; a light
// runner holds 14Gi of it with the microVM's overhead, so an 18Gi peak (a runner
// above 20Gi, 26Gi and more with the overhead) waits for room, and the light
// pool's next job (14Gi) starts in the 20224Mi left.
func TestAHeavyJobHoldsItsPoolNotItsLane(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, nil, measuredLAN()...)
	var buf bytes.Buffer
	s.Log = luxlog.New("test").Output(&buf)
	ctx := context.Background()
	labels := []string{"linux-amd64"}
	for _, w := range []struct {
		repo string
		peak int64
	}{{"hanzo-inc/engine", 18 * gi}, {"hanzoai/cli", 2119 * mi}} {
		owner, _, _ := strings.Cut(w.repo, "/")
		org, err := forge.Org(owner)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.State.store.recordRun(ctx, record{org: org, workload: workload("forge", w.repo, labels), arch: "amd64", pod: w.repo,
			cpu: 1000, cpuPeak: 2000, mem: w.peak, samples: 40}, recent(0)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := launch(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cli", ID: 1,
		Labels: labels, URL: "https://git.hanzo.ai", Token: "reg"}); err != nil {
		t.Fatalf("the light runner already on van: %v", err)
	}
	fc := queueForge(t, [][3]string{
		{"hanzo-inc", "engine", "linux-amd64"}, // 10: waits for room
		{"hanzoai", "cli", "linux-amd64"},      // 11: starts behind it
		{"hanzo-inc", "web", "linux-amd64"},    // 12: engine's pool, held with it
	})
	if n := queued(s, ctx, fc); n != 1 {
		t.Fatalf("started %d, want 1 (job 11)\n%s", n, buf.String())
	}
	for name, made := range map[string]bool{"runner-factory-cli-11": true, "runner-factory-engine-10": false, "runner-factory-web-12": false} {
		if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{}); (err == nil) != made {
			t.Errorf("%s made: %v, want %v\n%s", name, err == nil, made, buf.String())
		}
	}
	if logs := buf.String(); strings.Count(logs, "runner deferred") != 1 || !strings.Contains(logs, "van: no room for memory") {
		t.Fatalf("the pass logged:\n%s\nwant one deferral, job 10's, for van's memory: job 12 is not asked", logs)
	}
}

// GitHub is asked to deliver again only a queued job whose every attempt was
// refused for capacity or a fault: oldest first, and no more than the free slots.
func TestRedeliverAsksAgainForJobsNeverHandedOver(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		now := time.Now()
		ago := func(d time.Duration) time.Time { return now.Add(-d) }
		job := func(id int64, guid string, when time.Time, code int, again bool) hook {
			return hook{ID: id, GUID: guid, DeliveredAt: when, StatusCode: code, Redelivery: again, Event: "workflow_job", Action: "queued"}
		}
		failed := [][]hook{{ // newest first, as GitHub lists them, over two pages
			job(90, "fresh", ago(20*time.Second), 500, false), // not waited out
			job(80, "handed", ago(3*time.Minute), 500, false), // a later attempt succeeded
			{ID: 75, GUID: "push", DeliveredAt: ago(4 * time.Minute), StatusCode: 502, Event: "push"},
			job(70, "young", ago(5*time.Minute), 429, false),  // due
			job(60, "denied", ago(6*time.Minute), 401, false), // neither capacity nor a fault
		}, {
			job(46, "spent", ago(10*time.Minute), 500, true), // five failed redeliveries
			job(45, "spent", ago(20*time.Minute), 500, true),
			job(44, "spent", ago(30*time.Minute), 500, true),
			job(43, "spent", ago(40*time.Minute), 500, true),
			job(42, "spent", ago(50*time.Minute), 500, true),
			job(41, "spent", ago(55*time.Minute), 500, false),
			job(30, "old", ago(2*time.Hour), 503, false),   // due, and the oldest
			job(10, "gone", ago(25*time.Hour), 500, false), // past the horizon
		}}
		succeeded := []hook{job(85, "handed", ago(2*time.Minute), 200, true)}

		var asked []int64
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/app/hook/deliveries":
				q := r.URL.Query()
				switch {
				case q.Get("status") == "success":
					_ = json.NewEncoder(w).Encode(succeeded)
				case q.Get("cursor") == "":
					w.Header().Set("Link", `<`+srv.URL+`/app/hook/deliveries?per_page=100&status=failure&cursor=2>; rel="next"`)
					_ = json.NewEncoder(w).Encode(failed[0])
				default:
					_ = json.NewEncoder(w).Encode(failed[1])
				}
			case r.Method == http.MethodPost:
				var id int64
				if _, err := fmt.Sscanf(r.URL.Path, "/app/hook/deliveries/%d/attempts", &id); err != nil {
					http.NotFound(w, r)
					return
				}
				asked = append(asked, id)
				w.WriteHeader(http.StatusAccepted)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		n, err := redeliver(context.Background(), srv.Client(), srv.URL, 1)
		if err != nil || n != 1 || !slices.Equal(asked, []int64{30}) {
			t.Fatalf("one free slot: asked again for %v (%d, %v), want [30]", asked, n, err)
		}
		asked = nil
		n, err = redeliver(context.Background(), srv.Client(), srv.URL, 5)
		if err != nil || n != 2 || !slices.Equal(asked, []int64{30, 70}) {
			t.Fatalf("five free slots: asked again for %v (%d, %v), want [30 70]", asked, n, err)
		}
	})
}

// A SPENT RUNNER IS RECLAIMED, NOT READ AS COVERAGE. An ephemeral runner takes
// whatever task the forge hands it, so the Job named for one job routinely runs
// another repo's and exits while this job is still queued. The pass that finds a
// FINISHED Job under that name deletes it and the next one launches a fresh
// runner — without this, nothing relaunches until the Job's TTL expires ten
// minutes later, and a release waits that long for a runner that is already gone.
func TestQueuedReclaimsASpentRunner(t *testing.T) {
	s := jobService(t)
	ctx := context.Background()
	name, err := launch(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/gui", ID: 7,
		Labels: []string{"linux-amd64"}, URL: "https://git.hanzo.ai", Token: "reg"})
	if err != nil {
		t.Fatal(err)
	}
	jobs := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo")
	spent, err := jobs.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The runner ran something and exited; the forge still holds job 7 queued.
	if err := unstructured.SetNestedField(spent.Object, int64(1), "status", "succeeded"); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Update(ctx, spent, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/admin/actions/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "jobs": []map[string]any{{
				"id": 7, "labels": []string{"linux-amd64"},
				"url": "https://git.hanzo.ai/v1/repos/hanzoai/gui/actions/jobs/7",
			}}})
		case "POST /v1/orgs/hanzo-inc/actions/runners/registration-token", "POST /v1/orgs/hanzoai/actions/runners/registration-token":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "reg"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	fc, err := forge.New(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}

	if n := queued(s, ctx, fc.Machine()); n != 0 {
		t.Fatalf("started %d on the reclaiming pass, want 0", n)
	}
	if _, err := jobs.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the spent runner is still there: %v", err)
	}
	if n := queued(s, ctx, fc.Machine()); n != 1 {
		t.Fatalf("started %d on the next pass, want the relaunch", n)
	}
	if _, err := jobs.Get(ctx, name, metav1.GetOptions{}); err != nil {
		t.Fatalf("no fresh runner: %v", err)
	}
}

// serveRunners stands provider's reconcile up on a real socket, answering the
// nth call (from 0) with answer, and returns what each call stated.
func serveRunners(t *testing.T, answer func(ctx context.Context, n int, in *client.GitHubRunnersIn) *client.GitHubRunnersOut) func() []client.GitHubRunnersIn {
	t.Helper()
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	plane.Unbind()
	var mu sync.Mutex
	var asked []client.GitHubRunnersIn
	cloud.ResetPlane()
	cloud.Plane().Post("/integrations/github/runners",
		func(ctx context.Context, in *client.GitHubRunnersIn) (*client.GitHubRunnersOut, error) {
			mu.Lock()
			n := len(asked)
			asked = append(asked, *in)
			mu.Unlock()
			return answer(ctx, n, in), nil
		},
		zip.WithOperationID(client.IntegrationsGitHubRunners))
	stop, err := cloud.ServePlane(providerpeer.App, nil)
	if err != nil {
		t.Fatalf("ServePlane(provider): %v", err)
	}
	t.Cleanup(func() { _ = stop(); cloud.ResetPlane() })
	for range 200 {
		if c, derr := net.Dial("unix", zip.SocketPath(providerpeer.App)); derr == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return func() []client.GitHubRunnersIn {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(asked)
	}
}

// A RUNNER THAT TOOK ANOTHER JOB HOLDS THE NAME ITS OWN JOB'S RUNNER NEEDS. The
// reconcile states every GitHub runner Job and which of them finished, and
// provider answers the finished ones holding a queued job's name; platform
// deletes those, and the next reconcile starts that job's runner under the same
// name. A name platform did not state finished — a live runner's, a forge
// runner's — is never deleted, whatever the answer says.
func TestReconcileGitHubReclaimsASpentRunner(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		s := jobService(t)
		ctx := context.Background()
		jobs := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo")
		start := func(ctx context.Context, provider string, id int64) string {
			ev := cloud.JobEvent{Org: "hanzo", Provider: provider, Repo: "hanzoai/dev", ID: id, Labels: []string{"linux-amd64"}, Token: "jit"}
			if provider == "forge" {
				ev.URL = "https://git.hanzo.ai"
			}
			name, err := launch(s, ctx, ev)
			if err != nil {
				t.Fatalf("launch %s %d: %v", provider, id, err)
			}
			return name
		}
		finish := func(name string) {
			j, err := jobs.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedField(j.Object, int64(1), "status", "succeeded"); err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.Update(ctx, j, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		spent, live, other := start(ctx, "github", 71), start(ctx, "github", 72), start(ctx, "forge", 5)
		finish(spent)
		finish(other)

		asked := serveRunners(t, func(ctx context.Context, n int, in *client.GitHubRunnersIn) *client.GitHubRunnersOut {
			if n == 0 {
				return &client.GitHubRunnersOut{Reclaim: []string{spent, live, other}}
			}
			start(ctx, "github", 71) // what provider's launch reaches through cloud.OnWorkflowJob
			return &client.GitHubRunnersOut{Started: 1}
		})

		reconcileGitHub(s, ctx, "hanzo", 3)
		stated := asked()
		if len(stated) != 1 || stated[0].Free != 3 {
			t.Fatalf("asked %+v, want one reconcile stating 3 free slots", stated)
		}
		done := map[string]bool{}
		for _, j := range stated[0].Jobs {
			done[j.Name] = j.Done
		}
		if len(done) != 2 || !done[spent] || done[live] {
			t.Fatalf("stated %+v, want both GitHub runners, %s finished and %s not, and no forge runner", stated[0].Jobs, spent, live)
		}
		if _, err := jobs.Get(ctx, spent, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("the spent runner is still there: %v", err)
		}
		for _, name := range []string{live, other} {
			if _, err := jobs.Get(ctx, name, metav1.GetOptions{}); err != nil {
				t.Fatalf("%s was deleted, though this pass never stated it finished: %v", name, err)
			}
		}

		reconcileGitHub(s, ctx, "hanzo", 3)
		if _, err := jobs.Get(ctx, spent, metav1.GetOptions{}); err != nil {
			t.Fatalf("the next reconcile started no runner under %s: %v", spent, err)
		}
	})
}

// A POOL WITH A HUNDRED JOBS WAITING DOES NOT HOLD EVERY SLOT AHEAD OF ONE WITH A SINGLE JOB.
// The queue arrives oldest first, and cloud's pipeline queues seventeen jobs a push: platform's one
// deploy job, newest of all, waited behind every one of them. A runner takes its owner's oldest job
// its labels cover, of any repository, so the pool — owner and labels — is what takes turns.
func TestTheForgeQueueIsServedAPoolAtATime(t *testing.T) {
	ci, deploy := []string{"linux-amd64"}, []string{"deploy-linux-amd64"}
	var jobs []forge.Job
	for id := int64(1); id <= 4; id++ {
		jobs = append(jobs, forge.Job{ID: id, Owner: "hanzo-inc", Repo: "cloud", Labels: ci})
	}
	jobs = append(jobs, forge.Job{ID: 5, Owner: "hanzo-inc", Repo: "platform", Labels: deploy},
		forge.Job{ID: 6, Owner: "hanzoai", Repo: "cli", Labels: ci}, forge.Job{ID: 7, Owner: "hanzoai", Repo: "cli", Labels: ci},
		forge.Job{ID: 8, Owner: "hanzo-inc", Repo: "web", Labels: ci})

	var got []int64
	for _, j := range fairOrder(jobs) {
		got = append(got, j.ID)
	}
	if want := []int64{1, 5, 6, 2, 7, 3, 4, 8}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v: each pool's oldest job, then each one's next; hanzo-inc/web is cloud's pool", got, want)
	}
	if len(fairOrder(nil)) != 0 {
		t.Fatal("an empty queue is not empty")
	}
}

func TestDrainDoesNotSpamWarningsWhenThereIsNoWorkloadIdentity(t *testing.T) {
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("GITHUB_APP_ID", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "")
	plane.Unbind()
	forge.Invalidate()
	forgeAbsentLog.Store(false)
	forgeAbsentUntil.Store(0)
	t.Cleanup(func() {
		forge.Invalidate()
		forgeAbsentLog.Store(false)
		forgeAbsentUntil.Store(0)
	})

	// No projected assertion, as on a local or dev Cloud. IAM answers 500 to
	// anything that does reach it, which only the outage case below does.
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "iam unavailable", http.StatusInternalServerError)
	}))
	t.Cleanup(iam.Close)
	assertion := filepath.Join(t.TempDir(), "token")
	t.Setenv("HANZO_SA_TOKEN", assertion)
	t.Setenv("HANZO_IAM_URL", iam.URL)
	t.Setenv("HANZO_IAM_ISSUER", iam.URL)
	t.Setenv("CLOUD_FACTORY_HOST", iam.URL)
	dials := 0
	dial := forgeDial
	forgeDial = func(ctx context.Context) (*forge.Client, error) { dials++; return dial(ctx) }
	t.Cleanup(func() { forgeDial = dial })

	var buf bytes.Buffer
	s := jobService(t)
	s.Log = luxlog.New("test").Output(&buf)
	ctx := context.Background()

	// Five ticks with no workload identity: zero warnings, at most one info.
	for range 5 {
		drain(s, ctx, false)
	}
	logs := buf.String()
	if strings.Contains(strings.ToLower(logs), `"level":"warn"`) || strings.Contains(logs, "no forge client") {
		t.Fatalf("an absent workload identity emitted warnings:\n%s", logs)
	}
	if got := strings.Count(logs, "no workload identity for the forge"); got != 1 {
		t.Fatalf("expected exactly 1 'no workload identity for the forge' info log across 5 ticks, got %d:\n%s", got, logs)
	}
	if !strings.Contains(logs, "local or dev Cloud") {
		t.Fatalf("the skip must say a local or dev Cloud has no workload identity, got:\n%s", logs)
	}
	if dials != 1 {
		t.Fatalf("5 ticks with no workload identity dialled the forge %d times, want 1 until the recheck window passes", dials)
	}

	// Once the window passes, the next tick tries again.
	forgeAbsentUntil.Store(0)
	drain(s, ctx, false)
	if dials != 2 {
		t.Fatalf("a tick after the recheck window dialled %d times in all, want 2", dials)
	}

	// An identity IAM cannot exchange is a fault, not an absence: it warns.
	if err := os.WriteFile(assertion, []byte("projected.assertion"), 0o600); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	forgeAbsentUntil.Store(0)
	drain(s, ctx, false)
	logs = buf.String()
	if !strings.Contains(logs, "runner queue: no forge client") {
		t.Fatalf("an IAM outage must warn 'runner queue: no forge client', got:\n%s", logs)
	}
}

// queueForge is a forge whose queue holds jobs, each {owner, repo, label}, and
// that gives every owner a registration.
func queueForge(t *testing.T, jobs [][3]string) *forge.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if owner, ok := ownerToken(r); ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "reg-" + owner})
			return
		}
		if r.Method+" "+r.URL.Path != "GET /v1/admin/actions/jobs" {
			http.NotFound(w, r)
			return
		}
		out := []map[string]any{}
		for i, j := range jobs {
			out = append(out, map[string]any{"id": 10 + i, "labels": []string{j[2]},
				"url": fmt.Sprintf("https://git.hanzo.ai/v1/repos/%s/%s/actions/jobs/%d", j[0], j[1], 10+i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jobs": out, "total_count": len(out)})
	}))
	t.Cleanup(srv.Close)
	fc, err := forge.New(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	return fc.Machine()
}

// A share refused in one lane holds back the org's jobs in that lane alone:
// its job in a lane where no other org contends still starts.
func TestAShareRefusalHoldsOnlyItsLane(t *testing.T) {
	s := liveService(t)
	ctx := context.Background()
	for i, l := range []string{"linux-arm64", "linux-arm64", "linux-amd64"} {
		if _, err := launch(s, ctx, cloud.JobEvent{Org: "hanzo", Provider: "github", Repo: "hanzoai/gui", ID: int64(100 + i),
			Labels: []string{l}, Token: "jit"}); err != nil {
			t.Fatalf("hanzo runner %d: %v", i, err)
		}
	}
	s.State.demand.wait("lux", "amd64", time.Now()) // lux waits for amd64 nodes only
	if started := queued(s, ctx, queueForge(t, [][3]string{{"hanzoai", "cli", "linux-amd64"}, {"hanzoai", "cli", "linux-arm64"}})); started != 1 {
		t.Fatalf("started %d, want hanzo's arm64 job, whose lane lux does not contend", started)
	}
	if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, "runner-factory-cli-11", metav1.GetOptions{}); err != nil {
		t.Fatalf("hanzo's arm64 forge job has no runner: %v", err)
	}
}
