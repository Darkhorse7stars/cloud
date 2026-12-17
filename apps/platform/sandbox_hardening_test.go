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

// Every runner, daemon, client, artifact and companion must use the same
// confinement policy, including BuildKit when it runs as an init container.
func assertHardenedPod(t *testing.T, label string, job *unstructured.Unstructured, wantRuntime string) {
	t.Helper()
	pod := podSpec(job.Object)

	rc, _ := pod["runtimeClassName"].(string)
	if rc != "kata-clh" || rc != wantRuntime {
		t.Errorf("%s: runtimeClassName = %q, want kata-clh", label, rc)
	}
	if sel, _, _ := unstructured.NestedString(pod, "nodeSelector", "hanzo.ai/kata-clh"); sel != "true" {
		t.Errorf("%s: expected required Kata node label, got %q", label, sel)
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
			envs, _, _ := unstructured.NestedSlice(c, "env")
			for _, env := range envs {
				if env.(map[string]any)["name"] == "BUILDKITD_FLAGS" {
					t.Errorf("%s: buildkit daemon flags must not disable process isolation", label)
				}
			}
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
		assertHardenedPod(t, "estate-buildkit", job, microVMRuntime)
	})

	t.Run("estate buildkit with native IAM factory-identity initContainer", func(t *testing.T) {
		t.Setenv(buildRuntimeEnv, "")
		t.Setenv("CLOUD_FACTORY_BUILD_AUTH", "iam")
		t.Setenv("CLOUD_FACTORY_TOKEN_IMAGE", "ghcr.io/hanzoai/factory-token:5@sha256:"+strings.Repeat("a", 64))
		k := fakeK8s()
		job := k.buildJobSpec(estate, "pf-runner-iam", "bld_iam", "hanzo", "runner", "push-hanzoai", "",
			[]any{"buildctl-daemonless.sh", "build"}, defaultArch, nil)
		assertHardenedPod(t, "estate-buildkit-iam", job, microVMRuntime)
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
		assertHardenedPod(t, "customer-buildkit", job, microVMRuntime)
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
				assertHardenedPod(t, tc.name, job, tc.wantRuntime)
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
