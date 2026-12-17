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

// rootlessContext is the securityContext of the container that runs buildkitd,
// on the estate lane, and the one relaxation of hardenedContainerSecurityContext in
// this package. A customer's solve never runs it (buildJobSpec).
// microVMOnly admits it inside the Kata microVM and nowhere else: there the
// guest kernel answers its syscalls and the VM is the boundary.
//
// moby/buildkit:*-rootless starts buildkitd under rootlesskit, which maps the
// sub-uid range with /usr/bin/newuidmap and newgidmap. In the image those carry
// file capabilities with the effective bit set (cap_setuid+ep, cap_setgid+ep).
//
//   - capabilities: drop ALL, add SETUID and SETGID. The kernel refuses to exec
//     a binary whose file capabilities exceed the bounding set, so drop ALL alone
//     fails at `fork/exec /usr/bin/newuidmap: operation not permitted`. Nothing
//     else is added: a new user namespace starts with a full bounding set of its
//     own, so buildkitd inside rootlesskit is not limited by this list, and the
//     image's setuid-root fusermount3 gains SETUID and SETGID and no more.
//   - allowPrivilegeEscalation true: no_new_privs strips those file capabilities
//     at exec.
//   - seccomp and AppArmor Unconfined: rootlesskit unshares user and mount
//     namespaces and mounts, which the runtime default profiles refuse a process
//     without CAP_SYS_ADMIN.
//
// It stays non-root (uid/gid 1000) and unprivileged.
func rootlessContext() map[string]any {
	return map[string]any{
		"appArmorProfile":          map[string]any{"type": "Unconfined"},
		"privileged":               false,
		"allowPrivilegeEscalation": true,
		"runAsNonRoot":             true,
		"runAsUser":                buildkitUID,
		"runAsGroup":               buildkitGID,
		"capabilities":             map[string]any{"drop": []any{"ALL"}, "add": []any{"SETUID", "SETGID"}},
		"seccompProfile":           map[string]any{"type": "Unconfined"},
	}
}

// processSandboxOff is buildkitd's flag to run RUN steps in its own PID
// namespace instead of a fresh one. The fresh one needs a new procfs mount, which
// the kernel refuses under the container's masked /proc; unmasking it takes
// procMount Unmasked, which the API admits only with hostUsers false, and these
// pods leave hostUsers at its default, true. So a RUN step can reach the solve's
// processes, which is why only an estate build, whose Dockerfile is the fabric's
// own, runs with it (buildJobSpec).
const processSandboxOff = "--oci-worker-no-process-sandbox"

// microVMOnly refuses a pod that relaxes any confinement unless it runs in the
// Kata microVM: runtimeClassName kata-clh on a node labelled as implementing it.
// A privileged container is refused everywhere, the microVM included, because a
// privileged Kata container is handed the host's devices.
func microVMOnly(pod map[string]any) error {
	sel, _ := pod["nodeSelector"].(map[string]any)
	inVM := pod["runtimeClassName"] == microVMRuntime && sel[microVMNodeLabel] == "true"
	relaxed := ""
	if sc, _ := pod["securityContext"].(map[string]any); unconfined(sc) {
		relaxed = "the pod"
	}
	for _, field := range []string{"initContainers", "containers"} {
		cs, _ := pod[field].([]any)
		for _, raw := range cs {
			c, _ := raw.(map[string]any)
			sc, _ := c["securityContext"].(map[string]any)
			if sc["privileged"] == true {
				return fmt.Errorf("container %v is privileged", c["name"])
			}
			if relaxed == "" && loose(sc) {
				relaxed = fmt.Sprintf("container %v", c["name"])
			}
		}
	}
	if relaxed != "" && !inVM {
		return fmt.Errorf("%s relaxes its confinement, which only the %s microVM may run (runtimeClassName %v, node label %s=%v)",
			relaxed, microVMRuntime, pod["runtimeClassName"], microVMNodeLabel, sel[microVMNodeLabel])
	}
	return nil
}

// unconfined reports a securityContext that sets seccomp or AppArmor Unconfined.
func unconfined(sc map[string]any) bool {
	for _, f := range []string{"seccompProfile", "appArmorProfile"} {
		if p, _ := sc[f].(map[string]any); p["type"] == "Unconfined" {
			return true
		}
	}
	return false
}

// loose reports a container securityContext that grants anything
// hardenedContainerSecurityContext withholds.
func loose(sc map[string]any) bool {
	if sc == nil || unconfined(sc) || sc["allowPrivilegeEscalation"] != false {
		return true
	}
	caps, _ := sc["capabilities"].(map[string]any)
	drop, _ := caps["drop"].([]any)
	add, _ := caps["add"].([]any)
	return len(drop) != 1 || drop[0] != "ALL" || len(add) > 0
}
