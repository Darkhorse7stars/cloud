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
// The microVM boots at its container's memory limit, so the limit is what a
// runner takes of its node's memory and of the quota's limits.memory: it is
// sized from the workload's history, never below the baseline limit or the
// largest peak the workload is known to have reached, and the runners pinned to
// one node may not hold more memory limits than the node has room for.

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	flagsplane "hanzo.ai/cloud/client/flag"
	"hanzo.ai/cloud/internal/cluster"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// baselineCPU and baselineMem are what a workload with no history asks,
	// measured across 123 samples of 27 runners: CPU p50 1.12 and p90 1.87 cores,
	// memory p50 656Mi and p90 1.4Gi. At 1 CPU the scheduler packed more runners
	// onto a node than it had cores and every one of them ran starved; at 2Gi
	// memory filled a node's requests at 59% real use and refused runners it could
	// run.
	baselineCPU = 1500       // millicores
	baselineMem = 1536 << 20 // bytes
	// baselineCPULimit and baselineMemLimit are what a workload with no history
	// may burst to, and the least any runner may: six cores, all of which cloud's
	// gate uses, and 24Gi, above the 14-16G the docs export's compile holds with
	// the microVM's sentry beside it. A workload's history is keyed by labels and
	// mixes heavy jobs with light ones, and the sampler can miss a short spike, so
	// a limit sized from history alone would kill the heavy job a light run sized.
	baselineCPULimit = 6000
	baselineMemLimit = 24 << 30
	// floorCPU and floorMem are the least a runner with history asks, so a
	// workload that idled once is not placed with nothing.
	floorCPU = 250
	floorMem = 256 << 20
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
	limits int64  // the memory limits, with the runtime's overhead, of the runners on it or pinned to it
	other  int64  // the memory of every other pod on it: requested, or used when metrics say more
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

// half names what held — a group of runners the quota counts, the one being
// admitted among them — takes past half of the quota: its pods, or its CPU or
// memory requests or limits; or "".
func (q quota) half(held charge) string {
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
	born, bound                   bool      // its pod exists; its pod is on a node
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
	metrics bool // metrics.k8s.io answered, so nodes carry live usage
}

// readCluster reads what placing a runner in ns depends on. A read the cluster
// refuses fails the launch — a runner placed without knowing the quota or the
// nodes could break either — except metrics.k8s.io, an aggregated API a cluster
// may not serve: without it placement goes by requests alone.
func (k *k8sClient) readCluster(ctx context.Context, ns string) (view, error) {
	var v view
	rc, err := k.dyn.Resource(k8s.RuntimeClasses).Get(ctx, microVMRuntime, metav1.GetOptions{})
	if err != nil {
		return v, fmt.Errorf("runtime class %s: %w", microVMRuntime, err)
	}
	overhead, _, _ := unstructured.NestedMap(rc.Object, "overhead", "podFixed")
	selector, _, _ := unstructured.NestedStringMap(rc.Object, "scheduling", "nodeSelector")
	tolerate, _, _ := unstructured.NestedSlice(rc.Object, "scheduling", "tolerations")
	v.runtime = runtimeClass{overhead: read(overhead, 0), selector: selector, tolerate: readTolerations(tolerate)}

	nodes, err := k.dyn.Resource(k8s.Nodes).List(ctx, metav1.ListOptions{})
	if err != nil {
		return v, fmt.Errorf("nodes: %w", err)
	}
	at := map[string]int{}
	for i := range nodes.Items {
		at[nodes.Items[i].GetName()] = len(v.nodes)
		v.nodes = append(v.nodes, readNode(&nodes.Items[i]))
	}

	// Every pod on every node holds its requests there, a serving workload's as
	// much as a runner's.
	pods, err := k.dyn.Resource(k8s.Pods).List(ctx, metav1.ListOptions{FieldSelector: "status.phase!=Succeeded,status.phase!=Failed"})
	if err != nil {
		return v, fmt.Errorf("pods: %w", err)
	}
	born, bound := map[string]bool{}, map[string]bool{}
	waiting := map[string]time.Time{}
	runnerOn := map[string]string{} // a runner pod's node, by pod name
	runnerReq := map[string]int64{} // the memory runner pods request, by node
	for i := range pods.Items {
		p := &pods.Items[i]
		if phase, _, _ := unstructured.NestedString(p.Object, "status", "phase"); phase == "Succeeded" || phase == "Failed" {
			continue
		}
		spec, _, _ := unstructured.NestedMap(p.Object, "spec")
		on, _ := spec["nodeName"].(string)
		l := p.GetLabels()
		isRunner := p.GetNamespace() == ns && l["hanzo.ai/runner"] != ""
		if j, ok := at[on]; ok {
			req := podRequest(spec)
			v.nodes[j].held = v.nodes[j].held.add(req)
			if isRunner {
				v.nodes[j].limits += podMemLimit(spec)
				runnerOn[p.GetName()] = on
				runnerReq[on] += req.mem
			} else {
				v.nodes[j].other += req.mem
			}
		}
		if isRunner {
			job := cmp.Or(l["batch.kubernetes.io/job-name"], l["job-name"])
			born[job] = true
			bound[job] = bound[job] || on != ""
			if on == "" {
				waiting[job] = p.GetCreationTimestamp().Time
			}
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
		r.born, r.bound, r.waiting = born[r.name], bound[r.name], waiting[r.name]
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
		// What every other pod on a node uses is the node's use less its runners'.
		// Without the runners' own readings, they are taken to use what they request.
		runnerUse := runnerReq
		if pm, err := k.dyn.Resource(k8s.PodMetrics).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: "hanzo.ai/runner"}); err == nil {
			runnerUse = map[string]int64{}
			for i := range pm.Items {
				containers, _, _ := unstructured.NestedSlice(pm.Items[i].Object, "containers")
				for _, c := range containers {
					m, _ := c.(map[string]any)
					u, _, _ := unstructured.NestedMap(m, "usage")
					runnerUse[runnerOn[pm.Items[i].GetName()]] += read(u, 0).mem
				}
			}
		}
		for j := range v.nodes {
			v.nodes[j].other = max(v.nodes[j].other, v.nodes[j].used.mem-runnerUse[v.nodes[j].name])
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

// podMemLimit is the memory a pod's microVM boots with: its containers' memory
// limits and the runtime's overhead.
func podMemLimit(spec map[string]any) int64 {
	var lim int64
	containers, _, _ := unstructured.NestedSlice(spec, "containers")
	for _, c := range containers {
		m, _ := c.(map[string]any)
		l, _, _ := unstructured.NestedMap(m, "resources", "limits")
		lim += read(l, 0).mem
	}
	overhead, _, _ := unstructured.NestedMap(spec, "overhead")
	return lim + read(overhead, 0).mem
}

// readRunner reads a runner Job: its org and uid, and its template's provider,
// priority, the architecture its job asked for, the node it is pinned to and
// its resources.
func readRunner(j *unstructured.Unstructured) runner {
	spec, _, _ := unstructured.NestedMap(j.Object, "spec", "template", "spec")
	r := runner{name: j.GetName(), provider: j.GetLabels()["hanzo.ai/runner"], org: j.GetLabels()["hanzo.ai/org"], uid: j.GetUID(), node: pinned(spec)}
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
// A workload with no runs asks the baseline and may burst to the baseline
// limit. One with runs asks the p90 of them with headroom: of each run's mean
// CPU, because CPU is shared by time and a parallel build's peak is only the
// idle cores it found — sized by its peak, every build would ratchet up to the
// whole node — and of each run's peak memory. Its CPU limit is four times its
// request, or the p90 of its CPU peaks with headroom, whichever is more. Its
// memory limit is twice its request, or the largest peak of the window with
// headroom, whichever is more: a workload whose label is shared by heavy and
// light jobs takes what its heaviest job took. No limit is below the baseline
// limit, and no memory limit below the largest peak with headroom; both are held
// to the LimitRange's max and the node's allocatable.
func size(runs []run, top shape, b bounds, headroom int64) (shape, amount) {
	up := func(v int64) int64 { return v * (100 + headroom) / 100 }
	mib := func(v int64) int64 { return (v + 1<<20 - 1) &^ (1<<20 - 1) }
	want := amount{baselineCPU, baselineMem, runnerDisk}
	floor := amount{baselineCPULimit, baselineMemLimit, runnerDiskLimit}
	burst := floor
	if len(runs) > 0 {
		cpu, peak, mem := make([]int64, len(runs)), make([]int64, len(runs)), make([]int64, len(runs))
		for i, r := range runs {
			cpu[i], peak[i], mem[i] = r.cpu, r.peak, r.mem
		}
		want.cpu = max(up(p90(cpu)), floorCPU)
		want.mem = mib(max(up(p90(mem)), floorMem))
		floor.mem = mib(max(floor.mem, up(slices.Max(mem))))
		burst.cpu = max(floor.cpu, 4*want.cpu, up(p90(peak)))
		burst.mem = max(floor.mem, mib(2*want.mem))
	}
	lim := burst.min(b.max).min(top.lim)
	req := want.max(b.min).min(lim).min(top.req)
	lim = lim.min(b.capped(req))
	return shape{req: req, lim: lim}, floor.max(req).min(lim)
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
// refuses one held below it.
func (pl placement) size(n node) (shape, amount, string, int) {
	top := shape{req: pl.room(n).sub(pl.overhead), lim: n.alloc.min(pl.bounds.pod.sub(pl.overhead))}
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
// does not fit on n now, or "". Its pod — the shape's requests and the
// runtime's overhead — must fit in what the node's room has left after every
// request already on it, and its memory also in what is left after what the
// node uses now: memory cannot be taken back from a process that holds it,
// while CPU is shared by time, so CPU usage only weighs in the score. Its
// microVM's memory — the limit and the overhead — must fit beside the other
// runners' in the node's room less every other pod's memory, because the
// microVM boots at it. Every quota that counts the runner must hold it too.
func (pl placement) fits(n node, sh shape, floor amount) string {
	pod := sh.req.add(pl.overhead)
	free := pl.room(n).sub(n.held)
	free.mem = min(free.mem, pl.room(n).mem-n.used.mem)
	if r := pod.over(free); r != "" {
		return "no room for " + r
	}
	if n.limits+sh.lim.mem+pl.overhead.mem > pl.limitRoom(n) {
		return "no room for memory limits"
	}
	if !(amount{floorCPU, floorMem, 0}).max(pl.bounds.min).within(sh.req) {
		return "too small for a runner"
	}
	if r := floor.over(sh.lim); r != "" {
		return "no quota left for limits." + r
	}
	c := charge{pods: 1, req: pod, lim: sh.lim.add(pl.overhead)}
	for _, q := range pl.quotas {
		if r := q.overflows(c); r != "" {
			return "quota " + q.name + " " + r
		}
	}
	return ""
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
// each node, when none has room now.
func (pl placement) place(nodes []node) (choice, error) {
	nodes = slices.SortedFunc(slices.Values(nodes), func(a, b node) int { return strings.Compare(a.name, b.name) })
	var best choice
	found, kind := false, false
	var why []string
	for _, n := range nodes {
		if !pl.matches(n) {
			continue
		}
		kind = true
		if r := pl.blocked(n); r != "" {
			why = append(why, n.name+": "+r)
			continue
		}
		sh, floor, clamped, runs := pl.size(n)
		if r := pl.fits(n, sh, floor); r != "" {
			why = append(why, n.name+": "+r)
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
	case !found:
		return choice{}, fmt.Errorf("%w: %s", errTooManyRunners, strings.Join(why, "; "))
	}
	return best, nil
}

// placement is the placement of a runner whose job asks nd, at this priority, in
// the cluster v reads.
func (v view) placement(nd need, priority string, p policy, runs map[string][]run) placement {
	selector := map[string]string{microVMNodeLabel: "true"}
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

// share says why a runner of org's job, by provider, at this priority, charging
// c, would hold more than its share of a quota that counts it, or "". Both
// shares count the runner being admitted.
//
// The forge's runners together may hold half of a quota — its pods, requests or
// limits — across every architecture and accelerator: halves held per lane
// would add up to the whole quota. The forge loses nothing when refused: it
// keeps the job queued and the queue loop starts it on a later tick. A refused
// GitHub job is delivered again only a few times, and GitHub fails it after a
// day. cloud's own train keeps forge jobs queued most of the day, so a forge
// drained first held every slot and no GitHub workflow ran.
//
// One org's runners may hold half of a quota's requests, so one org's backlog
// or heavy history cannot take the quota from the others.
func (v view) share(org, provider, priority string, c charge) string {
	for _, q := range v.quotas {
		if !q.counts(priority) {
			continue
		}
		var forge, mine charge
		for _, r := range v.runners {
			if !q.counts(r.priority) {
				continue
			}
			if forgeProvider(r.provider) {
				forge = forge.add(r.charge(v.runtime.overhead))
			}
			if r.org == org {
				mine = mine.add(r.charge(v.runtime.overhead))
			}
		}
		if forgeProvider(provider) {
			if r := q.half(forge.add(c)); r != "" {
				return "the forge would hold more than half of quota " + q.name + " " + r
			}
		}
		mine = mine.add(c)
		if r := (quota{hard: charge{pods: unbounded, req: q.hard.req, lim: boundless}}).half(mine); r != "" {
			return "org " + org + " would hold more than half of quota " + q.name + " " + r
		}
	}
	return ""
}

// room is how many runners of the baseline size the cluster could start now, in
// its nodes' room for requests and microVM memory and its quotas' pods,
// requests and limits — what admission would hold a baseline runner to. The
// queue loop asks the providers for that many; admission still decides each one.
func (v view) room(p policy) int {
	pl := v.placement(need{}, runnerPriorityClass, p, nil)
	pod := amount{baselineCPU, baselineMem, runnerDisk}.add(v.runtime.overhead)
	lim := amount{baselineCPULimit, baselineMemLimit, runnerDiskLimit}.min(v.bounds.max).add(v.runtime.overhead)
	count := func(free, each amount) int64 {
		return max(0, min(free.cpu/max(each.cpu, 1), free.mem/max(each.mem, 1), free.disk/max(each.disk, 1)))
	}
	var n int64
	for _, nd := range v.nodes {
		if pl.matches(nd) && pl.blocked(nd) == "" {
			free := pl.room(nd).sub(nd.held)
			free.mem = min(free.mem, pl.room(nd).mem-nd.used.mem)
			n += min(count(free, pod), max(0, (pl.limitRoom(nd)-nd.limits)/max(lim.mem, 1)))
		}
	}
	for _, q := range pl.quotas {
		n = min(n, max(0, q.hard.pods-q.used.pods), count(q.hard.req.sub(q.used.req), pod), count(q.hard.lim.sub(q.used.lim), lim))
	}
	return int(n)
}

// stranded is each runner whose pod has waited unbound for strandGrace by now,
// with the state of the node it is pinned to: gone, taking no pod, or Ready with
// no room for it. Its pod would wait until the Job's deadline, holding its place
// in the quota all the while.
func (v view) stranded(now time.Time) map[string]string {
	at := map[string]node{}
	for _, n := range v.nodes {
		at[n.name] = n
	}
	out := map[string]string{}
	for _, r := range v.runners {
		if !r.born || r.bound || r.node == "" || now.Sub(r.waiting) < strandGrace {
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

// reapStranded deletes every stranded runner — its registration Secret, then
// its Job, the one this view read and no later one of its name — so its job is
// queued for a runner again and the next pass places it on a node that takes it.
// The Secret goes first: a Job of the same name cannot be made while this one
// stands, so the Secret deleted is this runner's.
func reapStranded(s *cloud.Service[state], ctx context.Context, ns string, v view) {
	k := s.State.k8s
	uid := map[string]types.UID{}
	for _, r := range v.runners {
		uid[r.name] = r.uid
	}
	stranded := v.stranded(time.Now())
	background := metav1.DeletePropagationBackground
	for _, name := range slices.Sorted(maps.Keys(stranded)) {
		why := stranded[name]
		if err := k.dyn.Resource(secretsGVR).Namespace(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			s.Log.Error("runner queue: stranded runner's registration not deleted", "runner", name, "node", why, "err", err)
			continue
		}
		opts := metav1.DeleteOptions{PropagationPolicy: &background}
		if u := uid[name]; u != "" {
			opts.Preconditions = &metav1.Preconditions{UID: &u}
		}
		if err := k.dyn.Resource(jobsGVR).Namespace(ns).Delete(ctx, name, opts); err != nil && !apierrors.IsNotFound(err) {
			s.Log.Error("runner queue: stranded runner not deleted", "runner", name, "node", why, "err", err)
			continue
		}
		s.Log.Info("runner queue: runner stranded; deleted to place again", "runner", name, "node", why)
	}
}

// admitRunner decides where the runner for a job goes and what it asks for there, or
// refuses it: errTooManyRunners while no node and quota have room or the runner
// would take its forge's or its org's share past half (view.share), errNoNode
// when no node is of its architecture. work names the workload whose history
// sizes it (workload).
func admitRunner(s *cloud.Service[state], ctx context.Context, ns string, ev cloud.JobEvent, nd need, priority, work string) (choice, view, error) {
	v, err := s.State.k8s.readCluster(ctx, ns)
	if err != nil {
		return choice{}, v, fmt.Errorf("runner: read cluster capacity: %w", err)
	}
	p := runnerPolicy(ctx)
	runs := map[string][]run{}
	for _, n := range v.nodes {
		arch := n.labels["kubernetes.io/arch"]
		if _, ok := runs[arch]; ok || !nd.accepts(n) {
			continue
		}
		if runs[arch], err = s.State.store.runs(ctx, ev.Org, work, arch, p.window); err != nil {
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
	if why := v.share(ev.Org, ev.Provider, priority, charged); why != "" {
		return choice{}, v, fmt.Errorf("%w: %s", errTooManyRunners, why)
	}
	return c, v, nil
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
		stuck    = "a stranded runner or a half-made launch stays until its deadline"
		stale    = "a launch over a stale registration of the same name is refused"
	)
	return []grant{
		{"node.k8s.io", "runtimeclasses", "get", "", refused},
		{"", "nodes", "list", "", refused},
		{"", "pods", "list", "", refused},
		{"batch", "jobs", "list", ns, refused},
		{"", "resourcequotas", "list", ns, refused},
		{"", "limitranges", "list", ns, refused},
		{"batch", "jobs", "create", ns, refused},
		{"", "secrets", "create", ns, refused},
		{"batch", "jobs", "delete", ns, stuck},
		{"", "secrets", "delete", ns, stale},
		{k8s.NodeMetrics.Group, "nodes", "list", "", degraded},
		{k8s.PodMetrics.Group, "pods", "list", ns, degraded},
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
// and what is lost without it.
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
}

// workload names what a runner's usage is kept under: the provider, the
// repository and the labels it registers with, sorted and lower-cased. A runner
// takes whatever queued job its labels match, so it is the labels more than the
// repository that say what it will run; the repository keeps two projects that
// share labels apart.
func workload(provider, repo string, labels []string) string {
	if forgeProvider(provider) {
		provider = "forge"
	}
	ls := make([]string, len(labels))
	for i, l := range labels {
		ls[i] = strings.ToLower(l)
	}
	slices.Sort(ls)
	return provider + "/" + strings.ToLower(repo) + "/" + strings.Join(slices.Compact(ls), ",")
}
