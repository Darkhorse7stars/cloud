package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hanzoai/cloud/k8s"
	"github.com/zap-proto/zip"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// WHERE A SANDBOX CAN RUN, and the answer when the one place it can is shut.
//
// A sandbox with a project disk can run on exactly one node: the one its
// local-path disk was made on. The scheduler knows that and waits — it has no
// other move — and the lease used to wait with it, for the full start budget,
// and then answer "not running after 5m0s" with the scheduler's tally of twenty
// nodes. Seen in production on 2026-11-27 (hanzo-inc/cloud#1143): "0/20 nodes are
// available: 3 node(s) didn't match PersistentVolume's node affinity, … 6
// node(s) were unschedulable, 7 node(s) had untolerated taint". The disk's node
// was in one of the last two groups, and no amount of waiting or autoscaling
// moves a disk.
//
// So the node is asked about directly, before the pod is made and while it
// waits, and the answer is one of three:
//
//	gone     the node no longer exists or the autoscaler is removing it. Its disk
//	         goes with it; the claim is made again and the sandbox starts cold
//	         on whichever node takes it.
//	shut     the node exists but takes no new pods: cordoned, not ready, or out
//	         of disk. The disk is the tenant's and is kept; the lease is refused
//	         AT ONCE with a typed, retryable reason instead of after five minutes.
//	open     nothing here explains a wait, and the start budget stands.
type nodeState int

const (
	nodeOpen nodeState = iota
	nodeShut
	nodeGone
)

// leaving are the taints an autoscaler puts on a node it has decided to remove.
// The node still answers a GET, but it is draining towards deletion and every
// local disk on it goes with it — waiting for it is waiting for a machine that
// will not take another pod.
var leaving = map[string]bool{
	"ToBeDeletedByClusterAutoscaler": true, // kubernetes/autoscaler
	"karpenter.sh/disrupted":         true, // karpenter v1
	"karpenter.sh/disruption":        true, // karpenter v0.3x
}

// codeUnplaced is the refusal's code: the one node this sandbox can run on is
// not taking pods. A client dispatches on it to retry later, where a bare 503
// reads as an outage.
const codeUnplaced = "sandbox_node_unavailable"

// unplaced is a sandbox the cluster cannot place, with the node that holds it
// and why. Moved means another node may take it — the disk's node is gone and
// the disk with it — and is what start reads to try once more.
type unplaced struct {
	Node  string
	Why   string
	Disk  bool
	Moved bool
}

func (u *unplaced) Error() string {
	what := "the node it was placed on"
	if u.Disk {
		what = "the node holding its disk"
	}
	if u.Node != "" {
		what += " (" + u.Node + ")"
	}
	return fmt.Sprintf("%s: %s %s; try again in a few minutes", codeUnplaced, what, u.Why)
}

// unavailable is a start's 503, carrying the typed reason when there is one.
func unavailable(err error, format string, args ...any) *zip.HTTPError {
	e := zip.Errorf(http.StatusServiceUnavailable, format, args...)
	var u *unplaced
	if errors.As(err, &u) {
		e.Code = codeUnplaced
		e.With(map[string]any{"node": u.Node, "retryable": true})
	}
	return e
}

// nodeOf asks the cluster about one node. ONLY A NOT-FOUND OR A REMOVAL COUNTS
// AS GONE: a node that is not ready or cordoned still holds its disk and may come
// back, and any other answer — no permission, a timeout — is no answer, so it
// reads open and the disk is kept. A claim released on a guess is a checkout
// deleted on a guess.
func (r *runtime) nodeOf(ctx context.Context, name string) (nodeState, string) {
	n, err := r.dyn.Resource(k8s.Nodes).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nodeGone, "no longer exists"
	}
	if err != nil {
		return nodeOpen, ""
	}
	if n.GetDeletionTimestamp() != nil {
		return nodeGone, "is being deleted"
	}
	taints, _, _ := unstructured.NestedSlice(n.Object, "spec", "taints")
	for _, raw := range taints {
		t, _ := raw.(map[string]any)
		if key, _ := t["key"].(string); leaving[key] {
			return nodeGone, "is being removed by the autoscaler"
		}
	}
	if off, _, _ := unstructured.NestedBool(n.Object, "spec", "unschedulable"); off {
		return nodeShut, "is cordoned"
	}
	// A node with no Ready condition at all has not reported yet, which is not
	// the same as reporting not ready; only an explicit False or Unknown shuts it.
	conds, _, _ := unstructured.NestedSlice(n.Object, "status", "conditions")
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		if c["type"] == "Ready" && c["status"] != "True" {
			return nodeShut, "is not ready"
		}
	}
	if n.GetLabels()[k8s.DiskLabel] == k8s.DiskPressure {
		// Every sandbox refuses a node under disk pressure (k8s.AvoidPressure), and
		// this disk can be used nowhere else, so the two together are a pod that
		// can never be placed until the guard lifts the label.
		return nodeShut, "is short of disk space"
	}
	return nodeOpen, ""
}

// diskHeld reports whether the scheduler refused a pod because of where its disk
// is — the one refusal that no other node, and no new node, can answer.
func diskHeld(obj *unstructured.Unstructured) (string, bool) {
	if node, _, _ := unstructured.NestedString(obj.Object, "spec", "nodeName"); node != "" {
		return "", false
	}
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		if c["type"] != "PodScheduled" || c["status"] != "False" {
			continue
		}
		msg, _ := c["message"].(string)
		if strings.Contains(msg, "PersistentVolume's node affinity") || strings.Contains(msg, "volume node affinity conflict") {
			return msg, true
		}
	}
	return "", false
}

// diskGrace is how long a pod the scheduler refuses for its disk is given while
// that disk's node reads open — room for a neighbour sandbox to end and free
// the node, and no more: the node is the only one that will ever do.
const diskGrace = 45 * time.Second

// nodeGrace is how long a pod placed on a node is waited for before the node
// itself is asked whether it is still there, and how often after that.
const nodeGrace = 30 * time.Second

// held is waitRunning's question for a pod that is not running yet: is it
// waiting on a node that will not take it? Nil means keep waiting.
func (r *runtime) held(ctx context.Context, m Sandbox, obj *unstructured.Unstructured, waited time.Duration) error {
	if msg, ok := diskHeld(obj); ok && m.Volume != "" {
		node := r.diskNode(ctx, m)
		if node == "" {
			if waited < diskGrace {
				return nil
			}
			return &unplaced{Disk: true, Why: "is not taking pods: " + msg}
		}
		switch state, why := r.nodeOf(ctx, node); {
		case state == nodeGone:
			return &unplaced{Node: node, Disk: true, Why: why, Moved: true}
		case state == nodeShut:
			return &unplaced{Node: node, Disk: true, Why: why}
		case waited >= diskGrace:
			return &unplaced{Node: node, Disk: true, Why: "is not taking this pod: " + msg}
		}
		return nil
	}
	node, _, _ := unstructured.NestedString(obj.Object, "spec", "nodeName")
	if node == "" || waited < nodeGrace {
		return nil
	}
	// The pod has a node and is still not running: ask whether that node is still
	// there. Never moved — a pod on a node that stopped answering may be running
	// there regardless, and a second copy elsewhere is not ours to start.
	if state, why := r.nodeOf(ctx, node); state != nodeOpen {
		return &unplaced{Node: node, Disk: m.Volume != "", Why: why}
	}
	return nil
}

// diskNode is the node a sandbox's disk was bound on, or "" when it was never
// bound or cannot be read.
func (r *runtime) diskNode(ctx context.Context, m Sandbox) string {
	pvc, err := r.dyn.Resource(k8s.Volumes).Namespace(r.ns).Get(ctx, m.Volume, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	return pvc.GetAnnotations()[annNode]
}

// podGone waits for a deleted pod to leave the apiserver, so its name can be
// used again. Only a pod that never reached a node is deleted this way, and the
// apiserver removes one of those at once — no kubelet has to agree.
func (r *runtime) podGone(ctx context.Context, name string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := r.pods().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("pod %s is still being deleted", name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
