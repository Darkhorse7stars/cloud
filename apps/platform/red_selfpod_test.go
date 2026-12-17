package platform

import (
	"os"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// RED r2: the live hanzo-cloud pod runs hostNetwork: true and names itself to the
// process as CLOUD_POD_NAME (downward API metadata.name); it sets no POD_NAME. Under
// hostNetwork the container shares the node's UTS namespace, so os.Hostname() is the
// NODE ("van", "evo", "dgx"), never the pod. selfPod then asks the API for pod
// hanzo/<node>, which does not exist, and every estate build is refused.
func TestRedSelfPodReadsThePodNameTheDeploymentSets(t *testing.T) {
	const pod = "hanzo-cloud-69c88cc49-8s9mg"
	t.Setenv("POD_NAME", "")
	t.Setenv("CLOUD_POD_NAME", pod)
	host, _ := os.Hostname()
	if got := selfPod().name; got != pod {
		t.Errorf("selfPod().name = %q (this host's name %q); the pod is %q", got, host, pod)
	}

	const pulled = "ghcr.io/hanzo-inc/cloud@sha256:592c96c5e21b2c0ae43630b52e1bfa28111f41c0e466562674f8511f60bca5fb"
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": pod, "namespace": "hanzo"},
		"status":   map[string]any{"containerStatuses": []any{map[string]any{"name": "cloud", "imageID": pulled}}},
	}}
	keepDoor(t)
	door.Lock()
	door.image = ""
	door.Unlock()
	k := fakeK8s(live)
	k.self = self{name: selfPod().name, namespace: "hanzo"}
	if err := k.bindImage(t.Context()); err != nil {
		t.Errorf("the live pod's own image cannot be named, so every estate build is refused: %v", err)
	}
}
