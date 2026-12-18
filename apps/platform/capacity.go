package platform

// capacity.go — how big a runner is and which node takes it.
//
// Nothing here names a class of machine. The nodes say what they have
// (allocatable CPU, memory and disk, arch, accelerator, taints, pressure);
// metrics.k8s.io says what they use now, when the cluster serves it; the
// namespace's LimitRange and ResourceQuota say what one runner, and all of them,
// may take — declared once, in universe's infra/k8s/priority/runner-quota.yaml,
// the single source of every runner ceiling; and three platform switches say how
// much of each node stays with serving workloads and how a workload's history
// becomes its next size.
//
// A launch reads all of it (readCluster), sizes the runner for each node that can
// take it from what its workload used before (size), and pins it to the node with
// the most room left after it (place). A runner that fits nowhere now is refused
// with errTooManyRunners, and the queue loop starts it once room frees; a runner
// no node of this cluster can ever take is refused with errNoNode.
//
// The microVM boots at its container's memory limit and holds what its guest
// touches until it exits, so a runner's memory request is its limit: the
// scheduler, the quota and placement each charge the pod's whole memory.max —
// the limit and the runtime's overhead — and no node is promised memory a
// microVM already holds. The limit is sized from the workload's history, never
// below the largest peak the workload is known to have reached, and the runners
// pinned to one node may not hold more memory than the node has room for.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/client"
	flagsplane "hanzo.ai/cloud/client/flag"
	"hanzo.ai/cloud/internal/cluster"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// mi and gi are a mebibyte and a gibibyte.
	mi = int64(1 << 20)
	gi = int64(1 << 30)
	// baselineCPU is the CPU a workload with no history asks, measured across 123
	// samples of 27 runners: p50 1.12 and p90 1.87 cores. At 1 CPU the scheduler
	// packed more runners onto a node than it had cores and every one of them ran
	// starved.
	baselineCPU = 1500 // millicores
	// baselineCPULimit is what a workload with no history may burst to, and the
	// least any runner may: six cores, all of which cloud's gate uses.
	baselineCPULimit = 6000
	// baselineMem is the memory of a workload with no history, request and limit:
	// the heaviest runner measured, cloud's gate, whose container held 12144Mi
	// after 2h20m, with the 25% headroom history adds (15180Mi), rounded up. A
	// workload nothing is known of is sized as the heaviest one is, so its first
	// run is not killed for memory.
	baselineMem = 16 << 30
	// floorMem is the least memory a workload with history takes, however light
	// its runs: every other runner measured held at most 5.5Gi of host memory
	// for its whole sandbox (guest, hypervisor and file cache; 2.3Gi in its
	// container), 6.9Gi with headroom, rounded up. A workload's history is keyed
	// by labels and mixes heavy jobs with light ones, and the sampler can miss a
	// short spike, so a size from light runs alone would kill a heavier job of
	// the same labels.
	floorMem = 8 << 30
	// floorCPU is the least CPU a runner with history asks, so a workload that
	// idled once is not placed with nothing.
	floorCPU = 250
	// historyAge is how long a finished run sizes its workload. A peak older than
	// a week, one recorded at a limit the kernel killed it at too, stops
	// governing: a workload no node could size above its peak (errOutgrown) is
	// run again, from what its newer runs say or from the baseline.
	historyAge = 7 * 24 * time.Hour
	// runnerDisk is every runner's disk request and runnerDiskLimit its ceiling.
	// A runner with no ephemeral-storage request is best-effort for disk: the
	// scheduler places it on a node that is already full and the kubelet evicts it
	// first, mid-run, with a log that simply stops. The request is what an ordinary
	// job writes; the limit is above the heaviest gate (cloud's writes ~29G) and
	// stops a runaway from evicting its neighbours. Disk is not in the metrics API,
	// so it is not learned.
	runnerDisk      = 10 << 30
	runnerDiskLimit = 80 << 30
	// gpuLabel names a node's accelerator vendor (nvidia, amd). A node without it
	// is read from its allocatable device-plugin resources instead.
	gpuLabel = "hanzo.ai/gpu"
	// accelWeight is what a node's score gains for carrying the accelerator a job
	// asks for, and loses for carrying one a job does not ask for: GPU jobs go to
	// GPU nodes and other jobs keep off them while another node has comparable
	// room. It is a preference, not a requirement — the microVM is not handed the
	// device, so a GPU job runs on any node of its architecture.
	accelWeight = 0.1
	// unbounded is a ceiling nothing declared.
	unbounded = math.MaxInt64
	// strandGrace is how long a runner's pod may wait unbound for the node it is
	// pinned to before the queue loop deletes it to place it again: past a node's
	// brief NotReady and a deploy runner's preemption, short of holding the quota
	// for the Job's three-hour deadline.
	strandGrace = 5 * time.Minute
)

// errNoNode is a job no node of this cluster can run: no node carries its
// architecture and the microVM runtime together. It is a deferral as
// errTooManyRunners is — the job stays queued, holding its lane, and starts if
// such a node joins — so a provider does not deliver it again and again.
var errNoNode = fmt.Errorf("runner: no node in this cluster can run the job: %w", cloud.ErrRunnerCapacity)

// errOutgrown is a job whose workload peaked at or above the most memory any
// node of its architecture gives one runner — its room less what its other pods
// hold, the LimitRange's max, a quota's half — so no runner finishing would
// admit it. The job stays queued, and holds no lane: the jobs behind it are
// admitted on their own sizes. Its peak governs until it ages out of the
// history (historyAge).
var errOutgrown = fmt.Errorf("runner: no node can size the job's runner above its largest peak: %w", cloud.ErrRunnerCapacity)

// Each refusal for room is errTooManyRunners, and says what held it back, which
// decides what else waits with it (queued) and where its org waits (waitsOn):
var (
	// errLane is room only the nodes of the job's architecture can give: each
	// refused it for its own room or condition, and no quota did.
	errLane = fmt.Errorf("%w", errTooManyRunners)
	// errShare is a share — an org's, or the deploy runners' — with no room left,
	// where the cluster may still have room for another org's runner.
	errShare = fmt.Errorf("%w", errTooManyRunners)
	// errElsewhere is this process not holding the queue lease: another admits.
	errElsewhere = fmt.Errorf("%w", errTooManyRunners)
)

// amount is one quantity of each resource a runner is placed by: CPU in
// millicores, memory and disk in bytes.
type amount struct{ cpu, mem, disk int64 }

// boundless is the amount no ceiling declared.
var boundless = amount{unbounded, unbounded, unbounded}

func (a amount) add(b amount) amount { return amount{a.cpu + b.cpu, a.mem + b.mem, a.disk + b.disk} }
func (a amount) sub(b amount) amount { return amount{a.cpu - b.cpu, a.mem - b.mem, a.disk - b.disk} }
func (a amount) min(b amount) amount {
	return amount{min(a.cpu, b.cpu), min(a.mem, b.mem), min(a.disk, b.disk)}
}
func (a amount) max(b amount) amount {
	return amount{max(a.cpu, b.cpu), max(a.mem, b.mem), max(a.disk, b.disk)}
}

// within reports whether every resource of a is at most b's.
func (a amount) within(b amount) bool { return a.cpu <= b.cpu && a.mem <= b.mem && a.disk <= b.disk }

// percent is a × p / 100, for a finite amount.
func (a amount) percent(p int64) amount {
	return amount{a.cpu * p / 100, a.mem * p / 100, a.disk * p / 100}
}

// over names the first resource of a above b's, or "".
func (a amount) over(b amount) string {
	switch {
	case a.cpu > b.cpu:
		return "cpu"
	case a.mem > b.mem:
		return "memory"
	case a.disk > b.disk:
		return "ephemeral-storage"
	}
	return ""
}

// list renders a as a ResourceList, which is also how a decision is logged.
func (a amount) list() map[string]any {
	return map[string]any{"cpu": milli(a.cpu), "memory": binary(a.mem), "ephemeral-storage": binary(a.disk)}
}

func milli(v int64) string  { return resource.NewMilliQuantity(v, resource.DecimalSI).String() }
func binary(v int64) string { return resource.NewQuantity(v, resource.BinarySI).String() }

// quantity reads one entry of a ResourceList, in thousandths when milli is set; an
// entry it does not hold, or cannot parse, reads as missing.
func quantity(list map[string]any, key string, milli bool, missing int64) int64 {
	v, ok := list[key]
	if !ok || v == nil {
		return missing
	}
	q, err := resource.ParseQuantity(fmt.Sprint(v))
	if err != nil {
		return missing
	}
	if milli {
		return q.MilliValue()
	}
	return q.Value()
}

// read reads a ResourceList — requests, limits, allocatable, usage — into an
// amount; a resource it does not name reads as missing. prefix reads a quota's
// spelling of the same list (requests., limits.).
func read(list map[string]any, missing int64, prefix ...string) amount {
	p := strings.Join(prefix, "")
	return amount{
		quantity(list, p+"cpu", true, missing),
		quantity(list, p+"memory", false, missing),
		quantity(list, p+"ephemeral-storage", false, missing),
	}
}

// need is what a job's labels ask of a node: an architecture, "" for either, and
// an accelerator, "" for none, "gpu" for any, or a vendor.
type need struct{ arch, accel string }

func (nd need) String() string {
	return fmt.Sprintf("arch %q accelerator %q", cmp.Or(nd.arch, "any"), cmp.Or(nd.accel, "none"))
}

// accepts reports whether n is a machine of the job's architecture. Whether it
// has room now is another question (placement.blocked, placement.fits).
func (nd need) accepts(n node) bool {
	return nd.arch == "" || n.labels["kubernetes.io/arch"] == nd.arch
}

// suits reports whether n carries the accelerator the job asks for, which
// placement prefers (placement.score).
func (nd need) suits(n node) bool {
	switch nd.accel {
	case "":
		return false
	case "gpu":
		return n.accel != ""
	default:
		return n.accel == nd.accel
	}
}

// runnerAccel is the accelerator a job's labels ask for, read as the
// architecture is, a part between hyphens in any case: cuda asks for an NVIDIA
// node, rocm for an AMD one, gpu for either. A label that is only cuda or rocm
// never reaches here — cloud.Podless hands it to a host — so the part rides a
// Linux label: cuda-linux-arm64, rocm-linux-amd64, gpu-linux-amd64. The runner
// prefers such a node; its microVM is not handed the device, so it runs on any
// node of its architecture when none has one.
func runnerAccel(labels []string) string {
	accel := ""
	for _, l := range labels {
		for part := range strings.SplitSeq(strings.ToLower(l), "-") {
			switch part {
			case "cuda":
				return "nvidia"
			case "rocm":
				return "amd"
			case "gpu":
				accel = "gpu"
			}
		}
	}
	return accel
}

// runnerLane is what one refusal holds back for the rest of a queue pass: the
// jobs that need the same kind of node.
func runnerLane(nd need) string { return nd.arch + "/" + nd.accel }

// taint is a node's taint, and toleration a pod's toleration of one, as the API
// spells them.
type taint struct{ key, value, effect string }
type toleration struct{ key, op, value, effect string }

func (t toleration) tolerates(n taint) bool {
	if t.effect != "" && t.effect != n.effect {
		return false
	}
	if t.key == "" {
		return t.op == "Exists"
	}
	return t.key == n.key && (t.op == "Exists" || t.value == n.value)
}

func (t toleration) render() map[string]any {
	m := map[string]any{"key": t.key, "operator": cmp.Or(t.op, "Equal"), "effect": t.effect}
	if t.value != "" {
		m["value"] = t.value
	}
	return m
}

func readTolerations(list []any) []toleration {
	var out []toleration
	for _, v := range list {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		s := func(k string) string { x, _ := m[k].(string); return x }
		out = append(out, toleration{key: s("key"), op: cmp.Or(s("operator"), "Equal"), value: s("value"), effect: s("effect")})
	}
	return out
}

// runnerTolerations are the taints a runner tolerates: hanzo.ai/no-ci, which it
// yields to customer work on through its priority class, and nothing else. A
// GPU node's taint keeps off what does not use the device, and the microVM is
// not handed it, so no runner tolerates one.
func runnerTolerations() []toleration {
	return []toleration{{key: "hanzo.ai/no-ci", op: "Exists", effect: "NoSchedule"}}
}

// node is one machine as placement reads it.
type node struct {
	name   string
	labels map[string]string
	accel  string // its accelerator's vendor; "" when it has none
	taints []taint
	alloc  amount // allocatable
	held   amount // requested by the pods bound to it, and by runners pinned to it and not yet bound
	used   amount // what metrics.k8s.io says it uses now; zero when the API is absent
	down   string // why it takes no pod now: not Ready, or a pressure condition; "" when it does
	limits int64  // the memory every microVM on it, or runner pinned to it, boots with: limits and overhead
	other  int64  // the memory of every pod on it that is not a microVM: requested, or used when metrics say more
}

func readNode(obj *unstructured.Unstructured) node {
	n := node{name: obj.GetName(), labels: obj.GetLabels()}
	if n.labels == nil {
		n.labels = map[string]string{}
	}
	alloc, _, _ := unstructured.NestedMap(obj.Object, "status", "allocatable")
	n.alloc = read(alloc, 0)
	n.accel = strings.ToLower(n.labels[gpuLabel])
	if n.accel == "" {
		switch {
		case quantity(alloc, "nvidia.com/gpu", false, 0) > 0:
			n.accel = "nvidia"
		case quantity(alloc, "amd.com/gpu", false, 0) > 0:
			n.accel = "amd"
		}
	}
	taints, _, _ := unstructured.NestedSlice(obj.Object, "spec", "taints")
	for _, v := range taints {
		if m, ok := v.(map[string]any); ok {
			key, _ := m["key"].(string)
			value, _ := m["value"].(string)
			effect, _ := m["effect"].(string)
			n.taints = append(n.taints, taint{key, value, effect})
		}
	}
	n.down = "not Ready"
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	pressure := ""
	for _, v := range conds {
		m, _ := v.(map[string]any)
		t, _ := m["type"].(string)
		st, _ := m["status"].(string)
		switch {
		case t == "Ready" && st == "True":
			n.down = ""
		case (t == "MemoryPressure" || t == "DiskPressure" || t == "PIDPressure") && st == "True":
			pressure = t
		}
	}
	if n.down == "" {
		n.down = pressure
	}
	if u, _, _ := unstructured.NestedBool(obj.Object, "spec", "unschedulable"); u {
		n.down = "cordoned"
	}
	return n
}

// podRequest is what the scheduler holds on a node for a pod: its containers'
// requests (restartable init containers among them), or its largest ordinary
// init container's if that is more, plus the runtime's overhead.
func podRequest(spec map[string]any) amount {
	requests := func(c any) amount {
		m, _ := c.(map[string]any)
		r, _, _ := unstructured.NestedMap(m, "resources", "requests")
		return read(r, 0)
	}
	var sum, init amount
	containers, _, _ := unstructured.NestedSlice(spec, "containers")
	for _, c := range containers {
		sum = sum.add(requests(c))
	}
	inits, _, _ := unstructured.NestedSlice(spec, "initContainers")
	for _, c := range inits {
		if m, _ := c.(map[string]any); m["restartPolicy"] == "Always" {
			sum = sum.add(requests(c))
		} else {
			init = init.max(requests(c))
		}
	}
	overhead, _, _ := unstructured.NestedMap(spec, "overhead")
	return sum.max(init).add(read(overhead, 0))
}

// bounds is what the namespace's LimitRanges hold one runner to: the tightest of
// each, unbounded where none declares a ceiling or a ratio, zero where none
// declares a floor. A runner pod has one container, so a Pod LimitRange binds
// it as a Container one does, except that its max also counts the runtime's
// overhead (pod).
type bounds struct {
	min, max amount
	pod      amount // a Pod LimitRange's max, which the overhead counts against
	ratio    amount // maxLimitRequestRatio, in thousandths
}

func readBounds(items []unstructured.Unstructured) bounds {
	b := bounds{max: boundless, pod: boundless, ratio: boundless}
	for i := range items {
		limits, _, _ := unstructured.NestedSlice(items[i].Object, "spec", "limits")
		for _, v := range limits {
			m, _ := v.(map[string]any)
			if t := m["type"]; t != "Container" && t != "Pod" {
				continue
			}
			lo, _ := m["min"].(map[string]any)
			hi, _ := m["max"].(map[string]any)
			ratio, _ := m["maxLimitRequestRatio"].(map[string]any)
			b.min = b.min.max(read(lo, 0))
			if m["type"] == "Pod" {
				b.pod = b.pod.min(read(hi, unbounded))
			} else {
				b.max = b.max.min(read(hi, unbounded))
			}
			r := read(ratio, unbounded)
			// A ratio reads as thousandths for every resource, not CPU alone.
			for _, p := range []*int64{&r.mem, &r.disk} {
				if *p != unbounded {
					*p *= 1000
				}
			}
			b.ratio = b.ratio.min(r)
		}
	}
	return b
}

// capped is the most a limit may be for req under the ratio.
func (b bounds) capped(req amount) amount {
	c := boundless
	for _, p := range []struct {
		ratio, req int64
		out        *int64
	}{
		{b.ratio.cpu, req.cpu, &c.cpu}, {b.ratio.mem, req.mem, &c.mem}, {b.ratio.disk, req.disk, &c.disk},
	} {
		if p.ratio != unbounded && p.req <= unbounded/max(p.ratio, 1) {
			*p.out = p.req * p.ratio / 1000
		}
	}
	return c
}

// least is the request a limit of lim needs under the maxLimitRequestRatio: the
// limit over the ratio, rounded up; zero where no ratio is declared.
func (b bounds) least(lim amount) amount {
	var out amount
	for _, p := range []struct {
		ratio, lim int64
		out        *int64
	}{
		{b.ratio.cpu, lim.cpu, &out.cpu}, {b.ratio.mem, lim.mem, &out.mem}, {b.ratio.disk, lim.disk, &out.disk},
	} {
		if p.ratio != unbounded && p.ratio > 0 && p.lim <= unbounded/1000 {
			*p.out = (p.lim*1000 + p.ratio - 1) / p.ratio
		}
	}
	return out
}

// charge is what a runner pod counts against a ResourceQuota: one pod, its
// requests and its limits, the runtime's overhead in both.
type charge struct {
	pods     int64
	req, lim amount
}

func (c charge) add(d charge) charge {
	return charge{c.pods + d.pods, c.req.add(d.req), c.lim.add(d.lim)}
}

// quota is one ResourceQuota as a runner meets it: the scopes that decide
// whether it counts the runner, what it allows, and what is charged to it
// already — its own status, and the runner Jobs whose pods do not exist yet.
type quota struct {
	name   string
	scopes []scope
	hard   charge // unbounded where it declares nothing
	used   charge
}

// scope is one term of a quota's scope: a scope name and, in a scopeSelector, an
// operator and values.
type scope struct {
	name, op string
	values   []string
}

// holds reports whether a runner pod of this priority class is in the scope. A
// runner pod has requests (NotBestEffort) and no deadline of its own: the
// deadline is the Job's activeDeadlineSeconds, not the pod's, so the pod is
// NotTerminating. It has no cross-namespace affinity.
func (s scope) holds(priority string) bool {
	if s.name == "PriorityClass" {
		switch s.op {
		case "In":
			return slices.Contains(s.values, priority)
		case "NotIn":
			return !slices.Contains(s.values, priority)
		case "DoesNotExist":
			return priority == ""
		default: // Exists, and the bare scope
			return priority != ""
		}
	}
	is := s.name == "NotTerminating" || s.name == "NotBestEffort"
	if s.op == "DoesNotExist" {
		return !is
	}
	return is
}

// covers reports whether the quota's scope holds a runner pod of this priority
// class, which is what the apiserver charges it for.
func (q quota) covers(priority string) bool {
	for _, s := range q.scopes {
		if !s.holds(priority) {
			return false
		}
	}
	return true
}

// counts reports whether a runner of this priority class is held to the quota:
// its scope holds it, or it is a deploy runner and the scope holds every other
// runner. A deploy runner outranks the others and is bounded with them, whether
// or not the scope names its class.
func (q quota) counts(priority string) bool {
	return q.covers(priority) || priority == deployPriorityClass && q.covers(runnerPriorityClass)
}

// bounds reports whether the quota limits anything a runner pod is charged:
// pods, requests or limits. One of services and configmaps alone holds no runner.
func (q quota) bounds() bool {
	return q.hard.pods != unbounded || q.hard.req != boundless || q.hard.lim != boundless
}

// overflows names what c would take the quota past, or "".
func (q quota) overflows(c charge) string {
	if c.pods > q.hard.pods-q.used.pods {
		return "pods"
	}
	if r := c.req.over(q.hard.req.sub(q.used.req)); r != "" {
		return "requests." + r
	}
	if r := c.lim.over(q.hard.lim.sub(q.used.lim)); r != "" {
		return "limits." + r
	}
	return ""
}

// half names what c, a runner being admitted to a group of runners the quota
// counts that holds held already, takes the group past half of the quota: its
// pods, or its CPU or memory requests or limits; or "". A group holding no
// runner is never refused: its first runner, whatever its size, is the quota's
// to refuse (overflows), and a half that refused it would hold the group back
// for good.
func (q quota) half(held, c charge) string {
	if held.pods == 0 {
		return ""
	}
	held = held.add(c)
	for _, c := range []struct {
		name       string
		held, hard int64
	}{
		{"pods", held.pods, q.hard.pods},
		{"requests.cpu", held.req.cpu, q.hard.req.cpu}, {"requests.memory", held.req.mem, q.hard.req.mem},
		{"limits.cpu", held.lim.cpu, q.hard.lim.cpu}, {"limits.memory", held.lim.mem, q.hard.lim.mem},
	} {
		if c.hard != unbounded && c.held > c.hard-c.hard/2 {
			return c.name
		}
	}
	return ""
}

func readQuota(obj *unstructured.Unstructured) quota {
	q := quota{name: obj.GetName()}
	scopes, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "scopes")
	for _, s := range scopes {
		q.scopes = append(q.scopes, scope{name: s})
	}
	exprs, _, _ := unstructured.NestedSlice(obj.Object, "spec", "scopeSelector", "matchExpressions")
	for _, e := range exprs {
		m, _ := e.(map[string]any)
		name, _ := m["scopeName"].(string)
		op, _ := m["operator"].(string)
		values, _, _ := unstructured.NestedStringSlice(m, "values")
		q.scopes = append(q.scopes, scope{name: name, op: op, values: values})
	}
	// cpu, memory and ephemeral-storage are the older names of the requests.
	// entries, and count/pods of pods: a quota declaring both is held to the
	// lower, and the controller counts one usage under both.
	hard, _, _ := unstructured.NestedMap(obj.Object, "spec", "hard")
	used, _, _ := unstructured.NestedMap(obj.Object, "status", "used")
	q.hard = charge{
		pods: min(quantity(hard, "pods", false, unbounded), quantity(hard, "count/pods", false, unbounded)),
		req:  read(hard, unbounded, "requests.").min(read(hard, unbounded)),
		lim:  read(hard, unbounded, "limits."),
	}
	q.used = charge{
		pods: max(quantity(used, "pods", false, 0), quantity(used, "count/pods", false, 0)),
		req:  read(used, 0, "requests.").max(read(used, 0)),
		lim:  read(used, 0, "limits."),
	}
	return q
}

// runtimeClass is what the microVM runtime class adds to a runner pod: the
// overhead the scheduler and the quota charge on top of its requests, and the
// node selector and tolerations the apiserver merges into it.
type runtimeClass struct {
	name     string
	overhead amount
	selector map[string]string
	tolerate []toleration
}

// runner is one unfinished runner Job in the namespace.
type runner struct {
	name, provider, priority, org string
	uid                           types.UID
	arch                          string    // the architecture its job asked for; "" for either
	node                          string    // the node it is pinned to
	born, bound                   bool      // its pod exists or ran; its pod is or was on a node
	unready                       bool      // its pod cannot read what a container needs (CreateContainerConfigError)
	created                       time.Time // when its Job was made
	started                       time.Time // when its pod was made, or the kubelet took it, whichever is later
	waiting                       time.Time // when its unbound pod was made
	shape                         shape
	tolerate                      []toleration
}

// charge is what the runner counts against a quota, with the runtime's overhead.
func (r runner) charge(overhead amount) charge {
	return charge{pods: 1, req: r.shape.req.add(overhead), lim: r.shape.lim.add(overhead)}
}

func forgeProvider(p string) bool { return p == "forge" || p == "factory" }

// view is what one launch reads of the cluster.
type view struct {
	nodes   []node
	quotas  []quota
	bounds  bounds
	runtime runtimeClass
	runners []runner
	metrics bool            // metrics.k8s.io answered, so nodes carry live usage
	waiting map[waiter]bool // the orgs with a runner waiting for room, by architecture (demand)
	rivals  map[waiter]bool // the providers other than the forge with a runner waiting for room, by architecture (state.rivals)
}

// readCluster reads what placing a runner in ns depends on. A read the cluster
// refuses fails the launch — a runner placed without knowing the quota or the
// nodes could break either — except metrics.k8s.io, an aggregated API a cluster
// may not serve: without it placement goes by requests alone.
func (k *k8sClient) readCluster(ctx context.Context, ns string) (view, error) {
	var v view
	targetRuntime, err := desiredSandboxRuntime(runnerRuntimeEnv)
	if err != nil {
		return v, fmt.Errorf("runtime classes: %w", err)
	}
	// Every RuntimeClass whose handler is a KVM/Kata microVM boots a guest at its
	// pod's limit: the runners' (kvm or kata-clh) and any other, kata-fc too.
	classes, err := k.dyn.Resource(k8s.RuntimeClasses).List(ctx, metav1.ListOptions{})
	if err != nil {
		return v, fmt.Errorf("runtime classes: %w", err)
	}
	var rc *unstructured.Unstructured
	vm := map[string]bool{}
	for i := range classes.Items {
		c := &classes.Items[i]
		handler, _ := c.Object["handler"].(string)
		vm[c.GetName()] = strings.HasPrefix(handler, "kata") || handler == kvmRuntime
		if c.GetName() == targetRuntime {
			rc = c
		}
	}
	if rc == nil {
		return v, fmt.Errorf("runtime class %s: not found", targetRuntime)
	}
	overhead, _, _ := unstructured.NestedMap(rc.Object, "overhead", "podFixed")
	selector, _, _ := unstructured.NestedStringMap(rc.Object, "scheduling", "nodeSelector")
	tolerate, _, _ := unstructured.NestedSlice(rc.Object, "scheduling", "tolerations")
	v.runtime = runtimeClass{name: targetRuntime, overhead: read(overhead, 0), selector: selector, tolerate: readTolerations(tolerate)}

	nodes, err := k.dyn.Resource(k8s.Nodes).List(ctx, metav1.ListOptions{})
	if err != nil {
		return v, fmt.Errorf("nodes: %w", err)
	}
	at := map[string]int{}
	for i := range nodes.Items {
		at[nodes.Items[i].GetName()] = len(v.nodes)
		v.nodes = append(v.nodes, readNode(&nodes.Items[i]))
	}

	// One list of every pod, finished ones too, is both what each node holds and
	// which runner Jobs have a pod, so a runner pod is charged to its node by its
	// own requests or by its Job's pin and never by neither: a pod bound after
	// this list is unbound in both readings.
	pods, err := k.dyn.Resource(k8s.Pods).List(ctx, metav1.ListOptions{})
	if err != nil {
		return v, fmt.Errorf("pods: %w", err)
	}
	vms := map[string]int64{} // the memory.max of every microVM, by node
	type held struct {
		node string
		mem  int64
	}
	others := map[string]held{} // the memory every other pod requests, by namespace/name
	born, bound, unready := map[types.UID]bool{}, map[types.UID]bool{}, map[types.UID]bool{}
	waiting, started := map[types.UID]time.Time{}, map[types.UID]time.Time{}
	for i := range pods.Items {
		p := &pods.Items[i]
		spec, _, _ := unstructured.NestedMap(p.Object, "spec")
		on, _ := spec["nodeName"].(string)
		phase, _, _ := unstructured.NestedString(p.Object, "status", "phase")
		ran := phase == "Succeeded" || phase == "Failed"
		l := p.GetLabels()
		isRunner := p.GetNamespace() == ns && l["hanzo.ai/runner"] != ""
		// Every pod that has not ended holds its requests on its node, a serving
		// workload's as much as a runner's.
		if j, ok := at[on]; ok && !ran {
			req := podRequest(spec)
			v.nodes[j].held = v.nodes[j].held.add(req)
			// A microVM — a runner's, a build's, a sandbox's — boots at its limit and
			// keeps what its guest touches, so it holds its memory.max of the node
			// whatever it uses.
			if class, _ := spec["runtimeClassName"].(string); isRunner || vm[class] {
				v.nodes[j].limits += podLimit(spec).mem
				vms[on] += podLimit(spec).mem
			} else {
				v.nodes[j].other += req.mem
				others[p.GetNamespace()+"/"+p.GetName()] = held{on, req.mem}
			}
		}
		// Which runner Jobs have a pod, finished ones too: a Job whose pod ran and
		// ended, and whose status says so a moment later, had one. A pod's Job is
		// its controller, named by uid: a Job made again under a name whose former
		// pod is still terminating is not mistaken for that pod's.
		uid := types.UID(cmp.Or(l["batch.kubernetes.io/controller-uid"], l["controller-uid"]))
		if !isRunner || uid == "" {
			continue
		}
		born[uid] = true
		bound[uid] = bound[uid] || on != "" || ran
		unready[uid] = unready[uid] || !ran && configWaiting(p.Object)
		start := p.GetCreationTimestamp().Time
		if st, _, _ := unstructured.NestedString(p.Object, "status", "startTime"); st != "" {
			if t, err := time.Parse(time.RFC3339, st); err == nil && t.After(start) {
				start = t
			}
		}
		if start.After(started[uid]) {
			started[uid] = start
		}
		if on == "" && !ran {
			waiting[uid] = p.GetCreationTimestamp().Time
		}
	}

	jobs, err := k.dyn.Resource(jobsGVR).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: "hanzo.ai/managed-by=platform,hanzo.ai/runner"})
	if err != nil {
		return v, fmt.Errorf("runner jobs: %w", err)
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		if jobFinished(j) {
			continue
		}
		r := readRunner(j)
		r.born, r.bound, r.unready, r.waiting, r.started = born[r.uid], bound[r.uid], unready[r.uid], waiting[r.uid], started[r.uid]
		v.runners = append(v.runners, r)
		// A runner pinned to a node holds its room there from the moment it is
		// admitted, so two launches never count the same room twice; once its pod is
		// bound the pod's own requests and limits hold it instead.
		if n, ok := at[r.node]; ok && !r.bound {
			v.nodes[n].held = v.nodes[n].held.add(r.shape.req.add(v.runtime.overhead))
			v.nodes[n].limits += r.shape.lim.mem + v.runtime.overhead.mem
		}
	}

	if metrics, err := k.dyn.Resource(k8s.NodeMetrics).List(ctx, metav1.ListOptions{}); err == nil {
		v.metrics = true
		for i := range metrics.Items {
			usage, _, _ := unstructured.NestedMap(metrics.Items[i].Object, "usage")
			if j, ok := at[metrics.Items[i].GetName()]; ok {
				v.nodes[j].used = read(usage, 0)
			}
		}
		// A pod that is no microVM holds what it requests or what it uses,
		// whichever is more: its pod metrics read its own memory on the host. A
		// microVM's read only its guest's container, not what its sandbox holds, so
		// a microVM is counted at its memory.max (limits). Together the other pods
		// hold no less than the node's use less every microVM's memory.max.
		if pm, err := k.dyn.Resource(k8s.PodMetrics).List(ctx, metav1.ListOptions{}); err == nil {
			for i := range pm.Items {
				o, ok := others[pm.Items[i].GetNamespace()+"/"+pm.Items[i].GetName()]
				if !ok {
					continue
				}
				var use int64
				containers, _, _ := unstructured.NestedSlice(pm.Items[i].Object, "containers")
				for _, c := range containers {
					m, _ := c.(map[string]any)
					u, _, _ := unstructured.NestedMap(m, "usage")
					use += read(u, 0).mem
				}
				v.nodes[at[o.node]].other += max(0, use-o.mem)
			}
		}
		for j := range v.nodes {
			v.nodes[j].other = max(v.nodes[j].other, v.nodes[j].used.mem-vms[v.nodes[j].name])
		}
	}

	quotas, err := k.dyn.Resource(resourceQuotasGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return v, fmt.Errorf("resource quotas: %w", err)
	}
	for i := range quotas.Items {
		q := readQuota(&quotas.Items[i])
		// The quota's status counts the pods its scope holds that exist. A Job whose
		// pod the Job controller has not made yet is charged here, or the next launch
		// would see its room as free; so is a deploy runner the scope does not name,
		// made or not, which the apiserver never charges (quota.counts).
		for _, r := range v.runners {
			switch {
			case q.covers(r.priority):
				if !r.born {
					q.used = q.used.add(r.charge(v.runtime.overhead))
				}
			case q.counts(r.priority):
				q.used = q.used.add(r.charge(v.runtime.overhead))
			}
		}
		v.quotas = append(v.quotas, q)
	}

	ranges, err := k.dyn.Resource(limitRangesGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return v, fmt.Errorf("limit ranges: %w", err)
	}
	v.bounds = readBounds(ranges.Items)
	return v, nil
}

// configWaiting reports whether a pod's container, or init container, waits in
// CreateContainerConfigError: something it reads from the API, a Secret or a
// ConfigMap, is not there.
func configWaiting(pod map[string]any) bool {
	for _, key := range []string{"initContainerStatuses", "containerStatuses"} {
		statuses, _, _ := unstructured.NestedSlice(pod, "status", key)
		for _, st := range statuses {
			m, _ := st.(map[string]any)
			if reason, _, _ := unstructured.NestedString(m, "state", "waiting", "reason"); reason == "CreateContainerConfigError" {
				return true
			}
		}
	}
	return false
}

// podLimit is what a pod may hold at once: per resource, its containers'
// limits, or an init container's when that is more, and the runtime's overhead.
// A container with no limit counts what it requests. A microVM boots with its
// memory.
func podLimit(spec map[string]any) amount {
	of := func(c any) amount {
		m, _ := c.(map[string]any)
		l, _, _ := unstructured.NestedMap(m, "resources", "limits")
		r, _, _ := unstructured.NestedMap(m, "resources", "requests")
		lim, req := read(l, 0), read(r, 0)
		return amount{cmp.Or(lim.cpu, req.cpu), cmp.Or(lim.mem, req.mem), cmp.Or(lim.disk, req.disk)}
	}
	var sum, init amount
	containers, _, _ := unstructured.NestedSlice(spec, "containers")
	for _, c := range containers {
		sum = sum.add(of(c))
	}
	inits, _, _ := unstructured.NestedSlice(spec, "initContainers")
	for _, c := range inits {
		init = init.max(of(c))
	}
	overhead, _, _ := unstructured.NestedMap(spec, "overhead")
	return sum.max(init).add(read(overhead, 0))
}

// readRunner reads a runner Job: its org and uid, and its template's provider,
// priority, the architecture its job asked for, the node it is pinned to and
// its resources.
func readRunner(j *unstructured.Unstructured) runner {
	spec, _, _ := unstructured.NestedMap(j.Object, "spec", "template", "spec")
	r := runner{name: j.GetName(), provider: j.GetLabels()["hanzo.ai/runner"], org: j.GetLabels()["hanzo.ai/org"],
		uid: j.GetUID(), created: j.GetCreationTimestamp().Time, node: pinned(spec)}
	r.priority, _ = spec["priorityClassName"].(string)
	r.arch, _, _ = unstructured.NestedString(spec, "nodeSelector", "kubernetes.io/arch")
	tolerations, _, _ := unstructured.NestedSlice(spec, "tolerations")
	r.tolerate = readTolerations(tolerations)
	if containers, _, _ := unstructured.NestedSlice(spec, "containers"); len(containers) > 0 {
		c, _ := containers[0].(map[string]any)
		req, _, _ := unstructured.NestedMap(c, "resources", "requests")
		lim, _, _ := unstructured.NestedMap(c, "resources", "limits")
		r.shape = shape{req: read(req, 0), lim: read(lim, 0)}
	}
	return r
}

// pin requires pod to land on the node placement chose. A required node
// affinity rather than nodeName keeps the scheduler in the decision: it still
// checks the node fits and still ranks the pod by priority, and a pod that lost
// a race for the room waits Pending for it, where one given a nodeName is failed
// by the kubelet. Required rather than preferred, because the scheduler's
// fallback would land the runner on a node whose reservation it does not know.
func pin(pod map[string]any, node string) {
	pod["affinity"] = map[string]any{"nodeAffinity": map[string]any{
		"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
			"nodeSelectorTerms": []any{map[string]any{
				"matchFields": []any{map[string]any{"key": "metadata.name", "operator": "In", "values": []any{node}}},
			}},
		},
	}}
}

// pinned is the node a pod spec is pinned to by pin, or "".
func pinned(spec map[string]any) string {
	terms, _, _ := unstructured.NestedSlice(spec, "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	for _, t := range terms {
		term, _ := t.(map[string]any)
		fields, _, _ := unstructured.NestedSlice(term, "matchFields")
		for _, f := range fields {
			m, _ := f.(map[string]any)
			values, _, _ := unstructured.NestedStringSlice(m, "values")
			if m["key"] == "metadata.name" && m["operator"] == "In" && len(values) == 1 {
				return values[0]
			}
		}
	}
	return ""
}

// policy is the platform switches that tune sizing and placement.
type policy struct {
	reserve  int64 // percent of each node's allocatable that runner requests leave for serving workloads
	headroom int64 // percent added to a workload's p90
	window   int   // finished runs of a workload that size its next runner
}

// runnerPolicy reads the switches as the platform's own; a value out of its
// range, or a plane that cannot be read, is its seed.
func runnerPolicy(ctx context.Context) policy {
	ctx = cloud.For(ctx, cluster.Platform)
	pick := func(key string, seed, lo, hi int) int {
		if v := flagsplane.Int(ctx, key, seed); v >= lo && v <= hi {
			return v
		}
		return seed
	}
	return policy{
		reserve:  int64(pick(client.PlatformRunnerReserve, client.PlatformRunnerReserveSeed, 0, 90)),
		headroom: int64(pick(client.PlatformRunnerHeadroom, client.PlatformRunnerHeadroomSeed, 0, 200)),
		window:   pick(client.PlatformRunnerWindow, client.PlatformRunnerWindowSeed, 1, usageKept),
	}
}

// run is one finished runner of a workload as the telemetry kept it: its mean
// and peak CPU in millicores and its peak memory in bytes.
type run struct{ cpu, peak, mem int64 }

// shape is a runner container's requests and limits.
type shape struct{ req, lim amount }

func (sh shape) resources() map[string]any {
	return map[string]any{"requests": sh.req.list(), "limits": sh.lim.list()}
}

// size answers a runner's requests and limits from its workload's finished runs,
// newest first, under top — the most a request and a limit may be on the node
// being weighed — and the namespace's LimitRange, and the least its limits may
// be (floor): what a quota short of limits may take them down to, and no lower.
//
// CPU is shared by time. A workload with no runs asks the baseline and may
// burst to the baseline limit. One with runs asks the p90 of its runs' mean CPU
// with headroom, because a parallel build's peak is only the idle cores it
// found — sized by its peak, every build would ratchet up to the whole node —
// and may burst to four times that, or the p90 of its peaks with headroom,
// whichever is more, and never below the baseline limit.
//
// Memory is one figure, the request and the limit alike: the microVM boots at
// it and holds what it touches, so whatever charged less than the limit would
// promise a node memory the guest already holds. A workload with no runs takes
// baselineMem; one with runs, the largest peak of its window with headroom, and
// no less than floorMem: a workload whose label is shared by heavy and light jobs
// takes what its heaviest job took. It is held to the LimitRange's min and max
// and to the node's room for a request, and it is its own floor: a quota short of
// limits refuses the runner rather than boot it smaller. Its floor is the
// largest peak with half the headroom, and above the peak at none, so a node
// that cannot give it that refuses it (place). A peak is sampled every 15 s, and
// a microVM's guest kernel kills at the limit with an exit 137 the kubelet does
// not call OOMKilled, so such a run is recorded at its sampled peak, which may
// sit just under the limit it died at: half the headroom above that peak is more
// than that limit, and the next runner is sized past it or not at all. A runner
// the kubelet reports OOMKilled is recorded at its limit (killedAt).
func size(runs []run, top shape, b bounds, headroom int64) (shape, amount) {
	up := func(v int64) int64 { return v * (100 + headroom) / 100 }
	mib := func(v int64) int64 { return (v + 1<<20 - 1) &^ (1<<20 - 1) }
	want := amount{baselineCPU, baselineMem, runnerDisk}
	floor := amount{baselineCPULimit, 0, runnerDiskLimit}
	burst := floor
	above := int64(0) // the least memory a node must give: the largest peak with half the headroom, to the MiB
	if len(runs) > 0 {
		cpu, peak, mem := make([]int64, len(runs)), make([]int64, len(runs)), make([]int64, len(runs))
		for i, r := range runs {
			cpu[i], peak[i], mem[i] = r.cpu, r.peak, r.mem
		}
		want.cpu = max(up(p90(cpu)), floorCPU)
		above = mib(max(slices.Max(mem)*(200+headroom)/200, slices.Max(mem)+1))
		want.mem = max(mib(up(slices.Max(mem))), above, floorMem)
		burst.cpu = max(floor.cpu, 4*want.cpu, up(p90(peak)))
	}
	want.mem = min(max(want.mem, b.min.mem), b.max.mem, top.lim.mem, top.req.mem) &^ (mi - 1)
	floor.mem, burst.mem = want.mem, want.mem
	// A maxLimitRequestRatio holds the limit to a multiple of the request, so the
	// request is raised to what the floor needs under it, never the floor lowered.
	lim := burst.min(b.max).min(top.lim)
	req := want.max(b.min).max(b.least(floor.min(lim))).min(lim).min(top.req)
	lim = lim.min(b.capped(req))
	least := floor.max(req).min(lim)
	least.mem = max(least.mem, above)
	return shape{req: req, lim: lim}, least
}

// p90 is the nearest-rank 90th percentile of vs.
func p90(vs []int64) int64 {
	s := slices.Sorted(slices.Values(vs))
	return s[(len(s)*9+9)/10-1]
}

// placement is everything a runner's placement reads besides the nodes.
type placement struct {
	need     need
	selector map[string]string // labels a node must carry: the microVM label and the runtime class's selector
	tolerate []toleration      // the runner's tolerations and the runtime class's
	overhead amount            // the runtime class's overhead, which the scheduler and the quota add to the pod
	bounds   bounds
	quotas   []quota          // the namespace's quotas that count this runner
	runs     map[string][]run // the workload's finished runs by arch, newest first
	policy   policy
}

// choice is where a runner goes and what it asks for there.
type choice struct {
	node, arch string
	shape      shape
	runs       int     // finished runs it was sized from; 0 is the baseline
	score      float64 // the share of the node's tighter resource left after it
	clamped    string  // the quota limit that held its limits below what it would take, or ""
}

// matches reports whether n is a node of the job's architecture that carries
// the runtime's labels.
func (pl placement) matches(n node) bool {
	for k, v := range pl.selector {
		if n.labels[k] != v {
			return false
		}
	}
	return pl.need.accepts(n)
}

// blocked says why n takes no runner now, or "".
func (pl placement) blocked(n node) string {
	if n.down != "" {
		return n.down
	}
	// The disk guard's label (k8s.AvoidPressure keeps every runner off it as well).
	if n.labels[k8s.DiskLabel] == k8s.DiskPressure {
		return "disk pressure"
	}
	for _, t := range n.taints {
		if t.effect != "NoSchedule" && t.effect != "NoExecute" {
			continue
		}
		if !slices.ContainsFunc(pl.tolerate, func(tol toleration) bool { return tol.tolerates(t) }) {
			return "taint " + t.key
		}
	}
	return ""
}

// soft reports whether n carries a PreferNoSchedule taint the runner does not
// tolerate: the scheduler would rather not, and so would placement.
func (pl placement) soft(n node) bool {
	for _, t := range n.taints {
		if t.effect == "PreferNoSchedule" && !slices.ContainsFunc(pl.tolerate, func(tol toleration) bool { return tol.tolerates(t) }) {
			return true
		}
	}
	return false
}

// room is what runners may request of n in all: its allocatable less the
// reservation for serving workloads.
func (pl placement) room(n node) amount { return n.alloc.percent(100 - pl.policy.reserve) }

// limitRoom is the memory n's runners may boot their microVMs with in all: its
// room less what every other pod on it holds.
func (pl placement) limitRoom(n node) int64 { return pl.room(n).mem - n.other }

// size is the runner's shape on n, the least its limits may be, and the quota
// limit that took them below what it would take. A request is held to half of
// each quota's requests, so a runner the halves (view.share) leave room for
// always fits, and no request waits for more than the quota can ever give it. A
// limit is held to what each quota's limits have left, down to the floor; fits
// refuses one held below it. Memory is held to what the node's room leaves
// beside its other pods (limitRoom), which runners finishing never free: a
// workload whose headroom does not fit there is sized toward its peak instead.
func (pl placement) size(n node) (shape, amount, string, int) {
	top := shape{req: pl.room(n).sub(pl.overhead), lim: n.alloc.min(pl.bounds.pod.sub(pl.overhead))}
	top.req.mem = max(0, pl.limitRoom(n)-pl.overhead.mem)
	top.req = top.req.min(top.lim)
	for _, q := range pl.quotas {
		half := q.hard.req.sub(amount{q.hard.req.cpu / 2, q.hard.req.mem / 2, q.hard.req.disk / 2})
		top.req = top.req.min(half.sub(pl.overhead))
		top.lim = top.lim.min(q.hard.lim.sub(pl.overhead))
	}
	runs := pl.runs[n.labels["kubernetes.io/arch"]]
	sh, floor := size(runs, top, pl.bounds, pl.policy.headroom)
	clamped := ""
	for _, q := range pl.quotas {
		left := q.hard.lim.sub(q.used.lim).sub(pl.overhead)
		if r := sh.lim.over(left); r != "" && clamped == "" {
			clamped = q.name + " limits." + r
		}
		sh.lim = sh.lim.min(left)
	}
	return sh, floor, clamped, len(runs)
}

// fits says why a runner of this shape, whose limits may be no less than floor,
// does not fit on n now, or "", and whether a quota is what refused it. Its pod
// — the shape's requests and the runtime's overhead — must fit in what the
// node's room has left after every request already on it, and its memory also
// in what is left after what the node uses now: memory cannot be taken back from
// a process that holds it, while CPU is shared by time, so CPU usage only weighs
// in the score. Its microVM's memory — the limit and the overhead — must fit
// beside the other runners' in the node's room less every other pod's memory,
// because the microVM boots at it. Every quota that counts the runner must hold
// it too.
func (pl placement) fits(n node, sh shape, floor amount) (string, bool) {
	pod := sh.req.add(pl.overhead)
	free := pl.room(n).sub(n.held)
	free.mem = min(free.mem, pl.room(n).mem-n.used.mem)
	if r := pod.over(free); r != "" {
		return "no room for " + r + ": " + gap(r, pod, free), false
	}
	vm := sh.lim.mem + pl.overhead.mem
	if left := pl.limitRoom(n) - n.limits; vm > left {
		return "no room for memory limits: " + gap("memory", amount{mem: vm}, amount{mem: left}), false
	}
	if !(amount{floorCPU, floorMem, 0}).max(pl.bounds.min).within(sh.req) {
		return "too small for a runner", false
	}
	if r := floor.over(sh.lim); r != "" {
		return "no quota left for limits." + r, true
	}
	c := charge{pods: 1, req: pod, lim: sh.lim.add(pl.overhead)}
	for _, q := range pl.quotas {
		if r := q.overflows(c); r != "" {
			return "quota " + q.name + " " + r + ": " + q.gap(r, c), true
		}
	}
	return "", false
}

// gap renders what a runner asks of resource r and what is free of it, as a
// refusal names them: memory and disk to the MiB below, none below zero.
func gap(r string, ask, free amount) string {
	free = free.max(amount{})
	free.mem, free.disk = free.mem/mi*mi, free.disk/mi*mi
	return fmt.Sprintf("%v asked, %v free", ask.list()[r], free.list()[r])
}

// gap renders what c asks of the quota's r — pods, or requests. or limits. and a
// resource, as overflows names it — and what the quota has left of it.
func (q quota) gap(r string, c charge) string {
	if r == "pods" {
		return fmt.Sprintf("1 asked, %d free", max(0, q.hard.pods-q.used.pods))
	}
	kind, res, _ := strings.Cut(r, ".")
	if kind == "limits" {
		return gap(res, c.lim, q.hard.lim.sub(q.used.lim))
	}
	return gap(res, c.req, q.hard.req.sub(q.used.req))
}

// score is the share of n's tighter resource, CPU or memory, its room has left
// once the runner is on it, counting for each what is requested or what is used,
// whichever is more; more for the accelerator the job asks for, less for one it
// would leave idle or a soft taint.
func (pl placement) score(n node, sh shape) float64 {
	left := pl.room(n).sub(n.held.max(n.used)).sub(sh.req.add(pl.overhead))
	share := func(left, all int64) float64 {
		if all <= 0 {
			return 0
		}
		return float64(left) / float64(all)
	}
	s := min(share(left.cpu, n.alloc.cpu), share(left.mem, n.alloc.mem))
	switch {
	case pl.need.suits(n):
		s += accelWeight
	case n.accel != "" && pl.need.accel == "":
		s -= accelWeight
	}
	if pl.soft(n) {
		s -= accelWeight
	}
	return s
}

// place picks the node for a runner: of the nodes of the job's architecture,
// those that take a pod now and have room for its shape there, the one with the
// most room left after it, the first by name on a tie. It answers errNoNode when
// no node is of the job's architecture and errTooManyRunners, saying why for
// each node, when none has room now: errLane when no quota was among the
// reasons, so only room on those nodes would admit it. A node that sizes the
// runner's memory no higher than its workload's largest peak can never take it;
// when every node of its kind is one, the answer is errOutgrown.
func (pl placement) place(nodes []node) (choice, error) {
	nodes = slices.SortedFunc(slices.Values(nodes), func(a, b node) int { return strings.Compare(a.name, b.name) })
	var best choice
	found, kind, quota, wait := false, false, false, false
	var why []string
	for _, n := range nodes {
		if !pl.matches(n) {
			continue
		}
		kind = true
		if r := pl.blocked(n); r != "" {
			why = append(why, n.name+": "+r)
			wait = true
			continue
		}
		sh, floor, clamped, runs := pl.size(n)
		if sh.req.mem < floor.mem {
			why = append(why, fmt.Sprintf("%s: no room above its largest peak: %v needed, %v at most", n.name, binary(floor.mem), binary(sh.req.mem)))
			continue
		}
		if r, q := pl.fits(n, sh, floor); r != "" {
			why = append(why, n.name+": "+r)
			quota, wait = quota || q, true
			continue
		}
		if s := pl.score(n, sh); !found || s > best.score {
			best = choice{node: n.name, arch: n.labels["kubernetes.io/arch"], shape: sh, runs: runs, score: s, clamped: clamped}
			found = true
		}
	}
	switch {
	case !kind:
		return choice{}, fmt.Errorf("%w: %s", errNoNode, pl.need)
	case !found && quota:
		return choice{}, fmt.Errorf("%w: %s", errTooManyRunners, strings.Join(why, "; "))
	case !found && !wait:
		return choice{}, fmt.Errorf("%w: %s", errOutgrown, strings.Join(why, "; "))
	case !found:
		return choice{}, fmt.Errorf("%w: %s", errLane, strings.Join(why, "; "))
	}
	return best, nil
}

// placement is the placement of a runner whose job asks nd, at this priority, in
// the cluster v reads.
func (v view) placement(nd need, priority string, p policy, runs map[string][]run) placement {
	selector := map[string]string{microVMNodeLabelFor(v.runtime.name): "true"}
	for k, val := range v.runtime.selector {
		selector[k] = val
	}
	var quotas []quota
	for _, q := range v.quotas {
		if q.counts(priority) {
			quotas = append(quotas, q)
		}
	}
	return placement{
		need: nd, selector: selector, overhead: v.runtime.overhead,
		tolerate: append(runnerTolerations(), v.runtime.tolerate...),
		bounds:   v.bounds, quotas: quotas, runs: runs, policy: p,
	}
}

// share refuses a runner of org's job, by provider, at this priority, placed on
// a node of arch and charging c, that would hold more than its share, saying
// why; nil when it would not. Every share counts the runner being admitted. The
// forge's half is errTooManyRunners, which holds back the forge jobs of its pool
// with it (queued); an org's half and the deploy runners' are errShare, which
// hold back only the jobs of that share.
//
// The forge's half is a rule for contention between providers, not a cap: while
// a runner of another provider holds a quota, or waits for room on nodes of arch
// or any (state.rivals), the forge's runners together may hold half of it — its
// pods, requests or limits — across every architecture and accelerator: halves
// held per lane would add up to the whole quota. The forge loses nothing when refused: it keeps the job
// queued and the queue loop starts it on a later tick. A refused GitHub job is
// delivered again only a few times, and GitHub fails it after a day. cloud's own
// train keeps forge jobs queued most of the day, so a forge drained first held
// every slot and no GitHub workflow ran. With no other provider holding or
// waiting, the forge takes what the quota and the nodes hold. Deploy runners,
// which preempt every other, together hold half of a quota the same way.
//
// An org's share is a rule for contention, not a cap: while another org holds a
// runner, or waits for room on nodes of arch, one org's runners may hold half of
// a quota — its pods, requests or limits — and half of the memory the cluster's
// nodes have for microVMs (vmRoom), which is what a heavy runner takes, so one
// org's backlog or heavy history cannot take the cluster from the others. An org
// waiting only for another architecture's nodes could not use this runner's room,
// so it is no contention for it. With no other org in the cluster, an org takes
// what the quota and the nodes hold. An org holding no runner is never refused
// by its share: a runner whose own charge is more than half would otherwise wait
// on every other org, and two such orgs on each other, while the nodes idle. A
// runner registers in its org's pool (forge owner, GitHub org) and takes that
// pool's jobs, so the org is the runner's. A deploy runner is the platform's and
// holds no org's share.
func (v view) share(org, provider, priority, arch string, c charge, p policy) error {
	deploy := priority == deployPriorityClass
	ours := func(r runner) bool { return r.org == org && r.priority != deployPriorityClass }
	holds, contended := false, false
	for w := range v.waiting {
		contended = contended || w.org != org && (w.arch == "" || arch == "" || w.arch == arch)
	}
	for _, r := range v.runners {
		holds = holds || ours(r)
		contended = contended || r.org != org && r.priority != deployPriorityClass
	}
	binds := holds && contended
	for _, q := range v.quotas {
		if !q.counts(priority) {
			continue
		}
		var forge, deploys, mine charge
		rivaled := false
		for w := range v.rivals {
			rivaled = rivaled || w.arch == "" || arch == "" || w.arch == arch
		}
		for _, r := range v.runners {
			if !q.counts(r.priority) {
				continue
			}
			if forgeProvider(r.provider) {
				forge = forge.add(r.charge(v.runtime.overhead))
			} else {
				rivaled = true
			}
			if r.priority == deployPriorityClass {
				deploys = deploys.add(r.charge(v.runtime.overhead))
			}
			if ours(r) {
				mine = mine.add(r.charge(v.runtime.overhead))
			}
		}
		if forgeProvider(provider) && rivaled {
			if r := q.half(forge, c); r != "" {
				return fmt.Errorf("%w: the forge would hold more than half of quota %s %s", errTooManyRunners, q.name, r)
			}
		}
		if deploy {
			if r := q.half(deploys, c); r != "" {
				return fmt.Errorf("%w: deploy runners would hold more than half of quota %s %s", errShare, q.name, r)
			}
		} else if binds {
			if r := q.half(mine, c); r != "" {
				return fmt.Errorf("%w: org %s would hold more than half of quota %s %s", errShare, org, q.name, r)
			}
		}
	}
	if deploy || !binds {
		return nil
	}
	held := c.lim.mem
	for _, r := range v.runners {
		if ours(r) {
			held += r.shape.lim.mem + v.runtime.overhead.mem
		}
	}
	if room := v.vmRoom(p); held > room-room/2 {
		return fmt.Errorf("%w: org %s would hold more than half of the %s the nodes have for microVMs", errShare, org, binary(room/mi*mi))
	}
	return nil
}

// demand is which orgs have a runner waiting for room, and on which
// architecture: a launch in flight, one refused and not served since, or a forge
// job the queue loop last saw held behind its lane or its pool. It is what makes
// an org's share apply (view.share). The providers other than the forge with a
// runner refused for room are kept the same way, by provider (state.rivals,
// contends), and make the forge's half apply. Every process keeps its own and
// marks each wait in the deployment's KV (waits); the queue lease holder, where
// every runner is admitted (admitting), adds the others' to its own (heard), so
// a refusal on any replica is demand where it counts.
//
// A wait ages only while the cluster has room: a full cluster offers nothing,
// so a wait is not refreshed while it is full and must not lapse for that. Its
// age is the time since it was last seen less the time the cluster was full
// since, each pass that found it full (stall) counting as full until the next
// pass is due; a full pass stops a wait's age and never restarts it. A wait ends
// when its org's runner is admitted (serves), on whichever process admits it, or
// once it is demandWindow old, and a mark no later than its end is not heard
// again.
type demand struct {
	mu     sync.Mutex
	flight map[string]int       // launches of each org not yet decided
	seen   map[waiter]time.Time // when each wait was last seen
	ended  map[waiter]time.Time // each wait that ended: a mark no later than this is not heard
	full   []span               // when the cluster was full, in order and apart
}

// waiter is an org waiting for room on nodes of one architecture, "" for any; in
// state.rivals, a provider other than the forge.
type waiter struct{ org, arch string }

// span is the time from from until to.
type span struct{ from, to time.Time }

// demandWindow is how long an org refused a runner counts as waiting while the
// cluster has room: two of the queue loop's reconciles of GitHub's queue, which
// deliver a refused job again while it waits.
const demandWindow = 2 * githubEvery * queueInterval

// demandMarks is the KV set every process marks a wait in, "<arch>/<org>", and
// servedMarks the one it marks a wait served in, the same way. A served mark
// outlives every wait mark it ends.
const (
	demandMarks = "platform:waiting"
	servedMarks = "platform:served"
	// rivalMarks is demandMarks for the providers other than the forge,
	// "<arch>/<provider>".
	rivalMarks = "platform:rivals"
)

// enter counts a launch of org in flight until the answer it returns is called.
func (d *demand) enter(org string) func() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.flight == nil {
		d.flight = map[string]int{}
	}
	d.flight[org]++
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.flight[org]--; d.flight[org] <= 0 {
			delete(d.flight, org)
		}
	}
}

// wait records that org has a runner waiting at at for room on nodes of arch.
func (d *demand) wait(org, arch string, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen = map[waiter]time.Time{}
	}
	d.seen[waiter{org, arch}] = at
}

// hear records a wait another process marked at at, unless this one saw it
// since, or ended it then or since.
func (d *demand) hear(org, arch string, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen = map[waiter]time.Time{}
	}
	w := waiter{org, arch}
	if at.After(d.seen[w]) && at.After(d.ended[w]) {
		d.seen[w] = at
	}
}

// end records that w was met at at, by a clock within skew of this one's: no
// sighting or mark that old is a wait. An end no later than one recorded is not
// applied again, so a wait seen since stays.
func (d *demand) end(w waiter, at time.Time, skew time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ended == nil {
		d.ended = map[waiter]time.Time{}
	}
	if at = at.Add(skew); !at.After(d.ended[w]) {
		return
	}
	if seen, ok := d.seen[w]; ok && !seen.After(at) {
		delete(d.seen, w)
	}
	d.ended[w] = at
}

// stall records that the cluster had no room for a runner at now: it counts as
// full until the next pass is due, and with the full time before it when that
// ended less than a pass before now, as a late pass's does.
func (d *demand) stall(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	full := append(slices.Clone(d.full), span{now, now.Add(queueInterval)})
	slices.SortFunc(full, func(a, b span) int { return a.from.Compare(b.from) })
	merged := full[:1:1]
	for _, s := range full[1:] {
		if last := &merged[len(merged)-1]; s.from.Before(last.to.Add(queueInterval)) {
			last.to = later(last.to, s.to)
		} else {
			merged = append(merged, s)
		}
	}
	d.full = merged
}

// age is how long the cluster had room from at until now. Caller holds d.mu.
func (d *demand) age(at, now time.Time) time.Duration {
	age := now.Sub(at)
	for _, s := range d.full {
		if from, to := later(s.from, at), earlier(s.to, now); to.After(from) {
			age -= to.Sub(from)
		}
	}
	return age
}

// waiting is every org with a runner waiting at now, by architecture.
func (d *demand) waiting(now time.Time) map[waiter]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[waiter]bool{}
	for org := range d.flight {
		out[waiter{org: org}] = true
	}
	if d.ended == nil {
		d.ended = map[waiter]time.Time{}
	}
	keep := now.Add(-2 * demandWindow) // no mark that old is heard (Marked)
	for w, at := range d.seen {
		if d.age(at, now) < demandWindow {
			out[w] = true
			keep = earlier(keep, at)
		} else {
			delete(d.seen, w)
			d.ended[w] = later(d.ended[w], at)
		}
	}
	for w, at := range d.ended {
		if at.Before(now.Add(-2 * demandWindow)) {
			delete(d.ended, w)
		}
	}
	d.full = slices.DeleteFunc(d.full, func(s span) bool { return s.to.Before(keep) })
	return out
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// shared is the deployment's Coord when its processes share a KV, else nil: a
// process alone holds all of its demand itself.
func shared(s *cloud.Service[state]) *coord.Coord {
	if s.Coord != nil && s.Coord.Shared() {
		return s.Coord
	}
	return nil
}

// waits records that org has a runner waiting now for room on nodes of arch,
// here and in the deployment's KV.
func waits(s *cloud.Service[state], ctx context.Context, org, arch string) {
	orgs(s).mark(s, ctx, org, arch)
}

// contends records that a runner of provider, which is not the forge, waits now
// for room on nodes of arch, here and in the deployment's KV: while it does, the
// forge holds no more than half of a quota (view.share). The wait ends only by
// age: while a runner of the provider runs, it holds the quota itself, and a
// runner admitted says nothing of the provider's other jobs still waiting, so
// its admission marks the wait again, on any architecture (launch).
func contends(s *cloud.Service[state], ctx context.Context, provider, arch string) {
	rivals(s).mark(s, ctx, provider, arch)
}

// ledger is one kind of wait a process keeps and the KV set every process marks
// it in: the orgs' (state.demand) or the other providers' (state.rivals).
type ledger struct {
	d     *demand
	marks string
}

func orgs(s *cloud.Service[state]) ledger   { return ledger{&s.State.demand, demandMarks} }
func rivals(s *cloud.Service[state]) ledger { return ledger{&s.State.rivals, rivalMarks} }

// mark records, here and in the KV, that who waits now for room on nodes of arch.
func (l ledger) mark(s *cloud.Service[state], ctx context.Context, who, arch string) {
	l.d.wait(who, arch, time.Now())
	if c := shared(s); c != nil {
		c.Mark(ctx, l.marks, arch+"/"+who, demandWindow)
	}
}

// renew marks again, in the deployment's KV, every wait of l this process
// holds, as a pass that offered them no room finds them: such a pass stops a
// wait's age here (stall), and the next lease holder reads a mark's age from the
// KV, where a mark lapses by the clock.
func (l ledger) renew(s *cloud.Service[state], ctx context.Context) {
	c := shared(s)
	if c == nil {
		return
	}
	for w := range l.d.waiting(time.Now()) {
		c.Mark(ctx, l.marks, w.arch+"/"+w.org, demandWindow)
	}
}

// serves records that org's runner was admitted now on nodes of arch, which
// meets its wait there and its wait for any architecture, here and in the
// deployment's KV: the process that admits next, wherever the lease goes, does
// not hear those waits again. It ends them here no earlier than the KV marks
// them, so the mark, heard back, ends nothing seen since. The marks are written
// past the end of ctx, the admission's: a lease that ends between the Job and
// this call is exactly when the next holder reads them.
func serves(s *cloud.Service[state], ctx context.Context, org, arch string) {
	var skew time.Duration
	if c := shared(s); c != nil {
		for _, a := range []string{arch, ""} {
			c.Mark(context.WithoutCancel(ctx), servedMarks, a+"/"+org, 2*demandWindow)
		}
		skew = c.Skew()
	}
	now := time.Now()
	for _, a := range []string{arch, ""} {
		s.State.demand.end(waiter{org, a}, now, skew)
	}
}

// heard adds every wait the deployment's processes marked to this one's demand
// and rivals, less the orgs' a process has marked served since.
func heard(s *cloud.Service[state], ctx context.Context) {
	c := shared(s)
	if c == nil {
		return
	}
	for id, at := range c.Marked(ctx, servedMarks, 2*demandWindow) {
		if arch, org, ok := strings.Cut(id, "/"); ok && org != "" {
			s.State.demand.end(waiter{org, arch}, at, c.Skew())
		}
	}
	for _, l := range []ledger{orgs(s), rivals(s)} {
		for id, at := range c.Marked(ctx, l.marks, demandWindow) {
			if arch, who, ok := strings.Cut(id, "/"); ok && who != "" {
				l.d.hear(who, arch, at)
			}
		}
	}
}

// waitsOn is the architecture a runner refused with err waits on: its job's,
// arch, when only its nodes' room (errLane) or another process (errElsewhere)
// held it back; any ("") when a quota or a share did, which every lane shares.
func waitsOn(err error, arch string) string {
	if errors.Is(err, errLane) || errors.Is(err, errElsewhere) {
		return arch
	}
	return ""
}

// vmRoom is the memory the nodes that take runners now have for microVMs: each
// one's room less what its pods that are not microVMs hold (placement.limitRoom).
func (v view) vmRoom(p policy) int64 {
	pl := v.placement(need{}, runnerPriorityClass, p, nil)
	var room int64
	for _, n := range v.nodes {
		if pl.matches(n) && pl.blocked(n) == "" {
			room += max(0, pl.limitRoom(n))
		}
	}
	return room
}

// room is how many runners of the least size — the baseline CPU and floorMem,
// the smallest a runner with history is — the cluster could start now, in its
// nodes' room for requests and microVM memory and its quotas' pods, requests and
// limits, and, when it could start none, why: each node's reason and each
// quota's. The queue loop asks the providers for that many; admission still
// decides each one at its own size.
func (v view) room(p policy) (int, string) {
	pl := v.placement(need{}, runnerPriorityClass, p, nil)
	sh := shape{req: amount{baselineCPU, floorMem, runnerDisk}, lim: amount{baselineCPULimit, floorMem, runnerDiskLimit}.min(v.bounds.max)}
	pod, lim := sh.req.add(v.runtime.overhead), sh.lim.add(v.runtime.overhead)
	count := func(free, each amount) int64 {
		return max(0, min(free.cpu/max(each.cpu, 1), free.mem/max(each.mem, 1), free.disk/max(each.disk, 1)))
	}
	var n int64
	var why []string
	for _, nd := range slices.SortedFunc(slices.Values(v.nodes), func(a, b node) int { return strings.Compare(a.name, b.name) }) {
		if !pl.matches(nd) {
			continue
		}
		if r := pl.blocked(nd); r != "" {
			why = append(why, nd.name+": "+r)
			continue
		}
		free := pl.room(nd).sub(nd.held)
		free.mem = min(free.mem, pl.room(nd).mem-nd.used.mem)
		k := min(count(free, pod), max(0, (pl.limitRoom(nd)-nd.limits)/max(lim.mem, 1)))
		if k == 0 {
			r, _ := pl.fits(nd, sh, sh.lim)
			why = append(why, nd.name+": "+cmp.Or(r, "full"))
		}
		n += k
	}
	if n == 0 && why == nil {
		why = append(why, "no node of the microVM runtime")
	}
	c := charge{pods: 1, req: pod, lim: lim}
	for _, q := range pl.quotas {
		k := min(max(0, q.hard.pods-q.used.pods), count(q.hard.req.sub(q.used.req), pod), count(q.hard.lim.sub(q.used.lim), lim))
		if r := q.overflows(c); k == 0 && r != "" {
			why = append(why, "quota "+q.name+" "+r+": "+q.gap(r, c))
		}
		n = min(n, k)
	}
	if n > 0 {
		return int(n), ""
	}
	return 0, strings.Join(why, "; ")
}

// stranded is each runner that has waited strandGrace by now without starting,
// with why: its Job has no pod (the Job controller could not make one), its pod
// has not read what a container needs since it was made or the kubelet took it
// (its registration Secret is gone), or its pod is unbound and was placed on no
// node (a runner made without admission) or the node it is pinned to is gone,
// takes no pod, or is Ready with no room for it. It would wait until the Job's
// deadline, holding its place in the quota and its node's room all the while.
func (v view) stranded(now time.Time) map[string]string {
	at := map[string]node{}
	for _, n := range v.nodes {
		at[n.name] = n
	}
	out := map[string]string{}
	for _, r := range v.runners {
		switch {
		case !r.born, r.unready:
			// A pod's error can start no sooner than its pod, or than the kubelet
			// taking it, so a pod made or bound late has its own strandGrace.
			if since := later(r.created, r.started); r.created.IsZero() || now.Sub(since) < strandGrace {
				continue
			}
			out[r.name] = "no pod made"
			if r.unready {
				out[r.name] = "CreateContainerConfigError"
			}
			continue
		case r.bound || now.Sub(r.waiting) < strandGrace:
			continue
		case r.node == "":
			out[r.name] = "placed on no node"
			continue
		}
		n, ok := at[r.node]
		if !ok {
			out[r.name] = r.node + ": gone"
			continue
		}
		pl := placement{tolerate: append(slices.Clone(r.tolerate), v.runtime.tolerate...)}
		out[r.name] = r.node + ": " + cmp.Or(pl.blocked(n), "no room")
	}
	return out
}

// reapStranded deletes every stranded runner's Job — the one this view read, by
// its uid, and no later one of its name — so its job is queued for a runner
// again and the next pass places it on a node that takes it. The registration
// Secret is the Job's dependent and goes with it; a Job that cannot be deleted
// keeps it.
func reapStranded(s *cloud.Service[state], ctx context.Context, ns string, v view) {
	uid := map[string]types.UID{}
	for _, r := range v.runners {
		uid[r.name] = r.uid
	}
	stranded := v.stranded(time.Now())
	for _, name := range slices.Sorted(maps.Keys(stranded)) {
		why := stranded[name]
		if err := deleteJob(ctx, s.State.k8s, ns, name, uid[name]); err != nil {
			s.Log.Error("runner queue: stranded runner not deleted", "runner", name, "why", why, "err", err)
			continue
		}
		s.Log.Info("runner queue: runner stranded; deleted to place again", "runner", name, "why", why)
	}
}

// deleteJob deletes Job name in ns if it is still the one of this uid (any,
// when uid is ""), with its pods and its registration Secret behind it. A Job
// already gone is no error.
func deleteJob(ctx context.Context, k *k8sClient, ns, name string, uid types.UID) error {
	background := metav1.DeletePropagationBackground
	opts := metav1.DeleteOptions{PropagationPolicy: &background}
	if uid != "" {
		opts.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	if err := k.dyn.Resource(jobsGVR).Namespace(ns).Delete(ctx, name, opts); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// admission makes this process's launches one at a time: each reads the
// cluster, places its runner and creates its Job and Secret before the next
// reads, so no two place on one view.
var admission sync.Mutex

// admitting runs admit, the launch's read, placement and creation, alone: in
// this process under admission, and in the deployment on the process holding
// the queue's lease (queueLease) — every time, as the queue loop takes it, since
// any number of processes may run, whatever the deployment declares (a rolling
// update's two, or one Deployment per node). The lease is fenced (coord.Fence):
// a process admits only while it holds it, never on the object store's silence,
// so while the store fails no process admits. admit's context ends when that
// right does; another process refuses with errElsewhere, marks its org waiting
// (waits), and the job stays queued for the queue loop, which runs on the
// holder. A GitHub delivery refused so waits for the holder's next reconcile of
// GitHub's queue (githubEvery).
func admitting(s *cloud.Service[state], ctx context.Context, admit func(context.Context) error) error {
	admission.Lock()
	defer admission.Unlock()
	var err error
	if derr := s.Coord.Lead(queueLease).Do(ctx, func(ctx context.Context) { err = admit(ctx) }); derr != nil {
		if errors.Is(derr, coord.ErrNotHeld) {
			return fmt.Errorf("%w: runners are admitted by the replica that holds %s", errElsewhere, queueLease)
		}
		return derr
	}
	return err
}

// admitRunner decides where the runner for a job goes and what it asks for there, or
// refuses it: errTooManyRunners while no node and quota have room or the runner
// would take its forge's or its org's share past half (view.share), errNoNode
// when no node is of its architecture. work names the workload whose history
// sizes it (workload).
func admitRunner(s *cloud.Service[state], ctx context.Context, ns string, ev cloud.JobEvent, nd need, priority, work string) (choice, view, error) {
	v, err := readView(s, ctx, ns)
	if err != nil {
		return choice{}, v, fmt.Errorf("runner: read cluster capacity: %w", err)
	}
	heard(s, ctx)
	now := time.Now()
	v.waiting, v.rivals = s.State.demand.waiting(now), s.State.rivals.waiting(now)
	p := runnerPolicy(ctx)
	runs := map[string][]run{}
	for _, n := range v.nodes {
		arch := n.labels["kubernetes.io/arch"]
		if _, ok := runs[arch]; ok || !nd.accepts(n) {
			continue
		}
		if runs[arch], err = s.State.store.runs(ctx, ev.Org, work, arch, p.window, time.Now().Add(-historyAge)); err != nil {
			// The history sizes the runner and is not a gate: without it the runner
			// asks the baseline, inside the same ceilings.
			s.Log.Warn("runner: usage history unreadable; sizing by the baseline", "workload", work, "arch", arch, "err", err)
			runs[arch] = nil
		}
	}
	c, err := v.placement(nd, priority, p, runs).place(v.nodes)
	if err != nil {
		return c, v, err
	}
	charged := charge{pods: 1, req: c.shape.req.add(v.runtime.overhead), lim: c.shape.lim.add(v.runtime.overhead)}
	if err := v.share(ev.Org, ev.Provider, priority, c.arch, charged, p); err != nil {
		return choice{}, v, err
	}
	return c, v, nil
}

// passView is the cluster a queue pass last read for a launch, and how many
// runner Jobs this process had made then (state.made).
type passView struct {
	v    view
	made int64
	read bool
}

type passKey struct{}

// withPass is ctx carrying a queue pass's view, which its launches share.
func withPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, passKey{}, &passView{})
}

// readView reads the cluster for one launch. A launch of a queue pass (withPass)
// takes the pass's last read while this process has made no runner Job since, so
// a pass lists every pod in the cluster once, and again after each Job it makes,
// not once for each pool it asks: a refusal changes nothing. Room freed within
// the pass is seen by the next; a pod another controller places within it is
// the race a read per launch has too, over the pass's seconds (reapStranded).
func readView(s *cloud.Service[state], ctx context.Context, ns string) (view, error) {
	made := s.State.made.Load()
	pv, _ := ctx.Value(passKey{}).(*passView)
	if pv != nil && pv.read && pv.made == made {
		return pv.v, nil
	}
	v, err := s.State.k8s.readCluster(ctx, ns)
	if err == nil && pv != nil {
		*pv = passView{v: v, made: made, read: true}
	}
	return v, err
}

// grant is one thing a runner launch, the queue loop or the usage sampler does
// to the cluster, and what is lost without it.
type grant struct{ group, resource, verb, ns, effect string }

func (g grant) String() string {
	return fmt.Sprintf("%s %s.%s in %s", g.verb, g.resource, cmp.Or(g.group, "core"), cmp.Or(g.ns, "every namespace"))
}

// runnerGrants are the reads and writes runners in ns depend on.
func runnerGrants(ns string) []grant {
	const (
		refused  = "every runner launch is refused"
		degraded = "runners are placed by requests and sized by the baseline"
		unsized  = "runners are sized by the baseline"
		stuck    = "a stranded, spent or half-made runner stays until its deadline"
	)
	return []grant{
		{"node.k8s.io", "runtimeclasses", "get", "", refused},
		{"node.k8s.io", "runtimeclasses", "list", "", refused},
		{"", "nodes", "list", "", refused},
		{"", "pods", "list", "", refused},
		{"batch", "jobs", "list", ns, refused},
		{"", "resourcequotas", "list", ns, refused},
		{"", "limitranges", "list", ns, refused},
		{"batch", "jobs", "create", ns, refused},
		{"", "secrets", "create", ns, refused},
		{"batch", "jobs", "get", ns, stuck},
		{"batch", "jobs", "delete", ns, stuck},
		{k8s.NodeMetrics.Group, "nodes", "list", "", degraded},
		{k8s.PodMetrics.Group, "pods", "list", ns, unsized},
		{k8s.PodMetrics.Group, "pods", "list", "", "placement counts a pod that is no microVM at its request, whatever it uses"},
	}
}

// missingGrants asks the apiserver, as this process, whether it may do each of
// the runner grants, and answers those it may not.
func (k *k8sClient) missingGrants(ctx context.Context, ns string) ([]grant, error) {
	var missing []grant
	for _, g := range runnerGrants(ns) {
		review := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "authorization.k8s.io/v1",
			"kind":       "SelfSubjectAccessReview",
			"spec": map[string]any{"resourceAttributes": map[string]any{
				"namespace": g.ns, "verb": g.verb, "group": g.group, "resource": g.resource,
			}},
		}}
		out, err := k.dyn.Resource(selfSubjectAccessReviewsGVR).Create(ctx, review, metav1.CreateOptions{})
		if err != nil {
			return missing, fmt.Errorf("access review %s: %w", g, err)
		}
		if ok, _, _ := unstructured.NestedBool(out.Object, "status", "allowed"); !ok {
			missing = append(missing, g)
		}
	}
	return missing, nil
}

// checkRunnerGrants logs, once at start, each runner grant this process lacks
// and what is lost without it, and a runner namespace no ResourceQuota holds
// runners in: the nodes are then all that bounds them.
func checkRunnerGrants(s *cloud.Service[state], ctx context.Context) {
	ns, err := ownNamespace()
	if err != nil || s.State.k8s.ready() != nil {
		return
	}
	missing, err := s.State.k8s.missingGrants(ctx, ns)
	if err != nil {
		s.Log.Warn("runner capacity: access review", "err", err)
	}
	for _, g := range missing {
		s.Log.Error("runner capacity: missing grant", "grant", g.String(), "effect", g.effect)
	}
	quotas, err := s.State.k8s.dyn.Resource(resourceQuotasGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return // a grant it lacks is named above
	}
	for i := range quotas.Items {
		if q := readQuota(&quotas.Items[i]); q.counts(runnerPriorityClass) && q.bounds() {
			return
		}
	}
	s.Log.Warn("runner capacity: no resource quota holds runners; only the nodes bound them", "namespace", ns, "priorityClass", runnerPriorityClass)
}

// workload names what a runner's usage is kept under: its pool — the provider,
// the owner of the repository (the forge owner or GitHub org it registers
// under) — and the labels it registers with, sorted and lower-cased. A runner
// takes the oldest queued job of its pool its labels match, from any of the
// owner's repositories, so the repository that queued the job it was launched
// for says nothing of what it runs.
func workload(provider, repo string, labels []string) string {
	if forgeProvider(provider) {
		provider = "forge"
	}
	owner, _, _ := strings.Cut(repo, "/")
	ls := make([]string, len(labels))
	for i, l := range labels {
		ls[i] = strings.ToLower(l)
	}
	slices.Sort(ls)
	return provider + "/" + strings.ToLower(owner) + "/" + strings.Join(slices.Compact(ls), ",")
}
