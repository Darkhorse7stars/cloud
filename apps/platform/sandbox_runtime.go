package platform

import (
	"context"
	"fmt"
	"os"
	"strings"

	"hanzo.ai/cloud/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// sandbox_runtime.go — canonical zero-trust sandbox runtime and securityContext
// policy for CI runners and BuildKit / artifact build pods.
//
// Canonical multi-arch / multi-OS hardware hypervisor contract (zero QEMU):
//   - Linux (amd64 + arm64): native KVM microVM via Cloud Hypervisor (kata-clh / microvm).
//   - macOS (arm64 + x86_64): native Apple Virtualization.framework microVM.
//   - Windows (amd64 + arm64): native Hyper-V / WHPX microVM.
//   - visor (gVisor user-space kernel): fallback ONLY where hardware virtualization
//     is unavailable.
//   - Unprotected default container runtimes (runc) and QEMU-backed runtimes
//     (qemu, kata-qemu) are unconditionally refused for untrusted CI/build workloads.
const (
	// runnerRuntimeEnv overrides the RuntimeClass used by CI runner Jobs.
	runnerRuntimeEnv = "CLOUD_RUNNER_RUNTIME_CLASS"
	// buildRuntimeEnv overrides the RuntimeClass used by BuildKit & artifact Jobs.
	buildRuntimeEnv = "CLOUD_BUILD_RUNTIME_CLASS"

	// microVMRuntime is the primary Linux KVM microVM RuntimeClass (Cloud Hypervisor,
	// zero QEMU, virtio-fs capable, multi-arch amd64 + arm64).
	microVMRuntime = "kata-clh"
	// microVMAliasRuntime is the generic hardware microVM RuntimeClass alias.
	microVMAliasRuntime = "microvm"
	// fallbackVisorRuntime is the user-space kernel fallback for nodes without KVM.
	fallbackVisorRuntime = "visor"

	// runnerUID/runnerGID match the non-root "runner" user baked into git-runner images.
	runnerUID = int64(1001)
	runnerGID = int64(1001)

	// buildkitUID/buildkitGID match the non-root "user" baked into moby/buildkit:*-rootless.
	buildkitUID = int64(1000)
	buildkitGID = int64(1000)
)

// sandboxRuntimePreference is the microVM-first resolution order when no explicit
// override is configured. Hardware KVM microVMs always win over user-space visor.
var sandboxRuntimePreference = []string{
	microVMRuntime,
	microVMAliasRuntime,
	fallbackVisorRuntime,
}

// validateSandboxRuntime accepts only approved non-QEMU isolation runtimes and
// refuses unprotected runc, QEMU-backed runtimes, or unknown class names.
func validateSandboxRuntime(raw string) (string, error) {
	rc := strings.TrimSpace(raw)
	switch rc {
	case microVMRuntime, microVMAliasRuntime, fallbackVisorRuntime:
		return rc, nil
	case "", "runc", "default", "default-runc":
		return "", fmt.Errorf("sandbox runtime %q is not permitted: untrusted workloads require a microVM (%s/%s) or %s fallback", rc, microVMRuntime, microVMAliasRuntime, fallbackVisorRuntime)
	case "qemu", "kata-qemu":
		return "", fmt.Errorf("sandbox runtime %q is forbidden: QEMU is disallowed; use native KVM microVM (%s/%s)", rc, microVMRuntime, microVMAliasRuntime)
	default:
		return "", fmt.Errorf("sandbox runtime %q is not an approved isolation class (allowed: %s, %s, %s)", rc, microVMRuntime, microVMAliasRuntime, fallbackVisorRuntime)
	}
}

// defaultBuildRuntime returns the RuntimeClass stamped on rendered build pod specs
// before cluster-time resolution. Honors CLOUD_BUILD_RUNTIME_CLASS when valid and
// defaults to the primary KVM microVM class (kata-clh).
func defaultBuildRuntime() string {
	if raw := strings.TrimSpace(os.Getenv(buildRuntimeEnv)); raw != "" {
		if rc, err := validateSandboxRuntime(raw); err == nil {
			return rc
		}
	}
	return microVMRuntime
}

// resolveSandboxRuntime resolves the RuntimeClass for a CI runner or build pod
// against the cluster's installed RuntimeClasses, failing closed if none of the
// approved non-QEMU isolation classes is installed.
//
// When envVar is set, that exact class is validated against the allowlist and
// required to be installed on the cluster. When envVar is unset, the cluster is
// probed in microVM-first order (kata-clh -> microvm -> visor) so KVM microVMs
// are used automatically wherever available and visor-only clusters degrade
// cleanly without ever falling back to unprotected runc.
func resolveSandboxRuntime(ctx context.Context, k *k8sClient, envVar string) (string, error) {
	if raw := strings.TrimSpace(os.Getenv(envVar)); raw != "" {
		rc, err := validateSandboxRuntime(raw)
		if err != nil {
			return "", fmt.Errorf("%s: %w", envVar, err)
		}
		if _, err := k.dyn.Resource(k8s.RuntimeClasses).Get(ctx, rc, metav1.GetOptions{}); err != nil {
			return "", fmt.Errorf("cluster does not install configured RuntimeClass %q (%s): %w", rc, envVar, err)
		}
		return rc, nil
	}
	var lastErr error
	for _, rc := range sandboxRuntimePreference {
		if _, err := k.dyn.Resource(k8s.RuntimeClasses).Get(ctx, rc, metav1.GetOptions{}); err == nil {
			return rc, nil
		} else {
			lastErr = err
		}
	}
	return "", fmt.Errorf("cluster installs no approved sandbox RuntimeClass (%s); refusing unprotected default runtime: %w",
		strings.Join(sandboxRuntimePreference, ", "), lastErr)
}

// hardenedPodSecurityContext returns the zero-trust pod-level securityContext
// enforced on CI runners and build pods.
func hardenedPodSecurityContext(uid, gid int64, withFSGroup bool) map[string]any {
	sc := map[string]any{
		"runAsNonRoot":   true,
		"runAsUser":      uid,
		"runAsGroup":     gid,
		"seccompProfile": map[string]any{"type": "RuntimeDefault"},
	}
	if withFSGroup {
		sc["fsGroup"] = gid
	}
	return sc
}

// hardenedContainerSecurityContext returns the zero-trust container-level
// securityContext enforced on CI runner containers.
func hardenedContainerSecurityContext(uid, gid int64) map[string]any {
	return map[string]any{
		"privileged":               false,
		"allowPrivilegeEscalation": false,
		"runAsNonRoot":             true,
		"runAsUser":                uid,
		"runAsGroup":               gid,
		"capabilities":             map[string]any{"drop": []any{"ALL"}},
		"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
	}
}

// buildkitRootlessPodSecurityContext returns the pod-level securityContext for
// rootless BuildKit pods (moby/buildkit:*-rootless) running inside a mandatory
// non-QEMU isolation sandbox (kata-clh KVM microVM or visor fallback).
//
// Rootless BuildKit creates user and mount namespaces inside the microVM guest
// via rootlesskit + newuidmap, which requires seccompProfile Unconfined on the
// pod and buildkit container (verified by live kata-clh Cloud Hypervisor +
// virtiofs --xattr canary: buildctl-daemonless.sh debug workers -> Succeeded).
// Every non-buildkit container in the pod (forge-identity, crane push) keeps
// strict RuntimeDefault + allowPrivilegeEscalation=false + drop ALL.
func buildkitRootlessPodSecurityContext() map[string]any {
	return map[string]any{
		"runAsNonRoot":   true,
		"runAsUser":      buildkitUID,
		"runAsGroup":     buildkitGID,
		"seccompProfile": map[string]any{"type": "Unconfined"},
	}
}

// buildkitRootlessContainerSecurityContext returns the container-level
// securityContext for the moby/buildkit:*-rootless container ONLY inside a
// mandatory kata-clh / visor sandbox pod.
//
// privileged stays false and the process runs non-root as uid/gid 1000.
// allowPrivilegeEscalation and default capabilities are intentionally left
// unset so rootlesskit's newuidmap file capabilities function over virtiofs
// (--xattr) inside the KVM microVM (verified by live kata-clh canary).
func buildkitRootlessContainerSecurityContext() map[string]any {
	return map[string]any{
		"privileged":      false,
		"runAsNonRoot":    true,
		"runAsUser":       buildkitUID,
		"runAsGroup":      buildkitGID,
		"seccompProfile":  map[string]any{"type": "Unconfined"},
		"appArmorProfile": map[string]any{"type": "Unconfined"},
	}
}
