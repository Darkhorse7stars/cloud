package platform

import (
	"context"
	"fmt"
	"os"
	"slices"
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
//     without CAP_SYS_ADMIN. Inside kata-clh neither is enforced today, so every
//     RuntimeDefault in these pods is inert: the shim runs
//     disable_guest_seccomp=true (Seccomp: 0 in a RuntimeDefault companion,
//     probed) until universe's kata-seccomp.toml reaches dgx and van, and the
//     guest kernel has no AppArmor to enforce.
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
// namespace instead of a fresh one. A fresh one needs a new procfs mount, which
// the kernel refuses under the container's masked /proc. Unmasking takes procMount
// Unmasked, which the API admits only with hostUsers false, and the kubelet
// refuses hostUsers false on kata-clh: containerd advertises user namespaces for
// its runc handlers only (node status runtimeHandlers: kata-clh userNamespaces
// false on dgx and van; "RuntimeClass handler kata-clh does not support user
// namespaces", probed). So the sandbox stays off.
//
// What a RUN step reaches with it off: not buildkitd or anything outside
// rootlesskit, whose capabilities it lacks or whose user namespace it is not in
// (EPERM on their /proc/<pid>/environ and root, probed). It does share the PID
// namespace, user and capabilities of every other RUN step of the solve, so it
// can read their /proc/<pid>/environ and /proc/<pid>/root (a sibling's
// --mount=type=secret under /run/secrets) and kill them. Only an estate build,
// whose Dockerfile is the fabric's own, runs with it (buildJobSpec).
const processSandboxOff = "--oci-worker-no-process-sandbox"

// microVMClasses are the RuntimeClasses whose handler is a Kata one, by name. A
// pod names its class, not the handler, so this guard and the cluster's admission
// policy (universe infra/k8s/zt/runtime-isolation-admission.yaml, variable
// microVM) both match the name; universe declares exactly these two, each with
// the handler of its own name. readCluster counts the same classes by handler.
var microVMClasses = map[string]bool{"kata-clh": true, "kata-fc": true}

// rootlessCaps is everything a container may add, and only inside a microVM: the
// file capabilities of rootlesskit's newuidmap and newgidmap (rootlessContext).
var rootlessCaps = map[string]bool{"SETUID": true, "SETGID": true}

// microVMOnly refuses, with a reason a person can act on, a pod the cluster's
// admission policy refuses (universe infra/k8s/zt/runtime-isolation-admission.yaml).
// The policy is the fence; this is the early refusal at the two create sites
// (createBuildJob, the runner create). They state one rule:
//
//   - On every runtime, never: a privileged container, a host namespace (PID,
//     network, IPC), a hostPath volume, root (uid or gid 0, runAsNonRoot
//     false), a Localhost seccomp or AppArmor profile, a procMount other than
//     Default, a pod-level profile other than RuntimeDefault, a container that
//     does not drop ALL capabilities or leaves allowPrivilegeEscalation unset,
//     or an added capability other than SETUID and SETGID.
//   - Off a Kata class, every container keeps what
//     hardenedContainerSecurityContext sets.
//   - In one, a container may also run seccomp and AppArmor Unconfined, allow
//     privilege escalation, and add SETUID and SETGID. Nothing more.
//
// The microVM is where the guest kernel answers the relaxed syscalls. It is no
// licence for host reach, so the first list holds inside it too: a privileged
// Kata container is handed the host's devices, and a hostPath is the host's disk.
func microVMOnly(pod map[string]any) error {
	for _, f := range []string{"hostPID", "hostNetwork", "hostIPC"} {
		if pod[f] == true {
			return fmt.Errorf("the pod sets %s, which no runtime may", f)
		}
	}
	vols, _ := pod["volumes"].([]any)
	for _, raw := range vols {
		if v, _ := raw.(map[string]any); v["hostPath"] != nil {
			return fmt.Errorf("volume %v is a hostPath, which no runtime may mount", v["name"])
		}
	}
	sc, _ := pod["securityContext"].(map[string]any)
	if sc["runAsNonRoot"] != true || zero(sc["runAsUser"]) || zero(sc["runAsGroup"]) || zero(sc["fsGroup"]) || anyZero(sc["supplementalGroups"]) {
		return fmt.Errorf("the pod may run as root: it must set runAsNonRoot true and no uid or gid 0")
	}
	for _, f := range []string{"seccompProfile", "appArmorProfile"} {
		if t := profile(sc, f); t != "RuntimeDefault" {
			return fmt.Errorf("the pod's %s is %q; it must be RuntimeDefault, and only a container may relax it", f, t)
		}
	}
	class, _ := pod["runtimeClassName"].(string)
	for _, field := range []string{"initContainers", "containers", "ephemeralContainers"} {
		cs, _ := pod[field].([]any)
		for _, raw := range cs {
			c, _ := raw.(map[string]any)
			sc, _ := c["securityContext"].(map[string]any)
			never, inVM := relaxes(sc)
			switch {
			case never != "":
				return fmt.Errorf("container %v %s, which no runtime may run", c["name"], never)
			case inVM != "" && !microVMClasses[class]:
				return fmt.Errorf("container %v %s, which only a Kata microVM (%s) may run; runtimeClassName is %q",
					c["name"], inVM, microVMRuntime, class)
			}
		}
	}
	return nil
}

// relaxes reports what a container's securityContext relaxes: never is refused on
// every runtime, inVM everywhere but a Kata class. Empty means fully confined.
func relaxes(sc map[string]any) (never, inVM string) {
	if sc == nil {
		return "sets no securityContext", ""
	}
	if sc["privileged"] == true {
		return "is privileged", ""
	}
	if sc["runAsNonRoot"] == false || zero(sc["runAsUser"]) || zero(sc["runAsGroup"]) {
		return "may run as root", ""
	}
	note := func(why string) {
		if inVM == "" {
			inVM = why
		}
	}
	for _, f := range []string{"seccompProfile", "appArmorProfile"} {
		switch t := profile(sc, f); t {
		case "", "RuntimeDefault":
		case "Unconfined":
			note("sets " + f + " Unconfined")
		default:
			return "sets " + f + " " + t, ""
		}
	}
	if pm, _ := sc["procMount"].(string); pm != "" && pm != "Default" {
		return "sets procMount " + pm, ""
	}
	caps, _ := sc["capabilities"].(map[string]any)
	if drop, _ := caps["drop"].([]any); !slices.Contains(drop, any("ALL")) {
		return "does not drop ALL capabilities", ""
	}
	add, _ := caps["add"].([]any)
	for _, a := range add {
		if s, _ := a.(string); !rootlessCaps[s] {
			return fmt.Sprintf("adds capability %v", a), ""
		}
		note(fmt.Sprintf("adds capability %v", a))
	}
	switch sc["allowPrivilegeEscalation"] {
	case false:
	case true:
		note("allows privilege escalation")
	default:
		return "leaves allowPrivilegeEscalation unset", ""
	}
	return "", inVM
}

// profile is the type of a securityContext's seccomp or AppArmor profile, "" when unset.
func profile(sc map[string]any, field string) string {
	p, _ := sc[field].(map[string]any)
	t, _ := p["type"].(string)
	return t
}

// zero reports a uid or gid that is set to 0, whatever integer type carries it.
func zero(v any) bool {
	switch n := v.(type) {
	case int:
		return n == 0
	case int32:
		return n == 0
	case int64:
		return n == 0
	case float64:
		return n == 0
	}
	return false
}

func anyZero(v any) bool {
	switch ids := v.(type) {
	case []any:
		return slices.ContainsFunc(ids, zero)
	case []int64:
		return slices.Contains(ids, 0)
	}
	return false
}
