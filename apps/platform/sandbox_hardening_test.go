package platform

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"hanzo.ai/cloud/sdk"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func mkRuntimeClass(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1",
		"kind":       "RuntimeClass",
		"metadata":   map[string]any{"name": name},
		"handler":    name,
	}}
}

// Every runner, client, artifact and companion container is fully confined. The
// one exception is daemon, the container that runs buildkitd (empty when the pod
// runs none): it carries exactly what rootlesskit needs, and only in kata-clh.
// The pod-level profiles stay RuntimeDefault, so every companion inherits them.
func assertHardenedPod(t *testing.T, label string, job *unstructured.Unstructured, wantRuntime, daemon string) {
	t.Helper()
	pod := podSpec(job.Object)
	if err := microVMOnly(pod); err != nil {
		t.Errorf("%s: microVMOnly refuses the spec: %v", label, err)
	}

	rc, _ := pod["runtimeClassName"].(string)
	if !microVMClasses[rc] || rc != wantRuntime {
		t.Errorf("%s: runtimeClassName = %q, want %q", label, rc, wantRuntime)
	}
	wantNodeLabel := microVMNodeLabelFor(wantRuntime)
	if sel, _, _ := unstructured.NestedString(pod, "nodeSelector", wantNodeLabel); sel != "true" {
		t.Errorf("%s: expected required microVM node label %s, got %q", label, wantNodeLabel, sel)
	}

	if auto, found, _ := unstructured.NestedBool(pod, "automountServiceAccountToken"); !found || auto {
		t.Errorf("%s: automountServiceAccountToken = %v (found=%v), want false", label, auto, found)
	}
	for _, hostField := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		if v, found, _ := unstructured.NestedBool(pod, hostField); !found || v {
			t.Errorf("%s: %s = %v (found=%v), want false", label, hostField, v, found)
		}
	}
	if vols, _, _ := unstructured.NestedSlice(pod, "volumes"); len(vols) > 0 {
		for _, v := range vols {
			vm := v.(map[string]any)
			if _, hasHostPath := vm["hostPath"]; hasHostPath {
				t.Errorf("%s: volume %v uses forbidden hostPath", label, vm["name"])
			}
		}
	}
	if nonRoot, found, _ := unstructured.NestedBool(pod, "securityContext", "runAsNonRoot"); !found || !nonRoot {
		t.Errorf("%s: pod securityContext.runAsNonRoot = %v (found=%v), want true", label, nonRoot, found)
	}
	checkProfiles := func(name string, parent map[string]any) {
		for _, field := range []string{"seccompProfile", "appArmorProfile"} {
			if got, _, _ := unstructured.NestedString(parent, "securityContext", field, "type"); got != "RuntimeDefault" {
				t.Errorf("%s/%s: %s.type = %q, want RuntimeDefault", label, name, field, got)
			}
		}
	}
	checkProfiles("pod", pod)
	if ann, _, _ := unstructured.NestedStringMap(job.Object, "spec", "template", "metadata", "annotations"); ann != nil {
		for k, v := range ann {
			if (strings.Contains(strings.ToLower(k), "apparmor") || strings.Contains(strings.ToLower(k), "seccomp")) && strings.EqualFold(v, "unconfined") {
				t.Errorf("%s: forbidden unconfined annotation %s=%s", label, k, v)
			}
		}
	}

	checkContainer := func(kind string, raw any) {
		c := raw.(map[string]any)
		cname, _ := c["name"].(string)
		sc, ok := c["securityContext"].(map[string]any)
		if !ok {
			t.Errorf("%s/%s(%s): missing securityContext", label, kind, cname)
			return
		}
		if priv, found, _ := unstructured.NestedBool(sc, "privileged"); !found || priv {
			t.Errorf("%s/%s(%s): privileged = %v (found=%v), want false", label, kind, cname, priv, found)
		}
		if nonRoot, found, _ := unstructured.NestedBool(sc, "runAsNonRoot"); !found || !nonRoot {
			t.Errorf("%s/%s(%s): runAsNonRoot = %v (found=%v), want true", label, kind, cname, nonRoot, found)
		}
		if cname == "buildkit" {
			if uid, found, _ := unstructured.NestedInt64(sc, "runAsUser"); !found || uid != buildkitUID {
				t.Errorf("%s/%s(%s): runAsUser = %d (found=%v), want %d", label, kind, cname, uid, found, buildkitUID)
			}
			if gid, found, _ := unstructured.NestedInt64(sc, "runAsGroup"); !found || gid != buildkitGID {
				t.Errorf("%s/%s(%s): runAsGroup = %d (found=%v), want %d", label, kind, cname, gid, found, buildkitGID)
			}
		}
		flags := ""
		envs, _, _ := unstructured.NestedSlice(c, "env")
		for _, env := range envs {
			if e := env.(map[string]any); e["name"] == "BUILDKITD_FLAGS" {
				flags, _ = e["value"].(string)
			}
		}
		if cname == daemon {
			assertRootless(t, label+"/"+kind+"("+cname+")", sc, flags)
			return
		}
		if flags != "" {
			t.Errorf("%s/%s(%s): BUILDKITD_FLAGS = %q on a container that runs no buildkitd", label, kind, cname, flags)
		}
		if ape, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); !found || ape {
			t.Errorf("%s/%s(%s): allowPrivilegeEscalation = %v (found=%v), want false", label, kind, cname, ape, found)
		}
		if drop, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
			t.Errorf("%s/%s(%s): capabilities.drop = %v, want [ALL]", label, kind, cname, drop)
		}
		if _, added, _ := unstructured.NestedFieldNoCopy(sc, "capabilities", "add"); added {
			t.Errorf("%s/%s(%s): capabilities must not be added", label, kind, cname)
		}
		checkProfiles(cname, c)
	}
	if inits, _, _ := unstructured.NestedSlice(pod, "initContainers"); len(inits) > 0 {
		for _, ic := range inits {
			checkContainer("initContainer", ic)
		}
	}
	cs, _, _ := unstructured.NestedSlice(pod, "containers")
	if len(cs) == 0 {
		t.Fatalf("%s: pod has zero containers", label)
	}
	for _, c := range cs {
		checkContainer("container", c)
	}
	if daemon != "" && !seen(pod, daemon) {
		t.Errorf("%s: no container %q runs buildkitd", label, daemon)
	}
	if es, _, _ := unstructured.NestedSlice(pod, "ephemeralContainers"); len(es) != 0 {
		t.Errorf("%s: unexpected ephemeral containers", label)
	}
}

func TestCIRunnerPodHardeningAndFactoryPrefix(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		provider     string
		wantPrefix   string
		classes      []string
		envOverride  string
		wantRuntime  string
		labels       []string
		wantRunnerLb string
	}{
		{
			name:         "factory provider prefers kata-clh microVM over visor",
			provider:     "factory",
			wantPrefix:   "runner-factory-",
			classes:      []string{"visor", "kata-clh"},
			wantRuntime:  "kata-clh",
			labels:       []string{"linux-amd64"},
			wantRunnerLb: "factory",
		},
		{
			name:         "legacy forge provider maps to runner-factory- prefix and prefers kata-clh",
			provider:     "forge",
			wantPrefix:   "runner-factory-",
			classes:      []string{"visor", "kata-clh"},
			wantRuntime:  "kata-clh",
			labels:       []string{"linux-arm64"},
			wantRunnerLb: "forge",
		},
		{
			name:         "github provider uses explicitly required Kata class",
			provider:     "github",
			wantPrefix:   "runner-github-",
			classes:      []string{"kata-clh", "visor"},
			envOverride:  "kata-clh",
			wantRuntime:  "kata-clh",
			labels:       []string{"hanzo-build-linux-amd64"},
			wantRunnerLb: "github",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, tc.envOverride)
			s := runnerService(t, tc.classes...)
			name, err := launch(s, ctx, cloud.JobEvent{
				Org: "hanzo", Provider: tc.provider, Repo: "hanzoai/cloud", ID: 9001,
				Labels: tc.labels, URL: "https://factory.hanzo.ai", Token: "reg-token",
			})
			if err != nil {
				t.Fatalf("launch: %v", err)
			}
			if !strings.HasPrefix(name, tc.wantPrefix) {
				t.Errorf("runner job name = %q, want prefix %q", name, tc.wantPrefix)
			}
			job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get job: %v", err)
			}
			assertHardenedPod(t, tc.name, job, tc.wantRuntime, "")
			// Verify pod label still matches NetworkPolicy selector (hanzo.ai/runner Exists).
			podLabels, _, _ := unstructured.NestedStringMap(job.Object, "spec", "template", "metadata", "labels")
			if podLabels["hanzo.ai/runner"] != tc.wantRunnerLb {
				t.Errorf("pod label hanzo.ai/runner = %q, want %q", podLabels["hanzo.ai/runner"], tc.wantRunnerLb)
			}
			// Verify runner UID matches git-runner non-root user (1001).
			uid, _, _ := unstructured.NestedInt64(podSpec(job.Object), "securityContext", "runAsUser")
			if uid != runnerUID {
				t.Errorf("runner runAsUser = %d, want %d", uid, runnerUID)
			}
		})
	}
}

func TestBuildKitAndArtifactPodHardening(t *testing.T) {
	publishing(t)
	ctx := context.Background()

	t.Run("estate buildkit spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-est", "bld_est", "hanzo", "runner", "push-hanzoai", "",
			[]any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
		assertHardenedPod(t, "estate-buildkit", job, microVMRuntime, "buildkit")
	})

	t.Run("estate buildkit with native IAM factory-identity initContainer", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-iam", "bld_iam", "hanzo", "runner", "push-hanzoai", "",
			[]any{"buildctl-daemonless.sh", "build"}, defaultArch, []solveSecret{forgeRead, registryRead})
		if inits, _ := podSpec(job.Object)["initContainers"].([]any); len(inits) == 0 || inits[0].(map[string]any)["name"] != "factory-identity" {
			t.Fatal("an estate build handed the forge carries no factory-identity init container")
		}
		assertHardenedPod(t, "estate-buildkit-iam", job, microVMRuntime, "buildkit")
		// Ensure projected SA token volume is mounted ONLY in factory-identity, NEVER in buildkit.
		buildCtr := podSpec(job.Object)["containers"].([]any)[0].(map[string]any)
		for _, vm := range buildCtr["volumeMounts"].([]any) {
			if vm.(map[string]any)["name"] == "factory-assertion" {
				t.Fatal("buildkit container must never mount factory-assertion SA token")
			}
		}
	})

	t.Run("customer buildkit + crane push spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(customer, "pf-runner-cust", "bld_cust", "acme", "app", "push-hanzoai",
			"ghcr.io/hanzoai/app:v1", []any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
		assertHardenedPod(t, "customer-buildkit", job, microVMRuntime, "")
	})

	t.Run("warm-builder client spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-cli", "bld_cli", "hanzo", "runner", "push-hanzoai", "",
			[]any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
		asClient(job, "builder-cloud")
		assertHardenedPod(t, "builder-client", job, microVMRuntime, "")
	})

	t.Run("artifact build spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		bins := []binarySpec{{Name: "cloud", Image: "golang:1.25", Main: "./cmd/cloud"}}
		job := k.artifactJobSpec("pf-artifact-1", estate, "hanzo", "https://github.com/hanzoai/cloud", "main", "v1.0.0",
			"https://s3.hanzo.ai/bin", "http://s3.hanzo.svc:9000/bin", bins)
		assertHardenedPod(t, "artifact-build", job, microVMRuntime, "")
	})

	t.Run("launchDirectBuild requires kata-clh", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			classes     []runtime.Object
			envOverride string
			wantRuntime string
			wantErr     bool
		}{
			{"prefers kata-clh over visor", []runtime.Object{mkRuntimeClass("visor"), mkRuntimeClass("kata-clh")}, "", "kata-clh", false},
			{"refuses visor only", []runtime.Object{mkRuntimeClass("visor")}, "", "", true},
			{"refuses microvm alias only", []runtime.Object{mkRuntimeClass("microvm")}, "", "", true},
			{"refuses explicit visor even when available", []runtime.Object{mkRuntimeClass("visor"), mkRuntimeClass("kata-clh")}, "visor", "", true},
			{"refuses explicit microvm alias", []runtime.Object{mkRuntimeClass("microvm"), mkRuntimeClass("kata-clh")}, "microvm", "", true},
			{"accepts explicit kata-clh", []runtime.Object{mkRuntimeClass("kata-clh")}, "kata-clh", "kata-clh", false},
			{"accepts explicit kvm", []runtime.Object{mkRuntimeClass("kvm")}, "kvm", "kvm", false},
			{"refuses missing kvm override", []runtime.Object{mkRuntimeClass("kata-clh")}, "kvm", "", true},
			{"refuses launch when no sandbox runtime installed", nil, "", "", true},
			{"refuses forbidden runc override", []runtime.Object{mkRuntimeClass("visor")}, "runc", "", true},
			{"refuses forbidden qemu override", []runtime.Object{mkRuntimeClass("visor")}, "kata-qemu", "", true},
			{"refuses missing configured override", []runtime.Object{mkRuntimeClass("visor")}, "kata-clh", "", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(buildRuntimeEnv, tc.envOverride)
				k := fakeK8sRaw(tc.classes...)
				jobName, err := k.launchDirectBuild(ctx, estate, "hanzo", "", "https://github.com/hanzoai/app", "main",
					"ghcr.io/hanzoai/app:v1", "Dockerfile", "", "", "bld_sec", nil, nil)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error, got job %q", jobName)
					}
					return
				}
				if err != nil {
					t.Fatalf("launchDirectBuild: %v", err)
				}
				job, err := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).Get(ctx, jobName, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get job: %v", err)
				}
				assertHardenedPod(t, tc.name, job, tc.wantRuntime, "buildkit")
			})
		}
	})
}

func TestSandboxRuntimeRejectsUnprotectedAndQEMU(t *testing.T) {
	ctx := context.Background()
	for _, bad := range []string{"runc", "default", "default-runc", "qemu", "kata-qemu", "gvisor", "visor", "microvm", "unknown"} {
		t.Run("runner/"+bad, func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, bad)
			s := runnerService(t, "kata-clh", bad)
			if _, err := launch(s, ctx, cloud.JobEvent{
				Org: "hanzo", Provider: "factory", Repo: "hanzoai/cloud", ID: 123,
				Labels: []string{"linux-amd64"}, URL: "https://factory.hanzo.ai", Token: "tok",
			}); err == nil {
				t.Fatalf("runner launch accepted forbidden runtime %q", bad)
			}
		})
	}
}

// An operator may misconfigure the handler even when the class name is right.
// Never create a Job or credential on any of these failures.
func TestSandboxRuntimeFailsClosedBeforeCreation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		handler     string
		lookupFails bool
	}{
		{"wrong handler", "runc", false},
		{"unavailable API", "kata-clh", true},
		{"missing handler", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			t.Setenv(buildRuntimeEnv, "")
			t.Setenv(runnerRuntimeEnv, "")
			s := runnerService(t)
			rc := mkRuntimeClass("kata-clh")
			if tc.handler == "" {
				delete(rc.Object, "handler")
			} else {
				rc.Object["handler"] = tc.handler
			}
			k := fakeK8sRaw(rc, mkRuntimeClass("visor"), mkRuntimeClass("microvm"))
			s.State.k8s = k
			dyn := k.dyn.(*dynamicfake.FakeDynamicClient)
			if tc.lookupFails {
				dyn.PrependReactor("get", "runtimeclasses", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("runtimeclass lookup failed")
				})
			}
			if _, err := launch(s, ctx, cloud.JobEvent{
				Org: "hanzo", Provider: "factory", Repo: "hanzoai/cloud", ID: 123,
				Labels: []string{"linux-amd64"}, URL: "https://factory.hanzo.ai", Token: "tok",
			}); err == nil || !strings.Contains(err.Error(), "RuntimeClass") {
				t.Fatalf("runner must reject an unverifiable class, got %v", err)
			}
			if _, err := k.launchDirectBuild(ctx, estate, "hanzo", "", "https://github.com/hanzoai/app", "main",
				"ghcr.io/hanzoai/app:v1", "Dockerfile", "", "", "bld_sec", nil, nil); err == nil || !strings.Contains(err.Error(), "RuntimeClass") {
				t.Fatalf("build must reject an unverifiable class, got %v", err)
			}
			for _, a := range dyn.Actions() {
				if a.GetVerb() == "create" && (a.GetResource().Resource == "jobs" || a.GetResource().Resource == "secrets") {
					t.Errorf("unexpected creation of %s", a.GetResource().Resource)
				}
			}
		})
	}
}

// assertRootless pins what the buildkitd container may hold, field by field, so a
// widening of rootlessContext fails here rather than passing as "unconfined".
// Each value is one rootlesskit needs (rootlessContext): file-capability
// newuidmap/newgidmap need SETUID/SETGID in the bounding set and no_new_privs
// off, and the namespace setup needs seccomp and AppArmor out of the way.
func assertRootless(t *testing.T, label string, sc map[string]any, flags string) {
	t.Helper()
	if priv, found, _ := unstructured.NestedBool(sc, "privileged"); !found || priv {
		t.Errorf("%s: privileged = %v (found=%v), want false", label, priv, found)
	}
	if ape, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); !found || !ape {
		t.Errorf("%s: allowPrivilegeEscalation = %v (found=%v), want true: no_new_privs strips newuidmap's file capabilities", label, ape, found)
	}
	if drop, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
		t.Errorf("%s: capabilities.drop = %v, want [ALL]", label, drop)
	}
	if add, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "add"); !slices.Equal(add, []string{"SETUID", "SETGID"}) {
		t.Errorf("%s: capabilities.add = %v, want exactly [SETUID SETGID]", label, add)
	}
	for _, field := range []string{"seccompProfile", "appArmorProfile"} {
		if got, _, _ := unstructured.NestedString(sc, field, "type"); got != "Unconfined" {
			t.Errorf("%s: %s.type = %q, want Unconfined", label, field, got)
		}
	}
	if flags != "--oci-worker-no-process-sandbox" {
		t.Errorf("%s: BUILDKITD_FLAGS = %q, want --oci-worker-no-process-sandbox", label, flags)
	}
}

// seen reports whether the pod has a container or init container named name.
func seen(pod map[string]any, name string) bool {
	for _, field := range []string{"initContainers", "containers"} {
		cs, _ := pod[field].([]any)
		for _, c := range cs {
			if c.(map[string]any)["name"] == name {
				return true
			}
		}
	}
	return false
}

// The door's one build spec runs rootless BuildKit under kata-clh, and the same
// spec is refused the moment it would leave the microVM. A pod that relaxes
// nothing is admitted anywhere; a privileged one nowhere.
func TestRootlessBuildkitOnlyInsideKata(t *testing.T) {
	t.Setenv(buildRuntimeEnv, "")
	k := fakeK8s()
	specs := map[string]*unstructured.Unstructured{
		"estate": k.buildJobSpec(estate, "pf-runner-e", "bld_e", "hanzo", "runner", "push-hanzoai", "",
			[]any{"buildctl-daemonless.sh", "build"}, defaultArch, nil),
		"index": k.buildJobSpec(estate, "pf-runner-i", "bld_i", "hanzo", "runner", "push-hanzoai", "ghcr.io/hanzoai/app:v1",
			indexCmd("ghcr.io/hanzoai/app:v1", []string{"linux/amd64", "linux/arm64"}), "", nil),
	}
	customerSpec := k.buildJobSpec(customer, "pf-runner-c", "bld_c", "acme", "app", "push-hanzoai",
		"ghcr.io/hanzoai/app:v1", []any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
	t.Run("a customer's solve relaxes nothing", func(t *testing.T) {
		assertHardenedPod(t, "customer", customerSpec, microVMRuntime, "")
	})
	for name, job := range specs {
		t.Run(name, func(t *testing.T) {
			assertHardenedPod(t, name, job, microVMRuntime, "buildkit")

			off := job.DeepCopy()
			podSpec(off.Object)["runtimeClassName"] = "runc"
			if err := microVMOnly(podSpec(off.Object)); err == nil || !strings.Contains(err.Error(), "buildkit") {
				t.Errorf("rootless buildkit on runc: microVMOnly = %v, want a refusal naming the container", err)
			}
			// The rule names the class, as the admission policy does: a Kata
			// handler that schedules only on a label kubelets cannot write.
			// kata-fc selects hanzo.ai/kata, which any node can set on itself.
			fc := job.DeepCopy()
			podSpec(fc.Object)["runtimeClassName"] = "kata-fc"
			if err := microVMOnly(podSpec(fc.Object)); err == nil || !strings.Contains(err.Error(), "buildkit") {
				t.Errorf("rootless buildkit under kata-fc: microVMOnly = %v, want a refusal naming the container", err)
			}
			gone := job.DeepCopy()
			delete(podSpec(gone.Object), "runtimeClassName")
			if err := microVMOnly(podSpec(gone.Object)); err == nil {
				t.Error("rootless buildkit with no runtime class: microVMOnly accepted it")
			}
		})
	}

	t.Run("confined pods are admitted on any runtime", func(t *testing.T) {
		client := specs["estate"].DeepCopy()
		asClient(client, "builder-cloud")
		artifact := k.artifactJobSpec("pf-artifact-x", estate, "hanzo", "https://github.com/hanzoai/cloud", "main", "v1.0.0",
			"https://s3.hanzo.ai/bin", "http://s3.hanzo.svc:9000/bin", []binarySpec{{Name: "cloud", Image: "golang:1.25", Main: "./cmd/cloud"}})
		for name, job := range map[string]*unstructured.Unstructured{"client": client, "artifact": artifact} {
			podSpec(job.Object)["runtimeClassName"] = "runc"
			if err := microVMOnly(podSpec(job.Object)); err != nil {
				t.Errorf("%s relaxes nothing, microVMOnly = %v", name, err)
			}
		}
	})

	t.Run("a companion that relaxes is refused off kata", func(t *testing.T) {
		job := customerSpec.DeepCopy()
		pod := podSpec(job.Object)
		pod["runtimeClassName"] = "runc"
		build := pod["initContainers"].([]any)[0].(map[string]any)
		build["securityContext"] = hardenedContainerSecurityContext(buildkitUID, buildkitGID)
		build["env"] = []any{}
		if err := microVMOnly(pod); err != nil {
			t.Fatalf("every container confined: microVMOnly = %v", err)
		}
		push := pod["containers"].([]any)[0].(map[string]any)
		push["securityContext"].(map[string]any)["allowPrivilegeEscalation"] = true
		if err := microVMOnly(pod); err == nil || !strings.Contains(err.Error(), "push") {
			t.Errorf("push with privilege escalation on runc: microVMOnly = %v, want a refusal naming push", err)
		}
	})

	t.Run("the microVM relaxes no more than rootlesskit needs", func(t *testing.T) {
		cases := map[string]func(pod, sc map[string]any){
			"another capability": func(_, sc map[string]any) {
				sc["capabilities"].(map[string]any)["add"] = []any{"SETUID", "SETGID", "SYS_ADMIN"}
			},
			"drop not ALL": func(_, sc map[string]any) {
				sc["capabilities"].(map[string]any)["drop"] = []any{"NET_RAW"}
			},
			"Localhost seccomp": func(_, sc map[string]any) {
				sc["seccompProfile"] = map[string]any{"type": "Localhost", "localhostProfile": "allow-all.json"}
			},
			"root": func(_, sc map[string]any) { sc["runAsUser"] = int64(0) },
			"pod-level Unconfined": func(pod, _ map[string]any) {
				pod["securityContext"].(map[string]any)["seccompProfile"] = map[string]any{"type": "Unconfined"}
			},
			"hostNetwork":    func(pod, _ map[string]any) { pod["hostNetwork"] = true },
			"hostIPC":        func(pod, _ map[string]any) { pod["hostIPC"] = true },
			"unmasked /proc": func(_, sc map[string]any) { sc["procMount"] = "Unmasked" },
			"hostPath": func(pod, _ map[string]any) {
				pod["volumes"] = append(pod["volumes"].([]any), map[string]any{"name": "host", "hostPath": map[string]any{"path": "/"}})
			},
		}
		for name, relax := range cases {
			job := specs["estate"].DeepCopy()
			pod := podSpec(job.Object)
			relax(pod, pod["containers"].([]any)[0].(map[string]any)["securityContext"].(map[string]any))
			if err := microVMOnly(pod); err == nil {
				t.Errorf("%s under kata-clh: microVMOnly admitted it", name)
			}
		}
	})

	// The spec is read as the API server reads it, so a field carried by an
	// unexpected Go type is checked like any other.
	t.Run("an unexpected Go type hides nothing", func(t *testing.T) {
		confined := func() map[string]any {
			return map[string]any{
				"runtimeClassName": "runc",
				"securityContext": map[string]any{"runAsNonRoot": true,
					"seccompProfile": map[string]any{"type": "RuntimeDefault"}, "appArmorProfile": map[string]any{"type": "RuntimeDefault"}},
				"containers": []any{map[string]any{"name": "app", "securityContext": hardenedContainerSecurityContext(1000, 1000)}},
			}
		}
		if err := microVMOnly(confined()); err != nil {
			t.Fatalf("a confined pod on runc: microVMOnly = %v", err)
		}
		container := func(pod map[string]any) map[string]any {
			return pod["containers"].([]any)[0].(map[string]any)["securityContext"].(map[string]any)
		}
		cases := map[string]func(pod map[string]any){
			"privileged containers as []map[string]any": func(pod map[string]any) {
				pod["containers"] = []map[string]any{{"name": "app", "securityContext": map[string]any{"privileged": true}}}
			},
			"hostPath volumes as []map[string]any": func(pod map[string]any) {
				pod["volumes"] = []map[string]any{{"name": "host", "hostPath": map[string]any{"path": "/"}}}
			},
			"capabilities added as []string": func(pod map[string]any) {
				container(pod)["capabilities"] = map[string]any{"drop": []any{"ALL"}, "add": []string{"SYS_ADMIN", "SYS_PTRACE"}}
			},
			"runAsUser int32(0) with runAsNonRoot unset": func(pod map[string]any) {
				delete(container(pod), "runAsNonRoot")
				container(pod)["runAsUser"] = int32(0)
			},
			"runAsUser uint32(0)":   func(pod map[string]any) { container(pod)["runAsUser"] = uint32(0) },
			"pod fsGroup uint64(0)": func(pod map[string]any) { pod["securityContext"].(map[string]any)["fsGroup"] = uint64(0) },
			"pod supplementalGroups []int32{0}": func(pod map[string]any) {
				pod["securityContext"].(map[string]any)["supplementalGroups"] = []int32{0}
			},
			"a spec that does not decode": func(pod map[string]any) { pod["containers"] = "app" },
		}
		for name, edit := range cases {
			pod := confined()
			edit(pod)
			if err := microVMOnly(pod); err == nil {
				t.Errorf("%s: microVMOnly admitted it", name)
			}
		}
	})

	t.Run("privileged is refused inside kata too", func(t *testing.T) {
		job := specs["estate"].DeepCopy()
		c := podSpec(job.Object)["containers"].([]any)[0].(map[string]any)
		c["securityContext"].(map[string]any)["privileged"] = true
		if err := microVMOnly(podSpec(job.Object)); err == nil || !strings.Contains(err.Error(), "privileged") {
			t.Errorf("privileged buildkit under kata-clh: microVMOnly = %v, want a refusal", err)
		}
	})
}

// createBuildJob is the one place a build Job is created, so the refusal holds
// there: it sets the verified class itself, and a spec that reaches the host
// creates nothing on any class.
func TestCreateBuildJobRefusesHostReach(t *testing.T) {
	ctx := context.Background()
	t.Setenv(buildRuntimeEnv, "")
	k := fakeK8sRaw(mkRuntimeClass("kata-clh"))
	job := k.buildJobSpec(estate, "pf-runner-off", "bld_off", "hanzo", "runner", "push-hanzoai", "",
		[]any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
	pod := podSpec(job.Object)
	pod["volumes"] = append(pod["volumes"].([]any), map[string]any{"name": "host", "hostPath": map[string]any{"path": "/"}})
	if _, err := k.createBuildJob(ctx, job); err == nil || !strings.Contains(err.Error(), "hostPath") {
		t.Fatalf("createBuildJob = %v, want a refusal naming the hostPath", err)
	}
	for _, a := range k.dyn.(*dynamicfake.FakeDynamicClient).Actions() {
		if a.GetVerb() == "create" {
			t.Errorf("unexpected create of %s", a.GetResource().Resource)
		}
	}

	ok := k.buildJobSpec(estate, "pf-runner-on", "bld_on", "hanzo", "runner", "push-hanzoai", "",
		[]any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
	if _, err := k.createBuildJob(ctx, ok); err != nil {
		t.Fatalf("createBuildJob of the door's own spec: %v", err)
	}
}
