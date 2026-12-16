package platform

import (
	"context"
	"fmt"
	"os"
	"strings"

	"hanzo.ai/cloud/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// All platform CI and build Jobs require the Kata Cloud Hypervisor class.
// Existing runtime settings are assertions. A stale setting must stop the
// launch instead of opting out of the required runtime.
const (
	runnerRuntimeEnv = "CLOUD_RUNNER_RUNTIME_CLASS"
	buildRuntimeEnv  = "CLOUD_BUILD_RUNTIME_CLASS"
	microVMRuntime   = "kata-clh"
	microVMNodeLabel = "hanzo.ai/kata-clh"

	// runnerUID/runnerGID match the non-root "runner" user baked into git-runner images.
	runnerUID = int64(1001)
	runnerGID = int64(1001)

	// buildkitUID/buildkitGID match the non-root "user" baked into moby/buildkit:*-rootless.
	buildkitUID = int64(1000)
	buildkitGID = int64(1000)
)

// resolveSandboxRuntime verifies the named handler before creating a Job.
// RuntimeClass alone cannot attest to how the node implements the handler.
// Require the provisioned node label as well and let scheduling fail closed.
func resolveSandboxRuntime(ctx context.Context, k *k8sClient, envVar string) (string, error) {
	if rc := strings.TrimSpace(os.Getenv(envVar)); rc != "" && rc != microVMRuntime {
		return "", fmt.Errorf("%s must be %q, refusing %q", envVar, microVMRuntime, rc)
	}
	rc, err := k.dyn.Resource(k8s.RuntimeClasses).Get(ctx, microVMRuntime, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("cannot verify required RuntimeClass %q: %w", microVMRuntime, err)
	}
	if rc == nil || rc.GetName() != microVMRuntime || rc.Object["handler"] != microVMRuntime || rc.GetDeletionTimestamp() != nil {
		return "", fmt.Errorf("required RuntimeClass %q is invalid, terminating, or has the wrong handler", microVMRuntime)
	}
	return microVMRuntime, nil
}

// hardenedPodSecurityContext returns the zero-trust pod-level securityContext
// enforced on CI runners and build pods.
func hardenedPodSecurityContext(uid, gid int64, withFSGroup bool) map[string]any {
	sc := map[string]any{
		"appArmorProfile": map[string]any{"type": "RuntimeDefault"},
		"runAsNonRoot":    true,
		"runAsUser":       uid,
		"runAsGroup":      gid,
		"seccompProfile":  map[string]any{"type": "RuntimeDefault"},
	}
	if withFSGroup {
		sc["fsGroup"] = gid
	}
	return sc
}

// hardenedContainerSecurityContext returns the zero-trust container-level
// securityContext enforced on CI runners, BuildKit, and their companion containers.
func hardenedContainerSecurityContext(uid, gid int64) map[string]any {
	return map[string]any{
		"appArmorProfile":          map[string]any{"type": "RuntimeDefault"},
		"privileged":               false,
		"allowPrivilegeEscalation": false,
		"runAsNonRoot":             true,
		"runAsUser":                uid,
		"runAsGroup":               gid,
		"capabilities":             map[string]any{"drop": []any{"ALL"}},
		"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
	}
}
