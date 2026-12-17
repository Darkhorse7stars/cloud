package platform

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// slowJobs makes every Job create take a while, as an API server under load
// does, so launches that read the cluster at once all read it before any of
// their Jobs exists.
type slowJobs struct{ dynamic.Interface }

func (d slowJobs) Resource(r schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	if r != jobsGVR {
		return d.Interface.Resource(r)
	}
	return slowJobsIn{d.Interface.Resource(r)}
}

type slowJobsIn struct {
	dynamic.NamespaceableResourceInterface
}

func (d slowJobsIn) Namespace(ns string) dynamic.ResourceInterface {
	return slowJob{d.NamespaceableResourceInterface.Namespace(ns)}
}

type slowJob struct{ dynamic.ResourceInterface }

func (d slowJob) Create(ctx context.Context, obj *unstructured.Unstructured, opts metav1.CreateOptions, sub ...string) (*unstructured.Unstructured, error) {
	time.Sleep(100 * time.Millisecond)
	return d.ResourceInterface.Create(ctx, obj, opts, sub...)
}

// Launches are admitted one at a time: each reads the cluster, places its
// runner and makes its Job before the next reads. evo holds four 16Gi
// microVMs; five deliveries at once used to read it empty and pin all five.
func TestLaunchesAreAdmittedOneAtATime(t *testing.T) {
	s := liveService(t)
	s.State.k8s.dyn = slowJobs{s.State.k8s.dyn}
	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = launch(s, context.Background(), cloud.JobEvent{Provider: "github", Org: []string{"hanzo", "acme"}[i%2],
				Repo: "hanzoai/gui", ID: int64(500 + i), Token: "jit", Labels: []string{"linux-amd64"}})
		}()
	}
	wg.Wait()
	jobs, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	onEvo, refused := 0, 0
	for i := range jobs.Items {
		if readRunner(&jobs.Items[i]).node == "evo" {
			onEvo++
		}
	}
	for _, err := range errs {
		if errors.Is(err, errTooManyRunners) && strings.Contains(err.Error(), "evo: no room for memory") {
			refused++
		}
	}
	if onEvo != 4 || refused != 1 {
		t.Fatalf("five launches at once: %d runners on evo, %d refused for its room (%v); want four and one", onEvo, refused, errs)
	}
}

// Of a deployment's replicas, only the one holding the queue's lease admits a
// runner; another's launch is refused as capacity, so the job stays queued for
// the queue loop, which runs on the holder. Two replicas admitting at once each
// read the cluster before the other's Job existed.
func TestOnlyTheQueueLeaseHolderAdmits(t *testing.T) {
	one := liveService(t)
	pods := coordtest.Replicas(t, 2)
	two := &cloud.Service[state]{Log: one.Log, Brand: one.Brand, State: state{k8s: one.State.k8s, store: one.State.store}}
	one.Coord, two.Coord = pods("cloud-0"), pods("cloud-1")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, s := range []*cloud.Service[state]{one, two} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = launch(s, context.Background(), cloud.JobEvent{Provider: "github", Org: "hanzo",
				Repo: "hanzoai/gui", ID: int64(600 + i), Token: "jit", Labels: []string{"linux-amd64"}})
		}()
	}
	wg.Wait()
	admitted, deferred := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			admitted++
		case errors.Is(err, errTooManyRunners) && strings.Contains(err.Error(), "the replica that holds "+queueLease):
			deferred++
		}
	}
	if admitted != 1 || deferred != 1 {
		t.Fatalf("two replicas' launches: %v; want one admitted and one deferred to the lease's holder", errs)
	}
}

// Every microVM on a node boots at its limit, a build's as much as a runner's:
// two builds (4Gi asked, 16Gi limit) and three 16Gi runners are 80.2Gi, past
// evo's 78.4Gi of room for microVMs, though their requests are 56.2Gi.
func TestBuildMicroVMsHoldTheirLimits(t *testing.T) {
	build := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": name, "namespace": "hanzo-build"},
			"spec": map[string]any{
				"nodeName": "evo", "runtimeClassName": microVMRuntime,
				"overhead": map[string]any{"cpu": "1", "memory": "32Mi"},
				"containers": []any{map[string]any{"name": "buildkitd", "resources": map[string]any{
					"requests": map[string]any{"cpu": "2", "memory": "4Gi"},
					"limits":   map[string]any{"cpu": "8", "memory": "16Gi"},
				}}},
			},
			"status": map[string]any{"phase": "Running"},
		}}
	}
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, nil, append(lanNodes(), liveQuota(), liveLimits(), kataClass(), build("b1"), build("b2"))...)
	ctx := context.Background()
	ev := cloud.JobEvent{Provider: "github", Org: "hanzo", Repo: "hanzoai/gui", Token: "jit", Labels: []string{"linux-amd64"}, ID: 1}
	for i, org := range []string{"hanzo", "acme"} {
		ev.ID, ev.Org = int64(1+i), org
		if _, err := launch(s, ctx, ev); err != nil {
			t.Fatalf("runner %d of 2 beside two builds: %v", i+1, err)
		}
	}
	ev.ID, ev.Org = 3, "zoo"
	if _, err := launch(s, ctx, ev); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "evo: no room for memory limits: 16416Mi asked, 14617Mi free") {
		t.Fatalf("a third runner beside two builds on evo: %v, want evo's refusal for limits", err)
	}
}

// While another org is in the cluster, one org holds at most half of the
// memory the nodes have for microVMs. An org whose history has one heavy peak
// asks 56Gi limits; two such runners would take evo whole and most of dgx,
// leaving every other org one runner.
func TestAnOrgHoldsHalfTheMicroVMRoom(t *testing.T) {
	s := liveService(t)
	ctx := context.Background()
	for _, c := range []struct{ arch, label string }{{"amd64", "linux-amd64"}, {"arm64", "linux-arm64"}} {
		work := workload("github", "hog/big", []string{c.label})
		for i := range 20 {
			mem := int64(gi)
			if i == 0 {
				mem = 48 * gi
			}
			if err := s.State.store.recordRun(ctx, record{org: "hog", workload: work, arch: c.arch, pod: fmt.Sprint(work, i),
				cpu: 1000, cpuPeak: 2000, mem: mem, samples: 40}, recent(i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	acme := cloud.JobEvent{Provider: "github", Org: "acme", Repo: "acme/web", Token: "jit", Labels: []string{"linux-arm64"}, ID: 10}
	if _, err := launch(s, ctx, acme); err != nil {
		t.Fatalf("acme's runner: %v", err)
	}
	// Past half of the nodes' 172Gi, with the quota's half of limits out of the way.
	v, err := s.State.k8s.readCluster(ctx, "hanzo")
	if err != nil {
		t.Fatal(err)
	}
	held := charge{pods: 1, req: amount{1000, gi, 0}, lim: amount{1000, 56 * gi, 0}}
	if err := v.share("hog", "github", runnerPriorityClass, "amd64", held, runnerPolicy(ctx)); err != nil {
		t.Fatalf("one 56Gi runner: %v", err)
	}
	v.runners = append(v.runners, runner{org: "hog", provider: "github", priority: runnerPriorityClass, shape: shape{lim: amount{0, 56 * gi, 0}}})
	v.quotas = nil
	if err := v.share("hog", "github", runnerPriorityClass, "amd64", held, runnerPolicy(ctx)); !errors.Is(err, errShare) || !strings.Contains(err.Error(), "org hog would hold more than half of the") {
		t.Fatalf("a second 56Gi runner of one org: %v, want the microVM half's refusal", err)
	}
	ev := cloud.JobEvent{Provider: "github", Org: "hog", Repo: "hog/big", Token: "jit", Labels: []string{"linux-amd64"}, ID: 1}
	if _, err := launch(s, ctx, ev); err != nil {
		t.Fatalf("hog's first runner: %v", err)
	}
	ev.ID, ev.Labels = 2, []string{"linux-arm64"}
	if _, err := launch(s, ctx, ev); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "org hog would hold more than half") {
		t.Fatalf("hog's second 56Gi runner: %v, want its share's refusal", err)
	}
	acme.ID = 11
	if _, err := launch(s, ctx, acme); err != nil {
		t.Fatalf("acme's second runner beside hog's: %v", err)
	}
}

// An org's share is a rule for contention, not a cap. Every forge namespace of
// the estate is org hanzo's, so hanzo's forge holding the forge's half is
// hanzo's org half too: with no other org in the cluster hanzo's GitHub job
// takes a free pod. Once another org waits — refused, or with a launch in
// flight — or holds a runner, the share applies.
func TestAnOrgsShareAppliesOnlyUnderContention(t *testing.T) {
	s := liveService(t)
	ctx := context.Background()
	forge := cloud.JobEvent{Provider: "forge", Org: "hanzo", Repo: "hanzoai/cli", Token: "reg", URL: "https://git.hanzo.ai"}
	for i, l := range []string{"linux-arm64", "linux-arm64", "linux-amd64"} {
		forge.ID, forge.Labels = int64(300+i), []string{l}
		if _, err := launch(s, ctx, forge); err != nil {
			t.Fatalf("hanzo forge runner %d of 3: %v", i+1, err)
		}
	}
	gh := cloud.JobEvent{Provider: "github", Org: "hanzo", Repo: "hanzoai/gui", Token: "jit", Labels: []string{"linux-amd64"}, ID: 400}
	if _, err := launch(s, ctx, gh); err != nil {
		t.Fatalf("hanzo's GitHub runner with 3 of 6 pods free and no other org: %v", err)
	}
	s.State.demand.note("acme", time.Now())
	gh.ID, gh.Labels = 401, []string{"linux-arm64"}
	if _, err := launch(s, ctx, gh); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "org hanzo would hold more than half") {
		t.Fatalf("hanzo's fifth runner with acme waiting: %v, want its share's refusal", err)
	}
	if got := s.State.demand.orgs(time.Now().Add(demandWindow)); got["acme"] {
		t.Fatalf("acme waits %v after it was last refused: %v", demandWindow, got)
	}
	done := s.State.demand.enter("zoo")
	if got := s.State.demand.orgs(time.Now().Add(demandWindow)); !got["zoo"] {
		t.Fatalf("a launch in flight is not waiting: %v", got)
	}
	done()
	if got := s.State.demand.orgs(time.Now().Add(demandWindow)); got["zoo"] {
		t.Fatalf("a launch decided still waits: %v", got)
	}
}

// A deploy runner is the platform's, not its org's: admin's CI runners holding
// admin's half do not hold its deploy back.
func TestADeployRunnerHoldsNoOrgsShare(t *testing.T) {
	s := liveService(t)
	ctx := context.Background()
	if _, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "acme", Repo: "acme/web", Token: "jit", Labels: []string{"linux-amd64"}, ID: 1}); err != nil {
		t.Fatalf("acme's runner: %v", err)
	}
	for i := range 3 {
		if _, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "admin", Repo: "hanzoai/ci", Token: "jit", Labels: []string{"linux-arm64"}, ID: int64(100 + i)}); err != nil {
			t.Fatalf("admin CI runner %d of 3: %v", i+1, err)
		}
	}
	ev := cloud.JobEvent{Provider: "github", Org: "admin", Repo: "hanzoai/ci", Token: "jit", Labels: []string{"linux-amd64"}, ID: 199}
	if _, err := launch(s, ctx, ev); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "org admin would hold more than half") {
		t.Fatalf("admin's fourth CI runner: %v, want its share's refusal", err)
	}
	if _, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "admin", Repo: "hanzoai/site", Token: "jit", Labels: []string{"deploy-linux-amd64"}, ID: 200}); err != nil {
		t.Fatalf("admin's deploy runner with evo and the quota holding room for it: %v", err)
	}
}

// Deploy runners, which preempt every other and are chosen by a job's own
// label, together hold at most half of a quota, so CI keeps the rest; a
// deploy waiting is no org's demand.
func TestDeployRunnersHoldHalfTheQuota(t *testing.T) {
	s := liveService(t)
	ctx := context.Background()
	for i, l := range []string{"deploy-linux-amd64", "deploy-linux-arm64", "deploy-linux-arm64"} {
		if _, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "admin", Repo: "hanzoai/site", Token: "jit", Labels: []string{l}, ID: int64(700 + i)}); err != nil {
			t.Fatalf("deploy runner %d of 3: %v", i+1, err)
		}
	}
	_, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "admin", Repo: "hanzoai/site", Token: "jit", Labels: []string{"deploy-linux-amd64"}, ID: 799})
	if !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "deploy runners would hold more than half of quota hanzo-ci-quota pods") {
		t.Fatalf("a fourth deploy runner: %v, want the deploy half's refusal", err)
	}
	if got := s.State.demand.orgs(time.Now()); len(got) != 0 {
		t.Fatalf("a refused deploy runner is an org's demand: %v", got)
	}
	if _, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "acme", Repo: "acme/web", Token: "jit", Labels: []string{"linux-amd64"}, ID: 800}); err != nil {
		t.Fatalf("acme's CI beside three deploys: %v", err)
	}
}

// A spent runner's Job is deleted only if it is still the one read finished: a
// Job made under its name since is a fresh runner, mid-run.
func TestReclaimDeletesOnlyTheJobItRead(t *testing.T) {
	k := fakeK8sRaw(&unstructured.Unstructured{Object: map[string]any{"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{"name": "runner-factory-x-1", "namespace": "hanzo", "uid": "u2"}}})
	fake := k.dyn.(*dynamicfake.FakeDynamicClient)
	fake.PrependReactor("get", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "batch/v1", "kind": "Job",
			"metadata": map[string]any{"name": "runner-factory-x-1", "namespace": "hanzo", "uid": "u1"},
			"status":   map[string]any{"succeeded": int64(1)}}}, nil
	})
	var asked *metav1.Preconditions
	fake.PrependReactor("delete", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		asked = a.(clienttesting.DeleteAction).GetDeleteOptions().Preconditions
		return false, nil, nil
	})
	if _, err := k.reclaimSpentRunner(context.Background(), "hanzo", "runner-factory-x-1"); err != nil {
		t.Fatal(err)
	}
	if asked == nil || asked.UID == nil || *asked.UID != "u1" {
		t.Fatalf("reclaim deleted with preconditions %+v; want the uid it read (u1)", asked)
	}
}

// deadAfterJob ends the launch's context once its Job lands and refuses every
// call on an ended context, as client-go does: the queue lease lost, or the
// delivery's caller gone, between the Job and its Secret.
type deadAfterJob struct {
	dynamic.Interface
	cancel context.CancelFunc
}

func (d deadAfterJob) Resource(r schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return deadAfterJobIn{d.Interface.Resource(r), r, d.cancel}
}

type deadAfterJobIn struct {
	dynamic.NamespaceableResourceInterface
	r      schema.GroupVersionResource
	cancel context.CancelFunc
}

func (d deadAfterJobIn) Namespace(ns string) dynamic.ResourceInterface {
	return deadAfterJobNS{d.NamespaceableResourceInterface.Namespace(ns), d.r, d.cancel}
}

type deadAfterJobNS struct {
	dynamic.ResourceInterface
	r      schema.GroupVersionResource
	cancel context.CancelFunc
}

func (d deadAfterJobNS) Create(ctx context.Context, obj *unstructured.Unstructured, opts metav1.CreateOptions, sub ...string) (*unstructured.Unstructured, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := d.ResourceInterface.Create(ctx, obj, opts, sub...)
	if err == nil && d.r == jobsGVR {
		d.cancel()
	}
	return out, err
}

func (d deadAfterJobNS) Delete(ctx context.Context, name string, opts metav1.DeleteOptions, sub ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.ResourceInterface.Delete(ctx, name, opts, sub...)
}

// A launch whose context ends between its Job and its Secret deletes the Job
// all the same: left, its pod would wait for a Secret that never comes, holding
// a quota pod and its node's room until the Job's deadline.
func TestAnAdmissionCutShortLeavesNoJob(t *testing.T) {
	s := liveService(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.State.k8s.dyn = deadAfterJob{s.State.k8s.dyn, cancel}
	if _, err := launch(s, ctx, cloud.JobEvent{Provider: "forge", Org: "hanzo", Repo: "hanzoai/cli", ID: 7, Token: "reg",
		URL: "https://git.hanzo.ai", Labels: []string{"linux-amd64"}}); err == nil {
		t.Fatal("a launch whose context ended before its Secret succeeded")
	}
	jobs, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("%d Job(s) left with no registration", len(jobs.Items))
	}
}

// A rolling update runs two processes of a deployment that declares one
// replica. Each takes the queue's lease to admit, so only one does.
func TestARollingUpdateAdmitsOnOneProcess(t *testing.T) {
	one := liveService(t)
	pods := coordtest.Replicas(t, 1)
	two := &cloud.Service[state]{Log: one.Log, Brand: one.Brand, State: state{k8s: one.State.k8s, store: one.State.store}}
	one.Coord, two.Coord = pods("cloud-old"), pods("cloud-new")
	admitted, deferred := 0, 0
	for i, s := range []*cloud.Service[state]{one, two} {
		_, err := launch(s, context.Background(), cloud.JobEvent{Provider: "github", Org: "hanzo",
			Repo: "hanzoai/gui", ID: int64(650 + i), Token: "jit", Labels: []string{"linux-amd64"}})
		switch {
		case err == nil:
			admitted++
		case errors.Is(err, errTooManyRunners) && strings.Contains(err.Error(), queueLease):
			deferred++
		default:
			t.Fatalf("launch on process %d: %v", i, err)
		}
	}
	if admitted != 1 || deferred != 1 {
		t.Fatalf("two processes of one replica: %d admitted, %d deferred; want one and one", admitted, deferred)
	}
}

// A forge runner's two containers run in the state directory the register
// container writes .runner to, whatever the image's WORKDIR; and the register
// container's shape meets the LimitRange's maxLimitRequestRatio as the runner's
// does, or the pod is refused while GitHub's start.
func TestTheRegisterContainerMeetsTheNamespace(t *testing.T) {
	lr := liveLimits()
	limits, _, _ := unstructured.NestedSlice(lr.Object, "spec", "limits")
	limits[0].(map[string]any)["maxLimitRequestRatio"] = map[string]any{"cpu": "4", "memory": "2"}
	_ = unstructured.SetNestedSlice(lr.Object, limits, "spec", "limits")
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, nil, append(lanNodes(), liveQuota(), lr, kataClass())...)
	name, err := launch(s, context.Background(), cloud.JobEvent{Provider: "forge", Org: "hanzo", Repo: "hanzoai/cli", ID: 9, Token: "reg",
		URL: "https://git.hanzo.ai", Labels: []string{"linux-amd64"}})
	if err != nil {
		t.Fatal(err)
	}
	job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := podSpec(job.Object)
	for _, key := range []string{"initContainers", "containers"} {
		cs, _, _ := unstructured.NestedSlice(spec, key)
		for _, c := range cs {
			m := c.(map[string]any)
			if m["workingDir"] != runnerState {
				t.Errorf("%s %v runs in %v, want %s", key, m["name"], m["workingDir"], runnerState)
			}
			l, _, _ := unstructured.NestedMap(m, "resources", "limits")
			r, _, _ := unstructured.NestedMap(m, "resources", "requests")
			lim, req := read(l, 0), read(r, 0)
			if lim.cpu > 4*req.cpu || lim.mem > 2*req.mem {
				t.Errorf("%s %v: limits %+v over requests %+v past the ratio of 4 CPU, 2 memory", key, m["name"], lim, req)
			}
		}
	}
}

// note records that org has a runner waiting at at for room on any node.
func (d *demand) note(org string, at time.Time) { d.wait(org, "", at) }

// orgs is every org with a runner waiting at now, on any architecture.
func (d *demand) orgs(now time.Time) map[string]bool {
	out := map[string]bool{}
	for w := range d.waiting(now) {
		out[w.org] = true
	}
	return out
}

// A wait ages only while the cluster has room: each full pass stands for a
// queueInterval in which it does not age, and none restarts it. A wait ends when
// its org is served, or once it is demandWindow old, and the mark it was heard
// from is not heard again; a later mark is. A serve heard from another clock
// ends marks up to skew past it, and the same serve heard again ends nothing
// seen since.
func TestAWaitAgesOnlyWhileTheClusterHasRoom(t *testing.T) {
	var d demand
	t0 := time.Unix(1_000_000, 0)
	d.wait("lux", "", t0)
	d.stall(t0.Add(time.Minute))
	d.stall(t0.Add(time.Minute + queueInterval)) // one full minute, two passes
	if !d.waiting(t0.Add(demandWindow))[waiter{"lux", ""}] {
		t.Fatalf("lux lapsed %v after it was seen, %v of it full", demandWindow, 2*queueInterval)
	}
	if d.waiting(t0.Add(demandWindow + 2*queueInterval))[waiter{"lux", ""}] {
		t.Fatalf("lux waits after %v of room", demandWindow)
	}
	d.hear("lux", "", t0)
	if d.waiting(t0.Add(demandWindow + 2*queueInterval))[waiter{"lux", ""}] {
		t.Fatal("the mark of a wait that lapsed was heard again")
	}

	acme := waiter{"acme", "amd64"}
	d.wait("acme", "amd64", t0)
	d.end(acme, t0.Add(time.Second), 0)
	d.hear("acme", "amd64", t0)
	if d.waiting(t0.Add(2 * time.Second))[acme] {
		t.Fatal("acme waits after its runner was admitted")
	}
	d.hear("acme", "amd64", t0.Add(3*time.Second))
	if !d.waiting(t0.Add(4 * time.Second))[acme] {
		t.Fatal("acme refused again after it was served does not wait")
	}

	zoo, skew := waiter{"zoo", "amd64"}, 5*time.Second
	d.hear("zoo", "amd64", t0.Add(3*time.Second)) // marked before the serve by a clock 3 s ahead
	d.end(zoo, t0.Add(time.Second), skew)
	d.hear("zoo", "amd64", t0.Add(4*time.Second))
	if d.waiting(t0.Add(2 * time.Second))[zoo] {
		t.Fatal("zoo waits after its runner was admitted: a mark within skew of the serve was heard")
	}
	d.wait("zoo", "amd64", t0.Add(2*time.Second)) // refused here after the serve
	d.end(zoo, t0.Add(time.Second), skew)         // the serve, heard back from the KV
	if !d.waiting(t0.Add(3 * time.Second))[zoo] {
		t.Fatal("zoo refused after it was served does not wait once the serve is heard again")
	}
}

// A served wait is served for every process: the next queue lease holder, a
// restart or a roll, does not hear it again from the mark it left in the KV.
func TestAServedWaitIsNotHeardByTheNextHolder(t *testing.T) {
	one := liveService(t)
	m := coord.NewMemory()
	two := &cloud.Service[state]{Log: one.Log, Brand: one.Brand, State: state{k8s: one.State.k8s, store: one.State.store}}
	one.Coord, two.Coord = m.Pod("cloud-0"), m.Pod("cloud-1")
	ctx := context.Background()
	t.Cleanup(func() { one.Coord.Close(ctx); two.Coord.Close(ctx) })
	for i, l := range []string{"linux-arm64", "linux-arm64", "linux-amd64"} {
		if _, err := launch(one, ctx, cloud.JobEvent{Org: "hanzo", Provider: "github", Repo: "hanzoai/gui", ID: int64(100 + i),
			Labels: []string{l}, Token: "jit"}); err != nil {
			t.Fatalf("hanzo runner %d: %v", i, err)
		}
	}
	waits(one, ctx, "lux", "")       // lux refused once
	serves(one, ctx, "lux", "amd64") // and admitted, as launch records it
	heard(one, ctx)
	if one.State.demand.orgs(time.Now())["lux"] {
		t.Fatal("the process that served lux still has it waiting")
	}
	_, err := launch(two, ctx, cloud.JobEvent{Org: "hanzo", Provider: "github", Repo: "hanzoai/gui", ID: 199, Labels: []string{"linux-amd64"}, Token: "jit"})
	if err != nil {
		t.Fatalf("lux, served with nothing queued, still waits on the next holder %v; hanzo refused: %v", two.State.demand.orgs(time.Now()), err)
	}
	serves(one, ctx, "zoo", "amd64")
	waits(one, ctx, "zoo", "amd64") // refused again before the next pass
	heard(one, ctx)
	if !one.State.demand.waiting(time.Now())[waiter{"zoo", "amd64"}] {
		t.Fatal("zoo refused after it was served does not wait once its serve is heard back")
	}
}

// An org holding no runner is never refused by its share. A runner whose own
// limit is more than half the memory the nodes have for microVMs (evo down)
// would otherwise wait on every other org, and two such orgs on each other,
// while dgx idles.
func TestAnOrgHoldingNoRunnerIsNotRefusedByItsShare(t *testing.T) {
	evoDown := testNode("evo", "amd64", "29", "98Gi", nil)
	_ = unstructured.SetNestedSlice(evoDown.Object, []any{map[string]any{"type": "Ready", "status": "False"}}, "status", "conditions")
	t.Setenv(runnerRuntimeEnv, "")
	s := clusterService(t, nil, testNode("dgx", "arm64", "20", "117.7Gi", nil), evoDown, liveQuota(), liveLimits(), kataClass())
	ctx := context.Background()
	for _, org := range []string{"acme", "hog"} {
		work := workload("github", org+"/big", []string{"linux-arm64"})
		for i := range 20 {
			mem := gi
			if i == 0 {
				mem = 48 * gi // 60Gi with headroom, held to the LimitRange's 56Gi: past half of what dgx holds for microVMs
			}
			if err := s.State.store.recordRun(ctx, record{org: org, workload: work, arch: "arm64", pod: fmt.Sprint(work, i),
				cpu: 1000, cpuPeak: 2000, mem: mem, samples: 40}, recent(i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.State.demand.wait("acme", "arm64", time.Now())
	_, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "hog", Repo: "hog/big", Token: "jit", Labels: []string{"linux-arm64"}, ID: 1})
	if err != nil {
		t.Fatalf("hog's first runner with acme waiting, on an idle dgx: %v", err)
	}
	_, err = launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "hog", Repo: "hog/big", Token: "jit", Labels: []string{"linux-arm64"}, ID: 2})
	if !errors.Is(err, errTooManyRunners) {
		t.Fatalf("hog's second heavy runner with acme waiting: %v, want a refusal", err)
	}
}

// An org whose runner is admitted no longer waits there, and the KV marks it
// served for every process.
func TestAnAdmittedRunnerServesItsOrgsWait(t *testing.T) {
	s := liveService(t)
	s.Coord = coord.NewMemory().Pod("cloud-0")
	ctx := context.Background()
	t.Cleanup(func() { s.Coord.Close(ctx) })
	s.State.demand.wait("acme", "", time.Now())
	s.State.demand.wait("acme", "amd64", time.Now())
	s.State.demand.wait("acme", "arm64", time.Now())
	if _, err := launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "acme", Repo: "acme/web", Token: "jit", Labels: []string{"linux-amd64"}, ID: 1}); err != nil {
		t.Fatalf("acme's runner: %v", err)
	}
	got := s.State.demand.waiting(time.Now())
	if got[waiter{"acme", ""}] || got[waiter{"acme", "amd64"}] || !got[waiter{"acme", "arm64"}] {
		t.Fatalf("after acme's amd64 runner was admitted: %v, want acme waiting on arm64 alone", got)
	}
	if served := s.Coord.Marked(ctx, servedMarks, 2*demandWindow); len(served) != 2 || served["amd64/acme"].IsZero() || served["/acme"].IsZero() {
		t.Fatalf("served marks %v, want amd64/acme and /acme", served)
	}
}

// ending is a shared KV that answers nothing to a caller whose context ended,
// as the driver does.
type ending struct{ coord.Backend }

func (e ending) Join(ctx context.Context, set string, r coord.Record, ttl time.Duration, force bool) (*coord.Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return e.Backend.Join(ctx, set, r, ttl, force)
}

func endingPod(b coord.Backend, id string) *coord.Coord {
	return coord.OnBackend(ending{b}, coord.Config{Deployment: "memory", Self: coord.Member{ID: id, Addr: id + ":8443"}, Instance: id})
}

// A serve is marked in the KV even when the admission's context has ended: the
// lease ending between the Job and the mark is when the next holder reads it.
func TestAServeMarkedAsTheLeaseEndsIsSeenByTheNextHolder(t *testing.T) {
	one := liveService(t)
	m := coord.NewMemory()
	two := &cloud.Service[state]{Log: one.Log, Brand: one.Brand, State: state{k8s: one.State.k8s, store: one.State.store}}
	one.Coord, two.Coord = endingPod(m.Backend(), "cloud-0"), endingPod(m.Backend(), "cloud-1")
	ctx := context.Background()
	t.Cleanup(func() { one.Coord.Close(ctx); two.Coord.Close(ctx) })
	for i, l := range []string{"linux-arm64", "linux-arm64", "linux-amd64"} {
		if _, err := launch(one, ctx, cloud.JobEvent{Org: "hanzo", Provider: "github", Repo: "hanzoai/gui", ID: int64(100 + i),
			Labels: []string{l}, Token: "jit"}); err != nil {
			t.Fatalf("hanzo runner %d: %v", i, err)
		}
	}
	waits(one, ctx, "lux", "")
	lost, cancel := context.WithCancel(ctx)
	cancel()
	serves(one, lost, "lux", "amd64")
	if served := two.Coord.Marked(ctx, servedMarks, 2*demandWindow); served["amd64/lux"].IsZero() || served["/lux"].IsZero() {
		t.Fatalf("the serve did not reach the KV: %v", served)
	}
	if _, err := launch(two, ctx, cloud.JobEvent{Org: "hanzo", Provider: "github", Repo: "hanzoai/gui", ID: 199, Labels: []string{"linux-amd64"}, Token: "jit"}); err != nil {
		t.Fatalf("lux, served as the lease moved, still waits on the next holder %v; hanzo refused: %v", two.State.demand.orgs(time.Now()), err)
	}
}

// A provider's wait outlives a full cluster on the next lease holder. The
// holder stops its age while the cluster is full (stall), but the KV mark it
// heard lapses by the clock; each full pass marks it again (renew), so a lease
// that moves after a quarter hour full still finds GitHub waiting, and the
// forge stays at its half.
func TestARivalOutlivesAFullClusterOnTheNextHolder(t *testing.T) {
	one := quotaService(t, runnerQuota(map[string]any{"pods": "0"}))
	m := coord.NewMemory()
	two := &cloud.Service[state]{Log: one.Log, Brand: one.Brand, State: state{k8s: one.State.k8s, store: one.State.store}}
	one.Coord, two.Coord = m.Pod("cloud-0"), m.Pod("cloud-1")
	ctx := context.Background()
	t.Cleanup(func() { one.Coord.Close(ctx); two.Coord.Close(ctx) })
	now := time.Now()
	seen := now.Add(-15 * time.Minute) // refused, then full since: its mark lapsed
	one.State.rivals.wait("github", "amd64", seen)
	for at := seen; at.Before(now); at = at.Add(queueInterval) {
		one.State.rivals.stall(at)
	}
	if !one.State.rivals.waiting(now)[waiter{"github", "amd64"}] {
		t.Fatal("a wait the cluster was full for has aged out")
	}
	heard(two, ctx)
	if len(two.State.rivals.waiting(now)) != 0 {
		t.Fatal("the next holder heard a wait no full pass marked")
	}
	drain(one, ctx, false) // a full pass
	heard(two, ctx)
	if !two.State.rivals.waiting(time.Now())[waiter{"github", "amd64"}] {
		t.Fatalf("after a full pass the next holder has rivals %v, want GitHub waiting on amd64", two.State.rivals.waiting(time.Now()))
	}
}

// A provider waits only when its runner is refused for room: a replica without
// the queue's lease refuses for no room, and marks nothing. Its runner admitted
// ends no wait and marks one again on any architecture: the provider may have
// other jobs waiting, and while the runner runs it holds the quota itself.
func TestARivalWaitsOnlyForRoomAndEndsOnlyByAge(t *testing.T) {
	one := liveService(t)
	pods := coordtest.Replicas(t, 2)
	two := &cloud.Service[state]{Log: one.Log, Brand: one.Brand, State: state{k8s: one.State.k8s, store: one.State.store}}
	one.Coord, two.Coord = pods("cloud-0"), pods("cloud-1")
	ctx := context.Background()
	for _, s := range []*cloud.Service[state]{one, two} {
		s.State.rivals.wait("github", "amd64", time.Now())
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, s := range []*cloud.Service[state]{one, two} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = launch(s, ctx, cloud.JobEvent{Provider: "github", Org: "hanzo",
				Repo: "hanzoai/gui", ID: int64(700 + i), Token: "jit", Labels: []string{"linux-amd64"}})
		}()
	}
	wg.Wait()
	if errors.Is(errs[0], errElsewhere) == errors.Is(errs[1], errElsewhere) {
		t.Fatalf("two replicas' launches: %v; want one refused for the lease", errs)
	}
	if marked := one.Coord.Marked(ctx, rivalMarks, demandWindow); len(marked) != 1 || marked["/github"].IsZero() {
		t.Fatalf("rival marks %v (%v), want GitHub's admission alone, on any architecture: the launch refused for the lease marks none", marked, errs)
	}
	for _, s := range []*cloud.Service[state]{one, two} {
		heard(s, ctx)
		if !s.State.rivals.waiting(time.Now())[waiter{"github", "amd64"}] {
			t.Fatalf("GitHub's amd64 runner admitted ended GitHub's wait on amd64: %v", s.State.rivals.waiting(time.Now()))
		}
	}
}

// A pass whose forge runners take the room before GitHub's queue is asked
// offered GitHub's waits none: they keep their age and are marked again in the
// KV for the next lease holder, as a full pass's are.
func TestAForgeThatTakesTheRoomKeepsGitHubWaiting(t *testing.T) {
	t.Setenv("GITHUB_APP_ID", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "")
	s := quotaService(t, runnerQuota(map[string]any{"pods": "1"}))
	s.Coord = coord.NewMemory().Pod("cloud-0")
	ctx := context.Background()
	t.Cleanup(func() { s.Coord.Close(ctx) })
	fc := queueForge(t, [][3]string{{"hanzoai", "cli", "linux-amd64"}})
	dial := forgeDial
	forgeDial = func(context.Context) (*forge.Client, error) { return fc, nil }
	t.Cleanup(func() { forgeDial = dial })
	s.State.rivals.wait("github", "arm64", time.Now()) // heard from no KV: GitHub waits for dgx
	drain(s, ctx, false)
	if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, "runner-factory-cli-10", metav1.GetOptions{}); err != nil {
		t.Fatalf("the forge's amd64 job, the one pod the quota holds, got no runner: %v", err)
	}
	if marked := s.Coord.Marked(ctx, rivalMarks, demandWindow); marked["arm64/github"].IsZero() {
		t.Fatalf("after the forge took the room GitHub's wait is not marked for the next holder: %v", marked)
	}
}
