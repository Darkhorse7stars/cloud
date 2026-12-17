package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/cloud/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// open is a LimitRange that declares nothing.
var open = bounds{max: boundless, pod: boundless, ratio: boundless}

// A runner's shape is its workload's history under the node's, the quota's and
// the LimitRange's ceilings: the CPU request from the p90 of its runs and the
// CPU limit from its request and its peaks, never below the baseline limit; the
// memory one figure, request and limit, from the largest peak of its runs, never
// below floorMem, and baselineMem with no runs; and the floor no quota may take
// the limits below.
func TestSize(t *testing.T) {
	top := shape{req: amount{16000, 100 * gi, 300 * gi}, lim: amount{20000, 128 * gi, 400 * gi}}
	ten := func(cpu, mem int64) []run {
		var rs []run
		for i := range 10 {
			rs = append(rs, run{cpu * int64(i+1), 2 * cpu * int64(i+1), mem})
		}
		return rs
	}
	base := amount{6000, 16 * gi, 80 * gi}
	var mixed []run
	for i := range 20 {
		r := run{100, 200, 900 * mi}
		if i == 5 || i == 12 {
			r = run{800, 1600, 30 * gi}
		}
		mixed = append(mixed, r)
	}
	for _, c := range []struct {
		name  string
		runs  []run
		top   shape
		b     bounds
		want  shape
		floor amount
	}{
		{"no history asks the baseline CPU and takes the baseline memory", nil, top, open,
			shape{amount{1500, 16 * gi, 10 * gi}, base}, base},
		{"p90 of mean CPU with headroom, a CPU limit four times it; light runs take the memory floor", ten(1000, 4*gi), top, open,
			shape{amount{11250, 8 * gi, 10 * gi}, amount{20000, 8 * gi, 80 * gi}}, amount{11250, 8 * gi, 80 * gi}},
		{"a CPU limit follows the peaks", []run{{1000, 12000, gi}}, top, open,
			shape{amount{1250, 8 * gi, 10 * gi}, amount{15000, 8 * gi, 80 * gi}}, amount{6000, 8 * gi, 80 * gi}},
		{"two heavy runs among eighteen light ones, a light one newest: the memory is the heaviest peak's", mixed, top, open,
			shape{amount{floorCPU, 38400 * mi, 10 * gi}, amount{6000, 38400 * mi, 80 * gi}}, amount{6000, 38400 * mi, 80 * gi}},
		{"an idle workload asks the CPU floor and takes the memory floor", []run{{50, 100, 64 * mi}}, top, open,
			shape{amount{floorCPU, floorMem, 10 * gi}, amount{6000, floorMem, 80 * gi}}, amount{6000, floorMem, 80 * gi}},
		{"a heavy workload takes its peak with headroom, above the baseline", []run{{4000, 8000, 20 * gi}}, top, open,
			shape{amount{5000, 25 * gi, 10 * gi}, amount{20000, 25 * gi, 80 * gi}}, amount{6000, 25 * gi, 80 * gi}},
		{"the LimitRange's max caps request and limit; the memory floor is the peak with half the headroom", []run{{20000, 30000, 40 * gi}}, top, bounds{max: amount{8000, 32 * gi, unbounded}, pod: boundless, ratio: boundless},
			shape{amount{8000, 32 * gi, 10 * gi}, amount{8000, 32 * gi, 80 * gi}}, amount{8000, 45 * gi, 80 * gi}},
		{"the node's room caps the CPU request, not the CPU limit", []run{{20000, 20000, 4 * gi}}, shape{req: amount{6000, 100 * gi, 300 * gi}, lim: top.lim}, open,
			shape{amount{6000, 8 * gi, 10 * gi}, amount{20000, 8 * gi, 80 * gi}}, amount{6000, 8 * gi, 80 * gi}},
		{"the node's room caps the memory, request and limit alike", nil, shape{req: amount{16000, 12 * gi, 300 * gi}, lim: top.lim}, open,
			shape{amount{1500, 12 * gi, 10 * gi}, amount{6000, 12 * gi, 80 * gi}}, amount{6000, 12 * gi, 80 * gi}},
		{"a node's room below the peak caps the memory, not its floor: the peak with half the headroom", []run{{1000, 1000, 20 * gi}}, shape{req: amount{16000, 12 * gi, 300 * gi}, lim: top.lim}, open,
			shape{amount{1250, 12 * gi, 10 * gi}, amount{6000, 12 * gi, 80 * gi}}, amount{6000, 23040 * mi, 80 * gi}},
		{"the LimitRange's min raises it", nil, top, bounds{min: amount{2000, 20 * gi, 0}, max: boundless, pod: boundless, ratio: boundless},
			shape{amount{2000, 20 * gi, 10 * gi}, amount{6000, 20 * gi, 80 * gi}}, amount{6000, 20 * gi, 80 * gi}},
		{"the LimitRange's ratio raises the CPU request to hold the floor; memory meets any ratio", nil, top, bounds{max: boundless, pod: boundless, ratio: amount{2000, 1000, unbounded}},
			shape{amount{3000, 16 * gi, 10 * gi}, base}, base},
		{"memory rounds up to a whole MiB", []run{{1000, 1000, 10000*mi + 1}}, top, open,
			shape{amount{1250, 12501 * mi, 10 * gi}, amount{6000, 12501 * mi, 80 * gi}}, amount{6000, 12501 * mi, 80 * gi}},
	} {
		got, floor := size(c.runs, c.top, c.b, 25)
		if got != c.want || floor != c.floor {
			t.Errorf("%s:\n got %+v floor %+v\nwant %+v floor %+v", c.name, got, floor, c.want, c.floor)
		}
		var peak int64
		for _, r := range c.runs {
			peak = max(peak, r.mem)
		}
		if got.req.mem != got.lim.mem || floor.mem < got.lim.mem || floor.mem <= peak {
			t.Errorf("%s: memory request %d, limit %d, floor %d, peak %d: want one figure, its floor above the peak", c.name, got.req.mem, got.lim.mem, floor.mem, peak)
		}
	}
}

// machine is a Ready microVM node of arch with cores and GiB, and its accelerator.
func machine(name, arch, accel string, cores, mem int64) node {
	return node{
		name:   name,
		labels: map[string]string{"kubernetes.io/arch": arch, microVMNodeLabel: "true"},
		accel:  accel,
		alloc:  amount{cores * 1000, mem * gi, 400 * gi},
	}
}

// with is n changed by f, sharing nothing with n.
func with(n node, f func(*node)) node {
	n.labels = maps.Clone(n.labels)
	n.taints = slices.Clone(n.taints)
	f(&n)
	return n
}

// The placement scorer: arch, accelerator, pressure, taints, room left, the
// reservation, live memory, overhead and the quota, on synthetic machines.
func TestPlace(t *testing.T) {
	base := func(nd need) placement {
		return placement{
			need: nd, selector: map[string]string{microVMNodeLabel: "true"}, tolerate: runnerTolerations(),
			bounds: open, runs: map[string][]run{}, policy: policy{reserve: 20, headroom: 25, window: 20},
		}
	}
	small, big := machine("a", "amd64", "", 16, 64), machine("b", "amd64", "", 32, 128)
	arm := machine("c", "arm64", "nvidia", 20, 128)
	for _, c := range []struct {
		name  string
		pl    placement
		nodes []node
		want  string // the node, or the refusal's sentinel and text
		err   error
	}{
		{"most room left wins", base(need{}), []node{small, big}, "b", nil},
		{"the architecture asked", base(need{arch: "arm64"}), []node{small, big, arm}, "c", nil},
		{"no node of the architecture is refused outright", base(need{arch: "arm64"}), []node{small, big}, "arch \"arm64\"", errNoNode},
		{"the disk guard's label", base(need{}), []node{small, with(big, func(n *node) {
			n.labels = map[string]string{"kubernetes.io/arch": "amd64", microVMNodeLabel: "true", k8s.DiskLabel: k8s.DiskPressure}
		})}, "a", nil},
		{"a pressure condition", base(need{}), []node{small, with(big, func(n *node) { n.down = "MemoryPressure" })}, "a", nil},
		{"a taint not tolerated", base(need{}), []node{small, with(big, func(n *node) { n.taints = []taint{{"dedicated", "db", "NoSchedule"}} })}, "a", nil},
		{"the no-ci taint is tolerated", base(need{}), []node{small, with(big, func(n *node) { n.taints = []taint{{"hanzo.ai/no-ci", "", "NoSchedule"}} })}, "b", nil},
		{"a soft taint loses to a comparable node", base(need{}), []node{with(big, func(n *node) { n.name = "a"; n.taints = []taint{{"x", "", "PreferNoSchedule"}} }), with(big, func(n *node) { n.name = "b"; n.alloc.cpu = 30000 })}, "b", nil},
		{"a node without the runtime's label", base(need{}), []node{small, with(big, func(n *node) { delete(n.labels, microVMNodeLabel) })}, "a", nil},
		{"a vendor's accelerator", base(need{accel: "nvidia"}), []node{machine("a", "arm64", "nvidia", 20, 128), machine("b", "amd64", "amd", 32, 128)}, "a", nil},
		{"any accelerator", base(need{accel: "gpu"}), []node{small, machine("b", "amd64", "amd", 32, 128)}, "b", nil},
		{"the accelerator outweighs a little more room", base(need{accel: "nvidia"}), []node{machine("a", "amd64", "", 32, 128), machine("b", "amd64", "nvidia", 24, 128)}, "b", nil},
		{"no node with the accelerator is no refusal", base(need{accel: "amd"}), []node{small, arm}, "c", nil},
		{"an idle accelerator loses to a comparable node", base(need{}), []node{machine("a", "amd64", "", 30, 128), machine("b", "amd64", "amd", 32, 128)}, "a", nil},
		{"memory in use is not free", base(need{}), []node{small, with(big, func(n *node) { n.used.mem = 102 * gi })}, "a", nil},
		{"CPU in use weighs in the score", base(need{}), []node{small, with(big, func(n *node) { n.used.cpu = 30000 })}, "a", nil},
		{"CPU in use does not refuse", base(need{}), []node{with(big, func(n *node) { n.used.cpu = 32000 })}, "b", nil},
		{"the reservation is kept: exactly full fits", base(need{}), []node{with(machine("a", "amd64", "", 10, 64), func(n *node) { n.held.cpu = 6500 })}, "a", nil},
		{"the reservation is kept: one millicore over", base(need{}), []node{with(machine("a", "amd64", "", 10, 64), func(n *node) { n.held.cpu = 6501 })}, "a: no room for cpu", errTooManyRunners},
		{"every node says why", base(need{}), []node{with(small, func(n *node) { n.down = "not Ready" }), with(big, func(n *node) { n.held.mem = 102 * gi })}, "a: not Ready; b: no room for memory", errTooManyRunners},
		{"the runtime's overhead is part of the pod", func() placement { p := base(need{}); p.overhead = amount{1000, 0, 0}; return p }(),
			[]node{with(machine("a", "amd64", "", 4, 64), func(n *node) { n.held.cpu = 1000 })}, "a: no room for cpu", errTooManyRunners},
		{"a full quota refuses", func() placement {
			p := base(need{})
			p.quotas = []quota{{name: "q", hard: charge{pods: 2, req: boundless, lim: boundless}, used: charge{pods: 2}}}
			return p
		}(), []node{big}, "quota q pods", errTooManyRunners},
		{"a tie goes to the first by name", base(need{}), []node{with(big, func(n *node) { n.name = "z" }), with(big, func(n *node) { n.name = "m" })}, "m", nil},
		{"microVM memory limits already on a node", base(need{}), []node{small, with(big, func(n *node) { n.limits = 90 * gi })}, "a", nil},
		{"other pods' memory sizes the microVM to what they leave", base(need{}), []node{with(big, func(n *node) { n.other = 90 * gi })}, "b", nil},
		{"other pods leave less than the least runner", base(need{}), []node{with(big, func(n *node) { n.other = 96 * gi })}, "b: too small for a runner", errTooManyRunners},
		{"the request is the whole microVM: room for a small request is no room", base(need{}), []node{with(small, func(n *node) { n.held.mem = 40 * gi })}, "a: no room for memory: 16Gi asked, 11468Mi free", errTooManyRunners},
		{"a GPU node's taint is not tolerated", base(need{accel: "nvidia"}), []node{small, with(machine("b", "amd64", "nvidia", 32, 128), func(n *node) { n.taints = []taint{{"nvidia.com/gpu", "", "NoSchedule"}} })}, "a", nil},
	} {
		got, err := c.pl.place(c.nodes)
		if c.err != nil {
			if !errors.Is(err, c.err) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %v, want %v naming %q", c.name, err, c.err, c.want)
			}
			continue
		}
		if err != nil || got.node != c.want {
			t.Errorf("%s: %q, %v; want %s", c.name, got.node, err, c.want)
		}
	}
}

// A workload's history sizes it per architecture; a request is held to half of
// the quota's requests, and a limit to what the quota's limits have left, down
// to its floor and no further.
func TestPlaceSizesPerArchitectureUnderTheQuota(t *testing.T) {
	pl := placement{
		selector: map[string]string{microVMNodeLabel: "true"}, bounds: open, overhead: amount{500, 0, 0},
		runs:   map[string][]run{"amd64": {{12000, 20000, 16*gi - mi}}, "arm64": {{2000, 4000, 2 * gi}}},
		policy: policy{reserve: 20, headroom: 0},
	}
	amd := []node{machine("amd", "amd64", "", 32, 128)}
	// With no headroom the memory is still above the peak: 16Gi for 1Mi less.
	c, err := pl.place(amd)
	if err != nil || c.shape.req.cpu != 12000 || c.shape.lim.cpu != 32000 || c.shape.req.mem != 16*gi || c.shape.lim.mem != 16*gi || c.runs != 1 || c.clamped != "" {
		t.Fatalf("amd64: %+v, %v", c, err)
	}
	c, err = pl.place([]node{machine("arm", "arm64", "", 32, 128)})
	if err != nil || c.shape.req.cpu != 2000 || c.shape.req.mem != floorMem || c.shape.lim.mem != floorMem {
		t.Fatalf("arm64: %+v, %v", c, err)
	}
	pl.quotas = []quota{{name: "q", hard: charge{pods: unbounded, req: amount{8000, unbounded, unbounded}, lim: boundless}}}
	if c, err = pl.place(amd); err != nil || c.shape.req.cpu != 3500 {
		t.Fatalf("under a quota of 8 cores with 0.5 of overhead: %+v, %v; want half of it less the overhead, 3.5 cores", c, err)
	}
	// 28 of the quota's cores of limits left: the 32-core limit is held to them
	// less the overhead, above its 12-core floor, and says so.
	pl.quotas = []quota{{name: "q", hard: charge{pods: unbounded, req: boundless, lim: amount{60000, 60 * gi, unbounded}}, used: charge{lim: amount{32000, 32 * gi, 0}}}}
	if c, err = pl.place(amd); err != nil || c.shape.lim.cpu != 27500 || c.shape.lim.mem != 16*gi || c.clamped != "q limits.cpu" {
		t.Fatalf("with 28 cores of the quota's limits left: %+v, %v; want a CPU limit of 27.5, clamped by q", c, err)
	}
	// 9.5 cores left is below the floor: the runner waits rather than boot small.
	pl.quotas[0].used.lim.cpu = 50000
	if _, err = pl.place(amd); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "no quota left for limits.cpu") {
		t.Fatalf("with 9.5 cores of the quota's limits left for a 12-core floor: %v", err)
	}
	// Memory is never held below the microVM's size: 15Gi of the quota's memory
	// limits left refuses a 16Gi runner.
	pl.quotas[0].used.lim = amount{0, 45 * gi, 0}
	if _, err = pl.place(amd); !errors.Is(err, errTooManyRunners) || !strings.Contains(err.Error(), "no quota left for limits.memory") {
		t.Fatalf("with 15Gi of the quota's memory limits left for a 16Gi runner: %v", err)
	}
	// A Pod LimitRange's max counts the overhead too.
	pl.quotas, pl.bounds.pod = nil, amount{6000, unbounded, unbounded}
	if c, err = pl.place(amd); err != nil || c.shape.req.cpu != 5500 || c.shape.lim.cpu != 5500 {
		t.Fatalf("under a Pod max of 6 cores with 0.5 of overhead: %+v, %v; want 5.5 cores", c, err)
	}
}

// The quota arithmetic: which quotas count a runner, what overflows them, and
// when the forge holds its half.
func TestQuota(t *testing.T) {
	ci := []scope{{name: "PriorityClass", op: "In", values: []string{"hanzo-ci", "hanzo-besteffort"}}}
	for _, c := range []struct {
		scopes   []scope
		priority string
		covers   bool
	}{
		{nil, "hanzo-ci", true},
		{nil, "hanzo-deploy", true},
		{ci, "hanzo-ci", true},
		{ci, "hanzo-deploy", false},
		{[]scope{{name: "PriorityClass", op: "NotIn", values: []string{"hanzo-deploy"}}}, "hanzo-deploy", false},
		{[]scope{{name: "PriorityClass"}}, "hanzo-ci", true},
		// The deadline is the Job's, not the pod's: a runner pod is NotTerminating.
		{[]scope{{name: "Terminating"}}, "hanzo-ci", false},
		{[]scope{{name: "NotTerminating"}}, "hanzo-ci", true},
		{[]scope{{name: "NotBestEffort"}}, "hanzo-ci", true},
		{[]scope{{name: "BestEffort"}}, "hanzo-ci", false},
		{[]scope{{name: "Terminating", op: "DoesNotExist"}}, "hanzo-ci", true},
	} {
		if got := (quota{scopes: c.scopes}).covers(c.priority); got != c.covers {
			t.Errorf("%+v covers %s: %v, want %v", c.scopes, c.priority, got, c.covers)
		}
	}
	// A deploy runner is held to the quota that holds hanzo-ci.
	for _, c := range []struct {
		scopes   []scope
		priority string
		counts   bool
	}{
		{ci, "hanzo-deploy", true},
		{ci, "hanzo-ci", true},
		{[]scope{{name: "PriorityClass", op: "In", values: []string{"hanzo-besteffort"}}}, "hanzo-deploy", false},
		{[]scope{{name: "PriorityClass", op: "In", values: []string{"hanzo-besteffort"}}}, "hanzo-ci", false},
	} {
		if got := (quota{scopes: c.scopes}).counts(c.priority); got != c.counts {
			t.Errorf("%+v counts %s: %v, want %v", c.scopes, c.priority, got, c.counts)
		}
	}

	q := quota{hard: charge{pods: 4, req: amount{12000, 24 * gi, unbounded}, lim: amount{32000, 72 * gi, unbounded}}}
	pod := charge{pods: 1, req: amount{2500, 2 * gi, 10 * gi}, lim: amount{9000, 32 * gi, 80 * gi}}
	for _, c := range []struct {
		used charge
		want string
	}{
		{charge{}, ""},
		{charge{pods: 3, req: amount{9500, 22 * gi, 0}, lim: amount{23000, 40 * gi, 0}}, ""},
		{charge{pods: 4}, "pods"},
		{charge{pods: 1, req: amount{10000, 0, 0}}, "requests.cpu"},
		{charge{pods: 1, req: amount{0, 23 * gi, 0}}, "requests.memory"},
		{charge{pods: 1, lim: amount{0, 41 * gi, 0}}, "limits.memory"},
	} {
		q.used = c.used
		if got := q.overflows(pod); got != c.want {
			t.Errorf("used %+v: overflows %q, want %q", c.used, got, c.want)
		}
	}

	// A half counts the runner being admitted: held past half refuses. A group
	// holding none is never refused, whatever its first runner's size.
	lim := amount{128000, 224 * gi, unbounded}
	one := charge{pods: 1}
	for _, c := range []struct {
		hard, held, c charge
		half          string
	}{
		{charge{pods: 6, req: boundless, lim: boundless}, charge{pods: 2}, one, ""},
		{charge{pods: 6, req: boundless, lim: boundless}, charge{pods: 3}, one, "pods"},
		{charge{pods: 4, req: boundless, lim: boundless}, charge{pods: 2}, one, "pods"},
		{charge{pods: 1, req: boundless, lim: boundless}, charge{}, one, ""},
		{charge{pods: unbounded, req: amount{12000, unbounded, unbounded}, lim: boundless}, charge{pods: 1, req: amount{3000, 0, 0}}, charge{pods: 1, req: amount{3000, 0, 0}}, ""},
		{charge{pods: unbounded, req: amount{12000, unbounded, unbounded}, lim: boundless}, charge{pods: 1, req: amount{3000, 0, 0}}, charge{pods: 1, req: amount{3001, 0, 0}}, "requests.cpu"},
		{charge{pods: unbounded, req: amount{12000, unbounded, unbounded}, lim: boundless}, charge{}, charge{pods: 1, req: amount{12000, 0, 0}}, ""},
		{charge{pods: unbounded, req: amount{12000, 24 * gi, unbounded}, lim: boundless}, charge{pods: 1, req: amount{2000, 6 * gi, 0}}, charge{pods: 1, req: amount{3000, 7 * gi, 0}}, "requests.memory"},
		{charge{pods: unbounded, req: boundless, lim: boundless}, charge{pods: 98, req: amount{98000, 98 * gi, 0}}, charge{pods: 1, req: amount{1000, gi, 0}}, ""},
		{charge{pods: unbounded, req: boundless, lim: lim}, charge{pods: 2, lim: amount{14000, 75 * gi, 0}}, charge{pods: 1, lim: amount{7000, 37 * gi, 0}}, ""},
		{charge{pods: unbounded, req: boundless, lim: lim}, charge{pods: 2, lim: amount{14000, 75 * gi, 0}}, charge{pods: 1, lim: amount{7000, 38 * gi, 0}}, "limits.memory"},
		{charge{pods: unbounded, req: boundless, lim: lim}, charge{pods: 2, lim: amount{60000, 0, 0}}, charge{pods: 1, lim: amount{4001, 0, 0}}, "limits.cpu"},
	} {
		if got := (quota{hard: c.hard}).half(c.held, c.c); got != c.half {
			t.Errorf("hard %+v held %+v admitting %+v: half %q, want %q", c.hard, c.held, c.c, got, c.half)
		}
	}
}

// What readCluster makes of the objects a cluster serves: allocatable, every
// pod's requests on its node (the largest init container, the runtime overhead),
// a runner pinned and not yet bound held on its node, a runner whose pod is not
// made yet charged to the quota, the LimitRange, and live usage.
func TestReadCluster(t *testing.T) {
	ns := "hanzo"
	serving := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "web", "namespace": "tenant-acme"},
		"spec": map[string]any{
			"nodeName":       "evo",
			"containers":     []any{map[string]any{"name": "web", "resources": map[string]any{"requests": map[string]any{"cpu": "2", "memory": "4Gi"}}}},
			"initContainers": []any{map[string]any{"name": "migrate", "resources": map[string]any{"requests": map[string]any{"cpu": "3", "memory": "1Gi"}}}},
			"overhead":       map[string]any{"cpu": "250m", "memory": "32Mi"},
		},
		"status": map[string]any{"phase": "Running"},
	}}
	done := serving.DeepCopy()
	done.SetName("done")
	_ = unstructured.SetNestedField(done.Object, "Succeeded", "status", "phase")
	runnerJob := func(name, node, cpu, priority string) *unstructured.Unstructured {
		pod := map[string]any{
			"priorityClassName": priority,
			"nodeSelector":      map[string]any{"kubernetes.io/arch": "amd64"},
			"containers": []any{map[string]any{"name": "runner", "resources": map[string]any{
				"requests": map[string]any{"cpu": cpu, "memory": "2Gi", "ephemeral-storage": "10Gi"},
				"limits":   map[string]any{"cpu": "8", "memory": "32Gi", "ephemeral-storage": "80Gi"},
			}}},
		}
		pin(pod, node)
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "batch/v1", "kind": "Job",
			"metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "labels": map[string]any{"hanzo.ai/managed-by": "platform", "hanzo.ai/runner": "forge"}},
			"spec":     map[string]any{"template": map[string]any{"spec": pod}},
		}}
	}
	boundPod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "runner-b-x", "namespace": ns, "labels": map[string]any{"hanzo.ai/runner": "forge", "job-name": "runner-b", "batch.kubernetes.io/controller-uid": "uid-runner-b"}},
		"spec": map[string]any{"nodeName": "evo", "overhead": map[string]any{"cpu": "1"}, "containers": []any{map[string]any{"name": "runner",
			"resources": map[string]any{"requests": map[string]any{"cpu": "4", "memory": "2Gi", "ephemeral-storage": "10Gi"}}}}},
		"status": map[string]any{"phase": "Running"},
	}}
	// runner-d is a deploy runner, made and waiting for evo: the quota's scope does
	// not name it, so its status does not count it, and readCluster does.
	pendingPod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "runner-d-x", "namespace": ns, "labels": map[string]any{"hanzo.ai/runner": "github", "job-name": "runner-d", "controller-uid": "uid-runner-d"},
			"creationTimestamp": time.Now().UTC().Format(time.RFC3339)},
		"spec":   map[string]any{"containers": []any{map[string]any{"name": "runner"}}},
		"status": map[string]any{"phase": "Pending"},
	}}
	// A pod of a former Job named runner-a, still going: its controller is not the
	// runner-a there is now, whose pod is not made yet.
	formerPod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "runner-a-old", "namespace": ns, "labels": map[string]any{"hanzo.ai/runner": "forge", "job-name": "runner-a", "controller-uid": "uid-former"}},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": "runner"}}},
		"status":   map[string]any{"phase": "Pending"},
	}}
	q := runnerQuota(map[string]any{"pods": "8", "requests.cpu": "12", "requests.memory": "24Gi"})
	ciOnly(q)
	_ = unstructured.SetNestedStringMap(q.Object, map[string]string{"pods": "1", "requests.cpu": "5", "requests.memory": "2Gi"}, "status", "used")
	lr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "LimitRange", "metadata": map[string]any{"name": "lr", "namespace": ns},
		"spec": map[string]any{"limits": []any{
			map[string]any{"type": "Container", "max": map[string]any{"cpu": "32", "memory": "56Gi"}, "min": map[string]any{"cpu": "100m"}, "maxLimitRequestRatio": map[string]any{"memory": "8"}},
			map[string]any{"type": "Container", "max": map[string]any{"cpu": "8"}},
			map[string]any{"type": "Pod", "max": map[string]any{"memory": "60Gi"}},
		}},
	}}
	rc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass", "metadata": map[string]any{"name": microVMRuntime}, "handler": microVMRuntime,
		"overhead":   map[string]any{"podFixed": map[string]any{"cpu": "1", "memory": "32Mi"}},
		"scheduling": map[string]any{"nodeSelector": map[string]any{microVMNodeLabel: "true"}, "tolerations": []any{map[string]any{"key": "dedicated", "operator": "Equal", "value": "ci-runner", "effect": "NoSchedule"}}},
	}}
	usage := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "metrics.k8s.io/v1beta1", "kind": "NodeMetrics", "metadata": map[string]any{"name": "evo"},
		"usage": map[string]any{"cpu": "9500m", "memory": "40Gi"},
	}}
	objs := append(lanNodes(), serving, done, runnerJob("runner-a", "dgx", "1500m", "hanzo-ci"), runnerJob("runner-b", "evo", "4", "hanzo-ci"),
		runnerJob("runner-d", "evo", "1500m", "hanzo-deploy"), boundPod, pendingPod, formerPod, q, lr, rc)
	k := fakeK8sRaw(objs...)
	// The fake files an object under the resource its kind guesses (nodemetrics);
	// the metrics API serves NodeMetrics as nodes.
	if err := k.dyn.(*dynamicfake.FakeDynamicClient).Tracker().Create(k8s.NodeMetrics, usage, ""); err != nil {
		t.Fatal(err)
	}
	v, err := k.readCluster(context.Background(), ns)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]node{}
	for _, n := range v.nodes {
		by[n.name] = n
	}
	// evo: web (3 of init, 4Gi of containers, with overhead), runner-b's bound pod
	// and runner-d, pinned to it and not bound, with the runtime's overhead.
	if got, want := by["evo"].held, (amount{3250 + 5000 + 2500, 4*gi + 32*mi + 2*gi + 2*gi + 32*mi, 20 * gi}); got != want {
		t.Errorf("evo held %+v, want %+v", got, want)
	}
	// dgx: runner-a, pinned and not bound, with the runtime's overhead.
	if got, want := by["dgx"].held, (amount{2500, 2*gi + 32*mi, 10 * gi}); got != want {
		t.Errorf("dgx held %+v, want %+v", got, want)
	}
	if !v.metrics || by["evo"].used != (amount{9500, 40 * gi, 0}) || by["dgx"].used != (amount{}) {
		t.Errorf("usage: metrics %v, evo %+v, dgx %+v", v.metrics, by["evo"].used, by["dgx"].used)
	}
	if by["evo"].alloc != (amount{29000, 98 * gi, 400 * gi}) || by["evo"].accel != "amd" || by["van"].labels[k8s.DiskLabel] != k8s.DiskPressure {
		t.Errorf("evo %+v van %+v", by["evo"], by["van"])
	}
	// The microVM memory each node holds: runner-d's limit pinned to evo, and
	// runner-b's bound pod, which declares no limit, at its request; runner-a's on
	// dgx; and every other pod's memory, which on evo is what it uses less the
	// memory.max of the microVMs on it, runner-b's 2Gi.
	if by["evo"].limits != 34*gi+32*mi || by["dgx"].limits != 32*gi+32*mi || by["evo"].other != 38*gi || by["dgx"].other != 0 {
		t.Errorf("limits evo %d dgx %d, other evo %d dgx %d", by["evo"].limits, by["dgx"].limits, by["evo"].other, by["dgx"].other)
	}
	if len(v.runners) != 3 {
		t.Fatalf("runners %+v", v.runners)
	}
	if got := v.stranded(time.Now()); len(got) != 0 {
		t.Errorf("stranded %v: runner-d has waited a moment", got)
	}
	// The quota's own count, runner-a, whose pod is not made yet, and runner-d,
	// whose pod the quota's scope does not hold.
	if len(v.quotas) != 1 {
		t.Fatalf("quotas %+v", v.quotas)
	}
	one := charge{pods: 1, req: amount{2500, 2*gi + 32*mi, 10 * gi}, lim: amount{9000, 32*gi + 32*mi, 80 * gi}}
	if got, want := v.quotas[0].used, (charge{pods: 1, req: amount{5000, 2 * gi, 0}}).add(one).add(one); got != want {
		t.Errorf("quota used %+v, want %+v", got, want)
	}
	if got, want := v.quotas[0].hard, (charge{pods: 8, req: amount{12000, 24 * gi, unbounded}, lim: boundless}); got != want {
		t.Errorf("quota hard %+v, want %+v", got, want)
	}
	if v.bounds.max != (amount{8000, 56 * gi, unbounded}) || v.bounds.pod != (amount{unbounded, 60 * gi, unbounded}) ||
		v.bounds.min != (amount{100, 0, 0}) || v.bounds.ratio != (amount{unbounded, 8000, unbounded}) {
		t.Errorf("bounds %+v", v.bounds)
	}
	if v.runtime.overhead != (amount{1000, 32 * mi, 0}) || len(v.runtime.tolerate) != 1 || v.runtime.selector[microVMNodeLabel] != "true" {
		t.Errorf("runtime %+v", v.runtime)
	}
}

// Without metrics.k8s.io placement goes by requests alone; without the nodes it
// does not go at all.
func TestReadClusterDegradesOnlyWithoutMetrics(t *testing.T) {
	k := fakeK8sRaw(append(lanNodes(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass", "metadata": map[string]any{"name": microVMRuntime}, "handler": microVMRuntime,
	}})...)
	fake := k.dyn.(*dynamicfake.FakeDynamicClient)
	fake.PrependReactor("list", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return a.GetResource().Group == k8s.NodeMetrics.Group, nil, apierrors.NewNotFound(k8s.NodeMetrics.GroupResource(), "")
	})
	v, err := k.readCluster(context.Background(), "hanzo")
	if err != nil || v.metrics || len(v.nodes) != 3 {
		t.Fatalf("no metrics API: %v, metrics %v, %d nodes", err, v.metrics, len(v.nodes))
	}
	fake.PrependReactor("list", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return a.GetResource().Group == "", nil, apierrors.NewForbidden(k8s.Nodes.GroupResource(), "", errors.New("no grant"))
	})
	if _, err := k.readCluster(context.Background(), "hanzo"); err == nil || !strings.Contains(err.Error(), "nodes") {
		t.Fatalf("nodes unreadable: %v, want the read to fail", err)
	}
}

// How many runners of the least size the queue loop asks for: the nodes' room,
// held to the quota; and, when there is none, why.
func TestViewRoom(t *testing.T) {
	sel := map[string]string{microVMNodeLabel: "true"}
	v := view{
		nodes:   []node{machine("a", "amd64", "", 10, 64), machine("b", "arm64", "", 20, 128), with(machine("c", "amd64", "", 56, 64), func(n *node) { n.down = "DiskPressure" })},
		runtime: runtimeClass{selector: sel},
		bounds:  open,
	}
	// a: 8 cores of room, five runners by their CPU requests, six 8Gi microVMs in
	// its 51.2Gi; b: 16 cores, ten runners, twelve microVMs; c is under pressure.
	if got, why := v.room(policy{reserve: 20}); got != 15 || why != "" {
		t.Fatalf("room %d (%q), want 15", got, why)
	}
	v.quotas = []quota{{name: "q", scopes: []scope{{name: "PriorityClass", op: "In", values: []string{"hanzo-ci"}}},
		hard: charge{pods: 8, req: boundless, lim: boundless}, used: charge{pods: 3}}}
	if got, _ := v.room(policy{reserve: 20}); got != 5 {
		t.Fatalf("room under a quota of 8 pods with 3 used: %d, want 5", got)
	}
	// Every runner is at least floorMem, limit and request: 36Gi of limits holds four.
	v.quotas[0].hard.lim = amount{unbounded, 36 * gi, unbounded}
	if got, _ := v.room(policy{reserve: 20}); got != 4 {
		t.Fatalf("room under 36Gi of memory limits: %d, want 4", got)
	}
	// None: each node and each quota says why.
	v.nodes[0].limits, v.nodes[1].held.mem, v.quotas[0].used.pods = 48*gi, 100*gi, 8
	want := "a: no room for memory limits: 8Gi asked, 3276Mi free; b: no room for memory: 8Gi asked, 2457Mi free; c: DiskPressure; quota q pods: 1 asked, 0 free"
	if got, why := v.room(policy{reserve: 20}); got != 0 || why != want {
		t.Fatalf("room %d, why %q; want 0, %q", got, why, want)
	}
}

// A runner whose pod has waited unbound for strandGrace is stranded, whatever
// its node: gone, taking no pod, or Ready without room for it, or none at all —
// a runner made without admission, which the scheduler places where it finds a
// request's room; so is one whose Job has had no pod for strandGrace. One bound,
// or waiting less than the grace, is not.
func TestStranded(t *testing.T) {
	now := time.Now()
	long, brief := now.Add(-strandGrace-time.Second), now.Add(-time.Minute)
	v := view{
		nodes: []node{
			machine("evo", "amd64", "", 29, 98),
			with(machine("van", "amd64", "", 56, 64), func(n *node) { n.labels[k8s.DiskLabel] = k8s.DiskPressure }),
			with(machine("dgx", "arm64", "", 20, 128), func(n *node) { n.taints = []taint{{"x", "", "NoSchedule"}} }),
			with(machine("flap", "amd64", "", 20, 128), func(n *node) { n.down = "not Ready" }),
		},
		runners: []runner{
			{name: "on-van", born: true, node: "van", waiting: long, uid: "u1"},
			{name: "gone", born: true, node: "old", waiting: long},
			{name: "no-room", born: true, node: "evo", waiting: long},
			{name: "fresh", born: true, node: "evo", waiting: brief},
			{name: "flapped", born: true, node: "flap", waiting: brief},
			{name: "bound", born: true, bound: true, node: "van", waiting: long},
			{name: "unborn", node: "van", created: brief},
			{name: "no-pod", node: "evo", created: long},
			{name: "tolerates", born: true, node: "dgx", waiting: long, tolerate: []toleration{{key: "x", op: "Exists"}}},
			{name: "untolerated", born: true, node: "dgx", waiting: long},
			{name: "unplaced", born: true, waiting: long},
			{name: "unplaced-fresh", born: true, waiting: brief},
			{name: "unplaced-bound", born: true, bound: true, waiting: long},
		},
	}
	want := map[string]string{"on-van": "van: disk pressure", "gone": "old: gone", "no-room": "evo: no room",
		"tolerates": "dgx: no room", "untolerated": "dgx: taint x", "no-pod": "no pod made", "unplaced": "placed on no node"}
	if got := v.stranded(now); !maps.Equal(got, want) {
		t.Fatalf("stranded %v, want %v", got, want)
	}
	// The queue loop deletes a stranded runner's Job, and only that: its
	// registration Secret is the Job's dependent, which the garbage collector
	// deletes after it, so a Job that stays keeps it.
	obj := func(kind, name string) *unstructured.Unstructured {
		api := map[string]string{"Job": "batch/v1", "Secret": "v1"}[kind]
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api, "kind": kind,
			"metadata": map[string]any{"name": name, "namespace": "hanzo", "labels": map[string]any{"hanzo.ai/managed-by": "platform", "hanzo.ai/runner": "forge"}},
		}}
	}
	s := clusterService(t, nil, obj("Job", "on-van"), obj("Secret", "on-van"), obj("Job", "fresh"), obj("Secret", "fresh"))
	reapStranded(s, context.Background(), "hanzo", v)
	for _, c := range []struct {
		gvr  schema.GroupVersionResource
		name string
		kept bool
	}{{jobsGVR, "on-van", false}, {secretsGVR, "on-van", true}, {jobsGVR, "fresh", true}, {secretsGVR, "fresh", true}} {
		_, err := s.State.k8s.dyn.Resource(c.gvr).Namespace("hanzo").Get(context.Background(), c.name, metav1.GetOptions{})
		if kept := err == nil; kept != c.kept {
			t.Errorf("%s %s kept %v, want %v", c.gvr.Resource, c.name, kept, c.kept)
		}
	}
}

// A runner whose pod waits in CreateContainerConfigError — its registration
// Secret gone — is stranded once its Job is strandGrace old, and its pod too:
// one the kubelet took late has its own grace. A runner whose pod ran and ended,
// its Job's status a moment behind, had a pod.
func TestARunnerPodsStateDecidesStranded(t *testing.T) {
	ns := "hanzo"
	old := time.Now().Add(-strandGrace - time.Minute)
	job := func(name string) *unstructured.Unstructured {
		pod := map[string]any{"priorityClassName": runnerPriorityClass, "containers": []any{map[string]any{"name": "runner"}}}
		pin(pod, "evo")
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "batch/v1", "kind": "Job",
			"metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "creationTimestamp": old.UTC().Format(time.RFC3339),
				"labels": map[string]any{"hanzo.ai/managed-by": "platform", "hanzo.ai/runner": "forge"}},
			"spec": map[string]any{"template": map[string]any{"spec": pod}},
		}}
	}
	pod := func(name, phase string, status map[string]any) *unstructured.Unstructured {
		status["phase"] = phase
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": name + "-x", "namespace": ns, "labels": map[string]any{"hanzo.ai/runner": "forge", "batch.kubernetes.io/controller-uid": "uid-" + name}},
			"spec":     map[string]any{"nodeName": "evo", "containers": []any{map[string]any{"name": "runner"}}},
			"status":   status,
		}}
	}
	stuck := map[string]any{"initContainerStatuses": []any{map[string]any{"name": "register",
		"state": map[string]any{"waiting": map[string]any{"reason": "CreateContainerConfigError"}}}}}
	oom := map[string]any{"containerStatuses": []any{map[string]any{"name": "runner",
		"state": map[string]any{"terminated": map[string]any{"reason": "OOMKilled", "exitCode": int64(137)}}}}}
	late := maps.Clone(stuck)
	late["startTime"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	objs := append(lanNodes(), kataClass(), job("stuck"), pod("stuck", "Pending", stuck), job("ended"), pod("ended", "Failed", oom),
		job("running"), pod("running", "Running", map[string]any{}), job("late"), pod("late", "Pending", late))
	k := fakeK8sRaw(objs...)
	v, err := k.readCluster(context.Background(), ns)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.stranded(time.Now()), map[string]string{"stuck": "CreateContainerConfigError"}; !maps.Equal(got, want) {
		t.Fatalf("stranded %v, want %v", got, want)
	}
}

// A runner namespace no quota holds runners in is named once at start: the
// nodes are then all that bounds them.
func TestTheBootSaysWhenNoQuotaHoldsRunners(t *testing.T) {
	for _, c := range []struct {
		objs []runtime.Object
		warn bool
	}{
		{append(lanNodes(), liveLimits(), kataClass()), true},
		{append(lanNodes(), liveQuota(), liveLimits(), kataClass()), false},
	} {
		s := clusterService(t, nil, c.objs...)
		var buf bytes.Buffer
		s.Log = luxlog.New("test").Output(&buf)
		checkRunnerGrants(s, context.Background())
		if got := strings.Count(buf.String(), `{"level":"warn","namespace":"hanzo","priorityClass":"hanzo-ci"`); got != map[bool]int{true: 1, false: 0}[c.warn] {
			t.Fatalf("with a quota %v: warned %d times\n%s", !c.warn, got, buf.String())
		}
	}
}

// Each runner read the process is not granted is named.
func TestMissingGrants(t *testing.T) {
	k := fakeK8sRaw()
	k.dyn.(*dynamicfake.FakeDynamicClient).PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		obj := a.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		attrs, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "resourceAttributes")
		denied := attrs["resource"] == "limitranges" || attrs["group"] == "metrics.k8s.io" && attrs["resource"] == "nodes" ||
			attrs["group"] == "metrics.k8s.io" && attrs["resource"] == "pods" && attrs["namespace"] == ""
		_ = unstructured.SetNestedField(obj.Object, !denied, "status", "allowed")
		return true, obj, nil
	})
	missing, err := k.missingGrants(context.Background(), "hanzo")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, g := range missing {
		got = append(got, g.String())
	}
	// The pod metrics of every namespace are asked apart from the runner
	// namespace's: placement counts each other pod at its own use.
	if want := []string{"list limitranges.core in hanzo", "list nodes.metrics.k8s.io in every namespace", "list pods.metrics.k8s.io in every namespace"}; !slices.Equal(got, want) {
		t.Fatalf("missing %v, want %v", got, want)
	}
	// Every call a runner's life takes is asked too: its Job and Secret made, the
	// Job read and deleted when a launch fails, it is spent or it is stranded. The
	// Secret goes with its Job, so platform never deletes one.
	asked := map[string]bool{}
	for _, g := range runnerGrants("hanzo") {
		asked[g.verb+" "+g.resource] = true
	}
	for _, w := range []string{"create jobs", "get jobs", "delete jobs", "create secrets", "list runtimeclasses"} {
		if !asked[w] {
			t.Errorf("the grant check does not ask %s", w)
		}
	}
	if asked["delete secrets"] {
		t.Error("the grant check asks delete secrets, which platform never does")
	}
}

func TestRunnerAccel(t *testing.T) {
	for _, c := range []struct {
		labels []string
		want   string
	}{
		{[]string{"linux-amd64"}, ""},
		{[]string{"cuda-linux-arm64"}, "nvidia"},
		{[]string{"Linux-ARM64-CUDA"}, "nvidia"},
		{[]string{"rocm-linux-amd64"}, "amd"},
		{[]string{"gpu-linux-amd64"}, "gpu"},
		{[]string{"gpu", "cuda-linux-arm64"}, "nvidia"},
		{[]string{"gpus-linux-amd64"}, ""},
		{[]string{"linux-amd64-gpu_build"}, ""},
	} {
		if got := runnerAccel(c.labels); got != c.want {
			t.Errorf("%v: %q, want %q", c.labels, got, c.want)
		}
	}
}

// A workload is a pool: a runner takes its owner's oldest job its labels cover,
// from any of the owner's repositories, so two repositories of one owner and
// label set are one workload, and two owners, or two label sets, are two.
func TestWorkload(t *testing.T) {
	if a, b := workload("factory", "Hanzo-Inc/Cloud", []string{"Linux-AMD64", "release", "release"}), workload("forge", "hanzo-inc/platform", []string{"release", "linux-amd64"}); a != b || a != "forge/hanzo-inc/linux-amd64,release" {
		t.Fatalf("%q and %q, want one workload", a, b)
	}
	for _, other := range []string{
		workload("forge", "hanzoai/cloud", []string{"linux-amd64", "release"}),
		workload("forge", "hanzo-inc/cloud", []string{"linux-amd64"}),
		workload("github", "hanzo-inc/cloud", []string{"linux-amd64", "release"}),
	} {
		if other == "forge/hanzo-inc/linux-amd64,release" {
			t.Errorf("%q is another pool's workload", other)
		}
	}
}

// The sampler records a run once, when its pod ends, with its mean CPU and its
// peaks held to its limits, and follows no pod that carries no workload. A run
// it saw only part of is recorded only when it was killed for memory, as is one
// killed before its first reading.
func TestFold(t *testing.T) {
	seen := map[string]*trace{}
	a := sampled{name: "a", org: "hanzo", workload: "w", arch: "amd64", running: true}
	legacy := sampled{name: "old", running: true}
	if got := fold(seen, []sampled{a, legacy}, map[string]amount{"a": {1000, 1 * gi, 0}, "old": {9000, 9 * gi, 0}}); len(got) != 0 {
		t.Fatalf("pass 1 recorded %+v", got)
	}
	// A pass the metrics server has no reading for adds nothing and ends nothing.
	if got := fold(seen, []sampled{a}, map[string]amount{}); len(got) != 0 {
		t.Fatalf("pass 2 recorded %+v", got)
	}
	if got := fold(seen, []sampled{a}, map[string]amount{"a": {3000, 2 * gi, 0}}); len(got) != 0 {
		t.Fatalf("pass 3 recorded %+v", got)
	}
	a.running = false
	got := fold(seen, []sampled{a}, map[string]amount{"a": {9999, 9 * gi, 0}})
	want := record{org: "hanzo", workload: "w", arch: "amd64", pod: "a", cpu: 2000, cpuPeak: 3000, mem: 2 * gi, samples: 2}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("finished: %+v, want %+v", got, want)
	}
	// The pod is listed until its Job's TTL takes it.
	if got := fold(seen, []sampled{a}, nil); len(got) != 0 {
		t.Fatalf("recorded twice while listed: %+v", got)
	}
	if got := fold(seen, nil, nil); len(got) != 0 || len(seen) != 0 {
		t.Fatalf("recorded twice: %+v, seen %v", got, seen)
	}
	// A pod killed for memory peaked at its limit, whatever the samples showed.
	c := sampled{name: "c", org: "hanzo", workload: "w", arch: "amd64", running: true}
	fold(seen, []sampled{c}, map[string]amount{"c": {1000, 2 * gi, 0}})
	c.running, c.oom = false, 24*gi+32*mi
	if got := fold(seen, []sampled{c}, nil); len(got) != 1 || got[0].mem != 24*gi+32*mi {
		t.Fatalf("killed for memory: %+v, want its limit as its peak", got)
	}
	// A pod that is gone is recorded as finished.
	b := sampled{name: "b", org: "hanzo", workload: "w", arch: "arm64", running: true}
	fold(seen, []sampled{b}, map[string]amount{"b": {500, gi, 0}})
	if got := fold(seen, nil, nil); len(got) != 1 || got[0].pod != "b" {
		t.Fatalf("gone: %+v", got)
	}
	// Killed for memory before the metrics server read it once: a run at its
	// limit, with the CPU it asked.
	early := sampled{name: "e", org: "hanzo", workload: "w", arch: "amd64", oom: 24*gi + 32*mi, req: amount{1500, 1536 * mi, 0}}
	want = record{org: "hanzo", workload: "w", arch: "amd64", pod: "e", cpu: 1500, cpuPeak: 1500, mem: 24*gi + 32*mi}
	if got := fold(seen, []sampled{early}, nil); len(got) != 1 || got[0] != want {
		t.Fatalf("killed before its first reading: %+v, want %+v", got, want)
	}
	if got := fold(seen, []sampled{early}, nil); len(got) != 0 {
		t.Fatalf("an early kill recorded twice: %+v", got)
	}
	fold(seen, nil, nil)
	// A reading past the pod's limits counts at them.
	over := sampled{name: "o", org: "hanzo", workload: "w", arch: "amd64", running: true, lim: amount{4000, 8 * gi, 0}}
	fold(seen, []sampled{over}, map[string]amount{"o": {9000, 12 * gi, 0}})
	if got := fold(seen, nil, nil); len(got) != 1 || got[0].cpu != 4000 || got[0].cpuPeak != 4000 || got[0].mem != 8*gi {
		t.Fatalf("over its limits: %+v, want them", got)
	}
	// A run that started before this replica sampled is not recorded: its early
	// peak was never read. Killed for memory, it peaked at its limit all the same.
	part := sampled{name: "p", org: "hanzo", workload: "w", arch: "amd64", running: true, partial: true}
	fold(seen, []sampled{part}, map[string]amount{"p": {1000, gi, 0}})
	part.running = false
	if got := fold(seen, []sampled{part}, nil); len(got) != 0 {
		t.Fatalf("a run seen in part: %+v", got)
	}
	fold(seen, nil, nil)
	killed := sampled{name: "k", org: "hanzo", workload: "w", arch: "amd64", running: true, partial: true}
	fold(seen, []sampled{killed}, map[string]amount{"k": {1000, gi, 0}})
	killed.running, killed.oom = false, 24*gi+32*mi
	if got := fold(seen, []sampled{killed}, nil); len(got) != 1 || got[0].mem != 24*gi+32*mi {
		t.Fatalf("a run seen in part, killed for memory: %+v, want its limit", got)
	}
}

// A container the kubelet terminated OOMKilled, now or before a restart, was
// killed at its containers' memory limit, which a peak is read against: not
// the runtime's overhead beside it. Exit 137 alone is any SIGKILL —
// preemption, the Job's deadline — and is not.
func TestKilledAt(t *testing.T) {
	pod := func(state string, terminated map[string]any) map[string]any {
		return map[string]any{
			"spec": map[string]any{
				"containers": []any{map[string]any{"name": "runner", "resources": map[string]any{"limits": map[string]any{"memory": "24Gi"}}}},
				"overhead":   map[string]any{"memory": "6Gi"},
			},
			"status": map[string]any{"containerStatuses": []any{map[string]any{"name": "runner", state: map[string]any{"terminated": terminated}}}},
		}
	}
	for _, c := range []struct {
		name string
		pod  map[string]any
		want int64
	}{
		{"OOMKilled", pod("state", map[string]any{"reason": "OOMKilled", "exitCode": int64(137)}), 24 * gi},
		{"SIGKILL, not for memory", pod("state", map[string]any{"reason": "Error", "exitCode": int64(137)}), 0},
		{"killed before a restart", pod("lastState", map[string]any{"reason": "OOMKilled", "exitCode": int64(137)}), 24 * gi},
		{"a failed build", pod("state", map[string]any{"reason": "Error", "exitCode": int64(1)}), 0},
		{"finished", pod("state", map[string]any{"reason": "Completed", "exitCode": int64(0)}), 0},
		{"running", map[string]any{"status": map[string]any{}}, 0},
	} {
		if got := killedAt(c.pod); got != c.want {
			t.Errorf("%s: killed at %d, want %d", c.name, got, c.want)
		}
	}
}

// The table keeps one row per pod, answers a workload's newest runs on one
// architecture first, none that ended before the time asked, and keeps only the
// newest usageKept of them.
func TestRunnerUsageStore(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	rec := func(pod, arch string, cpu int64, at int64) {
		t.Helper()
		if err := st.recordRun(ctx, record{org: "hanzo", workload: "w", arch: arch, pod: pod, cpu: cpu, cpuPeak: cpu, mem: cpu * mi}, time.Unix(at, 0)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range usageKept + 5 {
		rec(fmt.Sprintf("p%03d", i), "amd64", int64(i+1), int64(1000+i))
	}
	rec("p204", "amd64", 999999, 999999) // the same pod again changes nothing
	rec("arm", "arm64", 7, 5000)
	runs, err := st.runs(ctx, "hanzo", "w", "amd64", 3, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 || runs[0] != (run{usageKept + 5, usageKept + 5, (usageKept + 5) * mi}) || runs[2].cpu != usageKept+3 {
		t.Fatalf("newest three: %+v", runs)
	}
	all, err := st.runs(ctx, "hanzo", "w", "amd64", 1000, time.Time{})
	if err != nil || len(all) != usageKept || all[len(all)-1].cpu != 6 {
		t.Fatalf("kept %d (oldest %+v), %v; want the newest %d", len(all), all[len(all)-1], err, usageKept)
	}
	if other, err := st.runs(ctx, "acme", "w", "amd64", 10, time.Time{}); err != nil || len(other) != 0 {
		t.Fatalf("another org read %d runs, %v", len(other), err)
	}
	if arm, err := st.runs(ctx, "hanzo", "w", "arm64", 10, time.Time{}); err != nil || len(arm) != 1 || arm[0].cpu != 7 {
		t.Fatalf("arm64: %+v, %v", arm, err)
	}
	if recent, err := st.runs(ctx, "hanzo", "w", "amd64", 1000, time.Unix(1000+usageKept+3, 0)); err != nil || len(recent) != 2 || recent[1].cpu != usageKept+4 {
		t.Fatalf("runs that ended at or after the last two: %+v, %v", recent, err)
	}
}

// A quota that bounds nothing a runner pod is charged — services and configmaps
// alone — does not silence the warning.
func TestAQuotaThatBoundsNoRunnerKeepsTheWarning(t *testing.T) {
	plain := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ResourceQuota",
		"metadata": map[string]any{"name": "object-counts", "namespace": "hanzo"},
		"spec":     map[string]any{"hard": map[string]any{"services": "10", "configmaps": "50"}},
	}}
	s := clusterService(t, nil, append(lanNodes(), runtime.Object(plain), liveLimits(), kataClass())...)
	var buf bytes.Buffer
	s.Log = luxlog.New("test").Output(&buf)
	checkRunnerGrants(s, context.Background())
	if strings.Count(buf.String(), "no resource quota holds runners") != 1 {
		t.Fatalf("a quota of services and configmaps alone silenced the warning\n%s", buf.String())
	}
}
