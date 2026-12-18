package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"hanzo.ai/cloud/k8s"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utiljson "k8s.io/apimachinery/pkg/util/json"
)

// All platform CI and build Jobs require a qualified KVM microVM RuntimeClass
// (legacy kata-clh by default during node rollout, or canonical kvm backed by
// hanzo-kvm / hanzo-container once RuntimeClass/kvm is installed).
// Existing runtime settings are assertions. A stale setting must stop the
// launch instead of opting out of the required runtime.
const (
	runnerRuntimeEnv       = "CLOUD_RUNNER_RUNTIME_CLASS"
	legacyRunnerRuntimeEnv = "RUNNER_RUNTIME"
	buildRuntimeEnv        = "CLOUD_BUILD_RUNTIME_CLASS"
	microVMRuntime         = "kata-clh"
	microVMNodeLabel       = "hanzo.ai/kata-clh"
	kvmRuntime             = "kvm"
	kvmNodeLabel           = "hanzo.ai/kvm"

	// runnerUID/runnerGID match the non-root "runner" user baked into git-runner images.
	runnerUID = int64(1001)
	runnerGID = int64(1001)

	// buildkitUID/buildkitGID match the non-root "user" baked into moby/buildkit:*-rootless.
	buildkitUID = int64(1000)
	buildkitGID = int64(1000)
)

// microVMNodeLabelFor returns the converged node qualification label paired
// with rc ("hanzo.ai/kvm" for kvm, "hanzo.ai/kata-clh" for kata-clh).
func microVMNodeLabelFor(rc string) string {
	if rc == kvmRuntime {
		return kvmNodeLabel
	}
	return microVMNodeLabel
}

// desiredSandboxRuntime resolves the requested microVM RuntimeClass from envVar
// (and RUNNER_RUNTIME as an alias for CLOUD_RUNNER_RUNTIME_CLASS). Empty selects
// kata-clh for backward compatibility during node rollout; "kvm" opts into the
// canonical KVM microVM RuntimeClass. Any other value is refused fail-closed.
func desiredSandboxRuntime(envVar string) (string, error) {
	selected := strings.TrimSpace(os.Getenv(envVar))
	source := envVar
	if envVar == runnerRuntimeEnv {
		if alt := strings.TrimSpace(os.Getenv(legacyRunnerRuntimeEnv)); alt != "" {
			if selected != "" && selected != alt {
				return "", fmt.Errorf("%s=%q conflicts with %s=%q", envVar, selected, legacyRunnerRuntimeEnv, alt)
			}
			if selected == "" {
				selected = alt
				source = legacyRunnerRuntimeEnv
			}
		}
	}
	switch selected {
	case "", microVMRuntime:
		return microVMRuntime, nil
	case kvmRuntime:
		return kvmRuntime, nil
	default:
		return "", fmt.Errorf("%s must be %q or %q, refusing %q", source, microVMRuntime, kvmRuntime, selected)
	}
}

// resolveSandboxRuntime verifies the named handler before creating a Job.
// RuntimeClass alone cannot attest to how the node implements the handler.
// Require the provisioned node label as well and let scheduling fail closed.
func resolveSandboxRuntime(ctx context.Context, k *k8sClient, envVar string) (string, error) {
	want, err := desiredSandboxRuntime(envVar)
	if err != nil {
		return "", err
	}
	rc, err := k.dyn.Resource(k8s.RuntimeClasses).Get(ctx, want, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("cannot verify required RuntimeClass %q: %w", want, err)
	}
	if rc == nil || rc.GetName() != want || rc.Object["handler"] != want || rc.GetDeletionTimestamp() != nil {
		return "", fmt.Errorf("required RuntimeClass %q is invalid, terminating, or has the wrong handler", want)
	}
	return want, nil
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

// microVMClasses are the RuntimeClasses that may relax a container, by name: a
// KVM microVM handler (canonical kvm or legacy kata-clh) that schedules only on
// a node label kubelets cannot write
// (hanzo.ai.node-restriction.kubernetes.io/kvm-isolated). A pod names its class,
// not the handler, so this guard and the cluster's admission policy (universe
// infra/k8s/zt/runtime-isolation-admission.yaml, variable microVM) both match the
// name. kata-fc is a Kata handler too, but it selects hanzo.ai/kata, which a node
// can set on itself, so it relaxes nothing.
var microVMClasses = map[string]bool{
	microVMRuntime: true,
	kvmRuntime:     true,
}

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
//
// It reads the spec as the API server will: the map is encoded as the dynamic
// client sends it and decoded into a corev1.PodSpec with case-sensitive keys, so
// a field carried by an unexpected Go type ([]map[string]any, []string, uint32)
// is checked like any other, and a spec that does not decode is refused.
func microVMOnly(pod map[string]any) error {
	spec, err := asPodSpec(pod)
	if err != nil {
		return fmt.Errorf("the pod spec does not decode as a PodSpec: %w", err)
	}
	for f, on := range map[string]bool{"hostPID": spec.HostPID, "hostNetwork": spec.HostNetwork, "hostIPC": spec.HostIPC} {
		if on {
			return fmt.Errorf("the pod sets %s, which no runtime may", f)
		}
	}
	for _, v := range spec.Volumes {
		if v.HostPath != nil {
			return fmt.Errorf("volume %s is a hostPath, which no runtime may mount", v.Name)
		}
	}
	sc := spec.SecurityContext
	if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot || zero(sc.RunAsUser) || zero(sc.RunAsGroup) ||
		zero(sc.FSGroup) || slices.Contains(sc.SupplementalGroups, 0) {
		return fmt.Errorf("the pod may run as root: it must set runAsNonRoot true and no uid or gid 0")
	}
	if t := seccomp(sc.SeccompProfile); t != corev1.SeccompProfileTypeRuntimeDefault {
		return fmt.Errorf("the pod's seccompProfile is %q; it must be RuntimeDefault, and only a container may relax it", t)
	}
	if t := apparmor(sc.AppArmorProfile); t != corev1.AppArmorProfileTypeRuntimeDefault {
		return fmt.Errorf("the pod's appArmorProfile is %q; it must be RuntimeDefault, and only a container may relax it", t)
	}
	class := ""
	if spec.RuntimeClassName != nil {
		class = *spec.RuntimeClassName
	}
	type container struct {
		name string
		sc   *corev1.SecurityContext
	}
	var cs []container
	for _, c := range append(spec.InitContainers, spec.Containers...) {
		cs = append(cs, container{c.Name, c.SecurityContext})
	}
	for _, c := range spec.EphemeralContainers {
		cs = append(cs, container{c.Name, c.SecurityContext})
	}
	for _, c := range cs {
		never, inVM := relaxes(c.sc)
		switch {
		case never != "":
			return fmt.Errorf("container %s %s, which no runtime may run", c.name, never)
		case inVM != "" && !microVMClasses[class]:
			return fmt.Errorf("container %s %s, which only a KVM microVM (%s or %s) may run; runtimeClassName is %q",
				c.name, inVM, kvmRuntime, microVMRuntime, class)
		}
	}
	return nil
}

// asPodSpec decodes a pod spec map the way the API server receives it: encoded as
// the dynamic client encodes it, decoded with case-sensitive keys.
func asPodSpec(pod map[string]any) (corev1.PodSpec, error) {
	var spec corev1.PodSpec
	raw, err := json.Marshal(pod)
	if err != nil {
		return spec, err
	}
	return spec, utiljson.Unmarshal(raw, &spec)
}

// relaxes reports what a container's securityContext relaxes: never is refused on
// every runtime, inVM everywhere but a Kata class. Empty means fully confined.
func relaxes(sc *corev1.SecurityContext) (never, inVM string) {
	if sc == nil {
		return "sets no securityContext", ""
	}
	if sc.Privileged != nil && *sc.Privileged {
		return "is privileged", ""
	}
	if (sc.RunAsNonRoot != nil && !*sc.RunAsNonRoot) || zero(sc.RunAsUser) || zero(sc.RunAsGroup) {
		return "may run as root", ""
	}
	note := func(why string) {
		if inVM == "" {
			inVM = why
		}
	}
	for f, t := range map[string]string{
		"seccompProfile":  string(seccomp(sc.SeccompProfile)),
		"appArmorProfile": string(apparmor(sc.AppArmorProfile)),
	} {
		switch t {
		case "", "RuntimeDefault":
		case "Unconfined":
			note("sets " + f + " Unconfined")
		default:
			return "sets " + f + " " + t, ""
		}
	}
	if sc.ProcMount != nil && *sc.ProcMount != corev1.DefaultProcMount {
		return "sets procMount " + string(*sc.ProcMount), ""
	}
	if sc.Capabilities == nil || !slices.Contains(sc.Capabilities.Drop, "ALL") {
		return "does not drop ALL capabilities", ""
	}
	for _, a := range sc.Capabilities.Add {
		if !rootlessCaps[string(a)] {
			return "adds capability " + string(a), ""
		}
		note("adds capability " + string(a))
	}
	switch {
	case sc.AllowPrivilegeEscalation == nil:
		return "leaves allowPrivilegeEscalation unset", ""
	case *sc.AllowPrivilegeEscalation:
		note("allows privilege escalation")
	}
	return "", inVM
}

func seccomp(p *corev1.SeccompProfile) corev1.SeccompProfileType {
	if p == nil {
		return ""
	}
	return p.Type
}

func apparmor(p *corev1.AppArmorProfile) corev1.AppArmorProfileType {
	if p == nil {
		return ""
	}
	return p.Type
}

// zero reports a uid or gid that is set to 0.
func zero(id *int64) bool { return id != nil && *id == 0 }
