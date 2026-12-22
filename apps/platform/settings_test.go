package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func platformSettingsApp(t *testing.T, withAudit bool) (*zip.App, *cloud.Service[state], *audit.Recorder) {
	t.Helper()
	store, err := openStore(t.TempDir(), testMaster, testKMS)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var trail *audit.Recorder
	if withAudit {
		trail, err = audit.Open(t.TempDir(), "audit", nil)
		if err != nil {
			t.Fatalf("audit.Open: %v", err)
		}
		t.Cleanup(func() { _ = trail.Close() })
	}
	s := &cloud.Service[state]{
		Log:   luxlog.New("test"),
		Brand: "hanzo",
		State: state{
			store:      store,
			audit:      trail,
			k8s:        fakeK8sRaw(lanNodes()...),
			sitesHost:  defaultSitesHost,
			credential: sealed,
		},
	}
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	routes(app, s)
	return app, s, trail
}

func doSettingsReq(t *testing.T, app *zip.App, method string, hdrs map[string]string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, "/v1/admin/platform/settings", r)
	req.Header.Set("Content-Type", "application/json")
	// Bearer authorization bypasses cookie-only CSRF check (exact CLI/API path).
	req.Header.Set("Authorization", "Bearer test-token")
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s /v1/admin/platform/settings: %v", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func superAdminHeaders() map[string]string {
	h := identity("admin/z", "admin", true, true)
	h["X-User-Email"] = "z@hanzo.ai"
	return h
}

func TestPlatformSettings_ZeroEnvAutoDetection(t *testing.T) {
	t.Run("in Kubernetes cluster defaults runnerNamespace to hanzo-ci and canonical estate pairs", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.43.0.1")
		t.Setenv(runnerImageEnv, "")

		app, s, _ := platformSettingsApp(t, false)
		code, body := doSettingsReq(t, app, http.MethodGet, superAdminHeaders(), nil)
		if code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200: %s", code, body)
		}
		var view PlatformSettingsView
		if err := json.Unmarshal(body, &view); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if view.Saved {
			t.Errorf("Saved = true, want false on fresh zero-env boot")
		}
		if view.Mode != "cluster" {
			t.Errorf("Mode = %q, want cluster", view.Mode)
		}
		if view.Settings.RunnerNamespace != defaultRunnerNamespace {
			t.Errorf("RunnerNamespace = %q, want %q", view.Settings.RunnerNamespace, defaultRunnerNamespace)
		}
		if !slices.Equal(view.Settings.RunnerPairs, defaultForgeRunnerPairs) {
			t.Errorf("RunnerPairs = %v, want %v", view.Settings.RunnerPairs, defaultForgeRunnerPairs)
		}
		if view.Settings.RunnerImage != defaultRunnerImage {
			t.Errorf("RunnerImage = %q, want %q", view.Settings.RunnerImage, defaultRunnerImage)
		}
		if view.Settings.BuildNamespace != defaultBuildNamespace {
			t.Errorf("BuildNamespace = %q, want %q", view.Settings.BuildNamespace, defaultBuildNamespace)
		}
		if view.Settings.SitesHost != defaultSitesHost {
			t.Errorf("SitesHost = %q, want %q", view.Settings.SitesHost, defaultSitesHost)
		}

		// Launch a runner with ZERO operational env vars and verify Job lands in hanzo-ci.
		was := forgeHost
		forgeHost = "git.hanzo.ai"
		t.Cleanup(func() { forgeHost = was })
		objs := append(lanNodes(), &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass",
			"metadata": map[string]any{"name": microVMRuntime}, "handler": microVMRuntime,
		}})
		s.State.k8s = fakeK8sRaw(objs...)

		ev := cloud.JobEvent{Org: "hanzo", Provider: "forge", Repo: "hanzoai/cloud", ID: 901, Labels: []string{"linux-amd64"}}
		name, err := launch(s, context.Background(), ev)
		if err != nil {
			t.Fatalf("zero-env cluster launch failed: %v", err)
		}
		if _, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo-ci").Get(context.Background(), name, metav1.GetOptions{}); err != nil {
			t.Fatalf("Job %q not created in default hanzo-ci namespace: %v", name, err)
		}
	})

	t.Run("outside Kubernetes defaults to local mode without requiring any env var", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv(runnerImageEnv, "")

		app, s, _ := platformSettingsApp(t, false)
		code, body := doSettingsReq(t, app, http.MethodGet, superAdminHeaders(), nil)
		if code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200: %s", code, body)
		}
		var view PlatformSettingsView
		if err := json.Unmarshal(body, &view); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if view.Mode != "local" {
			t.Errorf("Mode = %q, want local", view.Mode)
		}
		if view.Settings.RunnerNamespace != "" {
			t.Errorf("RunnerNamespace = %q, want empty in local mode", view.Settings.RunnerNamespace)
		}
		if _, err := runnerNamespace(context.Background(), s); !errors.Is(err, errRunnerLocalMode) {
			t.Errorf("runnerNamespace() err = %v, want errRunnerLocalMode", err)
		}
	})
}

func TestPlatformSettings_StrictSuperAdminGuard(t *testing.T) {
	app, _, _ := platformSettingsApp(t, true)
	cases := []struct {
		name string
		hdrs map[string]string
	}{
		{"anonymous", nil},
		{"regular user in hanzo", identity("hanzo/alice", "hanzo", false, false)},
		{"org admin in hanzo (not SuperAdmin)", identity("hanzo/alice", "hanzo", true, false)},
		{"SuperAdmin acting in non-admin org", identity("admin/z", "hanzo", true, true)},
		{"application token even in admin org", map[string]string{
			"X-User-Id":      "app:admin/hanzo-ci",
			"X-Org-Id":       "admin",
			"X-User-IsApp":   "true",
			"X-User-IsAdmin": "true",
		}},
	}
	for _, tc := range cases {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			var body any
			if method == http.MethodPut {
				body = PlatformSettings{RunnerNamespace: "hanzo-ci"}
			}
			code, resp := doSettingsReq(t, app, method, tc.hdrs, body)
			if code != http.StatusForbidden {
				t.Errorf("%s %s: status = %d, want 403 (body=%s)", method, tc.name, code, resp)
			}
		}
	}
}

func TestPlatformSettings_LiveUpdateValidationAndAudit(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv(runnerImageEnv, "")
		app, s, trail := platformSettingsApp(t, true)

		// Validation rejects unsafe inputs.
		for _, bad := range []PlatformSettings{
			{RunnerNamespace: "UPPER_CASE"},
			{BuildNamespace: "../escape"},
			{RunnerPairs: []string{"missing-colon"}},
			{RunnerPairs: []string{"hanzo:.."}},
			{RunnerImage: "evil.example/runner:1"},
			{SitesHost: "not a host!"},
		} {
			code, resp := doSettingsReq(t, app, http.MethodPut, superAdminHeaders(), bad)
			if code != http.StatusBadRequest {
				t.Errorf("PUT invalid %+v: status = %d, want 400 (body=%s)", bad, code, resp)
			}
		}

		// Live update persists in SQL, audits before/after, and immediately governs runnerNamespace & runnerPaired.
		want := PlatformSettings{
			RunnerNamespace: "hanzo-ci-custom",
			RunnerPairs:     []string{"Hanzo:HanzoAI", "lux:luxfi", "hanzo:hanzoai"},
			RunnerImage:     "oci.hanzo.ai/hanzoai/git-runner:5",
			BuildNamespace:  "hanzo-build-custom",
			SitesHost:       "apps.hanzo.ai",
		}
		code, body := doSettingsReq(t, app, http.MethodPut, superAdminHeaders(), want)
		if code != http.StatusOK {
			t.Fatalf("PUT valid status = %d, want 200: %s", code, body)
		}
		var view PlatformSettingsView
		if err := json.Unmarshal(body, &view); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !view.Saved || view.UpdatedBy != "admin/z" || view.UpdatedAt == "" {
			t.Fatalf("unexpected view metadata: %+v", view)
		}
		if view.Settings.RunnerNamespace != "hanzo-ci-custom" {
			t.Errorf("RunnerNamespace = %q, want hanzo-ci-custom", view.Settings.RunnerNamespace)
		}
		if !slices.Equal(view.Settings.RunnerPairs, []string{"hanzo:hanzoai", "lux:luxfi"}) {
			t.Errorf("RunnerPairs = %v, want deduplicated lowercased [hanzo:hanzoai lux:luxfi]", view.Settings.RunnerPairs)
		}
		if ns, err := runnerNamespace(context.Background(), s); err != nil || ns != "hanzo-ci-custom" {
			t.Errorf("runnerNamespace() = (%q, %v), want (hanzo-ci-custom, nil)", ns, err)
		}
		if err := runnerPaired(context.Background(), s, "lux", "luxfi"); err != nil {
			t.Errorf("live added pair lux:luxfi refused: %v", err)
		}
		if err := runnerPaired(context.Background(), s, "hanzo", "charts"); !errors.Is(err, cloud.ErrRunnerRefused) {
			t.Errorf("pair omitted from explicit override was not refused: %v", err)
		}

		// Second write verifies audit trail carries Before + After.
		code, body = doSettingsReq(t, app, http.MethodPut, superAdminHeaders(), PlatformSettings{
			RunnerNamespace:     "hanzo-ci",
			DisableForgeRunners: true,
		})
		if code != http.StatusOK {
			t.Fatalf("second PUT status = %d, want 200: %s", code, body)
		}
		if err := runnerPaired(context.Background(), s, "hanzo", "hanzoai"); !errors.Is(err, cloud.ErrRunnerRefused) {
			t.Errorf("DisableForgeRunners=true did not refuse hanzo:hanzoai: %v", err)
		}

		rows, _, err := trail.Query(context.Background(), audit.Filter{Action: "platform.settings.set"})
		if err != nil {
			t.Fatalf("audit query: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("audit rows = %d, want 2", len(rows))
		}
		var sawBefore bool
		for _, r := range rows {
			if r.Actor.Org != "admin" || r.Actor.Sub != "admin/z" || !r.Auth.IsAdmin {
				t.Errorf("unexpected audit actor/auth: %+v %+v", r.Actor, r.Auth)
			}
			if len(r.Before) > 0 {
				sawBefore = true
			}
		}
		if !sawBefore {
			t.Errorf("second platform.settings.set audit record missing Before snapshot")
		}
	})
}
