package platform

import (
	"context"
	"slices"
	"strings"
	"testing"

	"hanzo.ai/cloud/sdk"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func mkRuntimeClass(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1",
		"kind":       "RuntimeClass",
		"metadata":   map[string]any{"name": name},
		"handler":    name,
	}}
}

// assertHardenedPod verifies every strict zero-trust pod and container security
// invariant required on CI runners, artifact build pods, and warm-builder
// client pods:
//   - non-QEMU isolation RuntimeClass (kata-clh / microvm / visor)
//   - automountServiceAccountToken == false
//   - hostNetwork == false, hostPID == false, hostIPC == false
//   - zero hostPath volumes
//   - pod seccompProfile.type == RuntimeDefault & runAsNonRoot == true
//   - every container & initContainer has:
//     privileged == false, allowPrivilegeEscalation == false, runAsNonRoot == true,
//     capabilities.drop == ["ALL"], seccompProfile.type == "RuntimeDefault"
func assertHardenedPod(t *testing.T, label string, job *unstructured.Unstructured, wantRuntime string) {
	t.Helper()
	assertSandboxPod(t, label, job, wantRuntime, false)
}

// assertHardenedBuildKitPod verifies the rootless BuildKit security posture
// inside a mandatory non-QEMU sandbox (kata-clh / microvm / visor):
//   - mandatory non-QEMU isolation RuntimeClass, automountServiceAccountToken == false,
//     hostNetwork/hostPID/hostIPC == false, zero hostPath volumes
//   - buildkit container ONLY: privileged == false, runAsNonRoot == true,
//     runAsUser/runAsGroup == 1000, seccompProfile == Unconfined,
//     appArmorProfile == Unconfined, allowPrivilegeEscalation unset (for
//     rootlesskit newuidmap over virtiofs --xattr inside kata-clh)
//   - every companion container/initContainer (forge-identity, push/crane):
//     strict allowPrivilegeEscalation == false, capabilities.drop == ["ALL"],
//     seccompProfile.type == "RuntimeDefault"
func assertHardenedBuildKitPod(t *testing.T, label string, job *unstructured.Unstructured, wantRuntime string) {
	t.Helper()
	assertSandboxPod(t, label, job, wantRuntime, true)
}

func assertSandboxPod(t *testing.T, label string, job *unstructured.Unstructured, wantRuntime string, buildkitRootless bool) {
	t.Helper()
	pod := podSpec(job.Object)

	rc, _ := pod["runtimeClassName"].(string)
	if wantRuntime != "" {
		if rc != wantRuntime {
			t.Errorf("%s: runtimeClassName = %q, want %q", label, rc, wantRuntime)
		}
	} else if _, err := validateSandboxRuntime(rc); err != nil {
		t.Errorf("%s: invalid runtimeClassName %q: %v", label, rc, err)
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
	wantPodSeccomp := "RuntimeDefault"
	if buildkitRootless {
		wantPodSeccomp = "Unconfined"
	}
	if sp, _, _ := unstructured.NestedString(pod, "securityContext", "seccompProfile", "type"); sp != wantPodSeccomp {
		t.Errorf("%s: pod securityContext.seccompProfile.type = %q, want %s", label, sp, wantPodSeccomp)
	}
	if ann, _, _ := unstructured.NestedStringMap(job.Object, "spec", "template", "metadata", "annotations"); ann != nil {
		for k, v := range ann {
			if strings.Contains(strings.ToLower(k), "apparmor") && strings.EqualFold(v, "unconfined") {
				t.Errorf("%s: forbidden unconfined AppArmor annotation %s=%s", label, k, v)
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
		if buildkitRootless && cname == "buildkit" {
			if uid, found, _ := unstructured.NestedInt64(sc, "runAsUser"); !found || uid != buildkitUID {
				t.Errorf("%s/%s(%s): runAsUser = %d (found=%v), want %d", label, kind, cname, uid, found, buildkitUID)
			}
			if gid, found, _ := unstructured.NestedInt64(sc, "runAsGroup"); !found || gid != buildkitGID {
				t.Errorf("%s/%s(%s): runAsGroup = %d (found=%v), want %d", label, kind, cname, gid, found, buildkitGID)
			}
			if sp, _, _ := unstructured.NestedString(sc, "seccompProfile", "type"); sp != "Unconfined" {
				t.Errorf("%s/%s(%s): seccompProfile.type = %q, want Unconfined", label, kind, cname, sp)
			}
			if aa, _, _ := unstructured.NestedString(sc, "appArmorProfile", "type"); aa != "Unconfined" {
				t.Errorf("%s/%s(%s): appArmorProfile.type = %q, want Unconfined", label, kind, cname, aa)
			}
			if _, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); found {
				t.Errorf("%s/%s(%s): allowPrivilegeEscalation must be unset for rootlesskit newuidmap inside kata-clh", label, kind, cname)
			}
			return
		}
		if ape, found, _ := unstructured.NestedBool(sc, "allowPrivilegeEscalation"); !found || ape {
			t.Errorf("%s/%s(%s): allowPrivilegeEscalation = %v (found=%v), want false", label, kind, cname, ape, found)
		}
		if drop, _, _ := unstructured.NestedStringSlice(sc, "capabilities", "drop"); !slices.Equal(drop, []string{"ALL"}) {
			t.Errorf("%s/%s(%s): capabilities.drop = %v, want [ALL]", label, kind, cname, drop)
		}
		if sp, _, _ := unstructured.NestedString(sc, "seccompProfile", "type"); sp != "RuntimeDefault" {
			t.Errorf("%s/%s(%s): seccompProfile.type = %q, want RuntimeDefault", label, kind, cname, sp)
		}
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
			name:         "microvm alias selected ahead of visor",
			provider:     "factory",
			wantPrefix:   "runner-factory-",
			classes:      []string{"visor", "microvm"},
			wantRuntime:  "microvm",
			labels:       []string{"linux-amd64"},
			wantRunnerLb: "factory",
		},
		{
			name:         "visor-only cluster degrades cleanly to visor",
			provider:     "factory",
			wantPrefix:   "runner-factory-",
			classes:      []string{"visor"},
			wantRuntime:  "visor",
			labels:       []string{"linux-amd64"},
			wantRunnerLb: "factory",
		},
		{
			name:         "explicit CLOUD_RUNNER_RUNTIME_CLASS=visor honored on non-KVM pool",
			provider:     "github",
			wantPrefix:   "runner-github-",
			classes:      []string{"kata-clh", "visor"},
			envOverride:  "visor",
			wantRuntime:  "visor",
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
			assertHardenedPod(t, tc.name, job, tc.wantRuntime)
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
	ctx := context.Background()

	t.Run("estate buildkit spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-est", "bld_est", "hanzo", "runner", "push-hanzoai", "",
			[]any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
		assertHardenedBuildKitPod(t, "estate-buildkit", job, microVMRuntime)
	})

	t.Run("estate buildkit with native IAM forge-identity initContainer", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		t.Setenv("CLOUD_FORGE_BUILD_AUTH", "iam")
		t.Setenv("CLOUD_FORGE_TOKEN_IMAGE", "ghcr.io/hanzoai/forge-token:5@sha256:"+strings.Repeat("a", 64))
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-iam", "bld_iam", "hanzo", "runner", "push-hanzoai", "",
			[]any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
		assertHardenedBuildKitPod(t, "estate-buildkit-iam", job, microVMRuntime)
		// Ensure projected SA token volume is mounted ONLY in forge-identity, NEVER in buildkit.
		buildCtr := podSpec(job.Object)["containers"].([]any)[0].(map[string]any)
		for _, vm := range buildCtr["volumeMounts"].([]any) {
			if vm.(map[string]any)["name"] == "forge-assertion" {
				t.Fatal("buildkit container must never mount forge-assertion SA token")
			}
		}
	})

	t.Run("customer buildkit + crane push spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(customer, "pf-runner-cust", "bld_cust", "acme", "app", "push-hanzoai",
			"ghcr.io/hanzoai/app:v1", []any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
		assertHardenedBuildKitPod(t, "customer-buildkit", job, microVMRuntime)
	})

	t.Run("warm-builder client spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-cli", "bld_cli", "hanzo", "runner", "push-hanzoai", "",
			[]any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
		asClient(job, "builder-cloud")
		assertHardenedPod(t, "builder-client", job, microVMRuntime)
	})

	t.Run("artifact build spec", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		k := fakeK8s()
		bins := []binarySpec{{Name: "cloud", Image: "golang:1.25", Main: "./cmd/cloud"}}
		job := k.artifactJobSpec("pf-artifact-1", "hanzo", "https://github.com/hanzoai/cloud", "main", "v1.0.0",
			"https://s3.hanzo.ai/bin", "http://s3.hanzo.svc:9000/bin", bins)
		assertHardenedPod(t, "artifact-build", job, microVMRuntime)
	})

	t.Run("launchDirectBuild microVM-first resolution and visor fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			classes     []runtime.Object
			envOverride string
			wantRuntime string
			wantErr     bool
		}{
			{"prefers kata-clh over visor", []runtime.Object{mkRuntimeClass("visor"), mkRuntimeClass("kata-clh")}, "", "kata-clh", false},
			{"falls back to visor when only visor installed", []runtime.Object{mkRuntimeClass("visor")}, "", "visor", false},
			{"honors explicit CLOUD_BUILD_RUNTIME_CLASS=microvm", []runtime.Object{mkRuntimeClass("microvm"), mkRuntimeClass("visor")}, "microvm", "microvm", false},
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
				assertHardenedBuildKitPod(t, tc.name, job, tc.wantRuntime)
			})
		}
	})
}

func TestSandboxRuntimeRejectsUnprotectedAndQEMU(t *testing.T) {
	ctx := context.Background()
	for _, bad := range []string{"runc", "default", "default-runc", "qemu", "kata-qemu", "gvisor", "unknown"} {
		t.Run("runner/"+bad, func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, bad)
			s := runnerService(t, "kata-clh", "visor", bad)
			if _, err := launch(s, ctx, cloud.JobEvent{
				Org: "hanzo", Provider: "factory", Repo: "hanzoai/cloud", ID: 123,
				Labels: []string{"linux-amd64"}, URL: "https://factory.hanzo.ai", Token: "tok",
			}); err == nil {
				t.Fatalf("runner launch accepted forbidden runtime %q", bad)
			}
		})
	}
}
