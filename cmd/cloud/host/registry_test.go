// Copyright © 2026 Hanzo AI. MIT License.

package host

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"hanzo.ai/cloud/cmd/cloud/core"
	"hanzo.ai/cloud/cmd/cloud/full"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/manifest/profile"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"zap-proto.io/zip"
)

func TestRegisterIdempotentAndDisjoint(t *testing.T) {
	coreNames := map[string]bool{}
	coreSeen := []string{}
	core.Register(func(p cloud.Plugin) {
		if coreNames[p.Name] {
			t.Fatalf("core registered duplicate plugin %q", p.Name)
		}
		coreNames[p.Name] = true
		coreSeen = append(coreSeen, p.Name)
	})
	if len(coreSeen) != len(profile.CoreNames())-1 {
		t.Fatalf("core registered %d plugins, want %d (core minus out-of-process kms)", len(coreSeen), len(profile.CoreNames())-1)
	}
	if coreNames["kms"] {
		t.Fatal("kms must stay out of process and not be registered in core")
	}

	fullNames := map[string]int{}
	full.Register(func(p cloud.Plugin) {
		fullNames[p.Name]++
	})
	for name, count := range fullNames {
		if count != 1 {
			t.Fatalf("full registered %q %d times, want 1", name, count)
		}
	}
	for name := range coreNames {
		if fullNames[name] != 1 {
			t.Fatalf("full must include core plugin %q once, got %d", name, fullNames[name])
		}
	}

	before := len(registry)
	full.Register(Register)
	core.Register(Register)
	if len(registry) != before {
		t.Fatalf("re-registering changed registry size from %d to %d", before, len(registry))
	}
}

func TestHostHasZeroDirectAppsImports(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", `{{join .Imports "\n"}}`, ".")
	cmd.Env = append(cmd.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list imports: %v", err)
	}
	for line := range strings.FieldsSeq(string(out)) {
		if strings.Contains(line, "/apps/") || strings.HasSuffix(line, "/apps") {
			t.Errorf("cmd/cloud/host directly imports apps package %s", line)
		}
	}
}

func TestNotEnabledMiddleware(t *testing.T) {
	coreApps, err := selectApps(manifest.Apps, profile.Core, "")
	if err != nil {
		t.Fatal(err)
	}
	app := zip.New(zip.Config{AppName: "profile-test", DisableStartupMessage: true})
	app.Use(notEnabledMiddleware(manifest.Apps, coreApps))
	app.Raw(http.MethodGet, "/*", func(c *zip.Ctx) error {
		return c.JSON(http.StatusOK, map[string]string{"pass": c.Path()})
	})

	for _, blocked := range []string{
		"/v1/commerce/health",
		"/v1/commerce/cart",
		"/.well-known/acp.json",
		"/.well-known/ucp",
		"/v1/dns/health",
		"/v1/billing/plans",
		"/v1/platform/projects",
		"/v1/sandbox/exec",
	} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, blocked, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", blocked, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d %s, want 404 not_enabled", blocked, resp.StatusCode, body)
		}
		var payload map[string]string
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("GET %s non-JSON body: %s", blocked, body)
		}
		if payload["error"] != "not_enabled" || payload["code"] != "not_enabled" || payload["plugin"] == "" {
			t.Fatalf("GET %s unexpected payload: %+v", blocked, payload)
		}
	}

	for _, allowed := range []string{
		"/healthz",
		"/health",
		"/v1/health",
		"/readyz",
		"/v1/openapi.json",
		"/v1/platform/capabilities",
		"/v1/graphql",
		"/v1/mcp",
		"/v1/iam/health",
		"/v1/base/health",
		"/v1/models",
		"/v1/object/signed/test",
	} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, allowed, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", allowed, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d %s, want 200 passthrough", allowed, resp.StatusCode, body)
		}
	}

	// Longest-prefix ownership: disabling ai (/v1) must not block iam (/v1/iam).
	noAIApps, err := selectApps(manifest.Apps, profile.Full, "-ai")
	if err != nil {
		t.Fatal(err)
	}
	noAIApp := zip.New(zip.Config{AppName: "no-ai-test", DisableStartupMessage: true})
	noAIApp.Use(notEnabledMiddleware(manifest.Apps, noAIApps))
	noAIApp.Raw(http.MethodGet, "/*", func(c *zip.Ctx) error {
		return c.JSON(http.StatusOK, map[string]string{"pass": c.Path()})
	})
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/v1/health", http.StatusOK},
		{"/v1/iam/health", http.StatusOK},
		{"/v1/commerce/health", http.StatusOK},
		{"/v1/object/b/k", http.StatusOK},
		{"/v1/models", http.StatusNotFound},
	} {
		resp, err := noAIApp.Test(httptest.NewRequest(http.MethodGet, tc.path, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("full -ai GET %s = %d, want %d", tc.path, resp.StatusCode, tc.want)
		}
	}
}

func TestRunRejectsInvalidProfileConfig(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	for _, tc := range []struct {
		name    string
		profile string
		plugins string
		wantErr string
	}{
		{"bad profile", "minimal", "", "unknown CLOUD_PROFILE"},
		{"unknown plugin", "core", "+doesnotexist", "unknown plugin"},
		{"mixed list and delta", "full", "iam,+s3", "mixes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLOUD_PROFILE", tc.profile)
			t.Setenv("CLOUD_PLUGINS", tc.plugins)
			err := run("127.0.0.1:0", "127.0.0.1:0")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("run() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestFullProfileRouteRegistryNoCollisions(t *testing.T) {
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_IAM_ISSUER", "https://hanzo.id")
	t.Setenv("IAM_ISSUER", "https://hanzo.id")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("CLOUD_MASTER_KEY", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	t.Setenv("CLOUD_SQL_DSN", "")
	t.Setenv("O11Y_PROBES", "false")
	t.Setenv("O11Y_UPSTREAM", "http://127.0.0.1:1")
	t.Setenv("CLOUD_KMS_ADDR", "http://127.0.0.1:1")
	t.Setenv("CLOUD_PROFILE", "full")
	t.Setenv("CLOUD_PLUGINS", "")

	full.Register(Register)
	selected, err := selectApps(manifest.Apps, profile.Full, "")
	if err != nil {
		t.Fatalf("selectApps(full): %v", err)
	}
	if err := VerifyRegistry(selected); err != nil {
		t.Fatalf("full profile route registry collision: %v", err)
	}
}

func TestV1HealthEndpointAndCoreRegistryNoCollisions(t *testing.T) {
	app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
	health(app)

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if err != nil {
		t.Fatalf("GET /v1/health: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/health = %d %s, want 200", resp.StatusCode, body)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("GET /v1/health non-JSON body: %s", body)
	}
	if payload["status"] != "ok" {
		t.Fatalf("GET /v1/health status = %v, want ok (body=%s)", payload["status"], body)
	}
	if _, ok := payload["revision"]; !ok {
		t.Fatalf("GET /v1/health missing revision key (body=%s)", body)
	}

	// Verify core profile also passes VerifyRegistry with health(app) registered.
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("CLOUD_IAM_ISSUER", "https://hanzo.id")
	t.Setenv("IAM_ISSUER", "https://hanzo.id")
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	t.Setenv("CLOUD_MASTER_KEY", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	t.Setenv("CLOUD_SQL_DSN", "")
	t.Setenv("CLOUD_KMS_ADDR", "http://127.0.0.1:1")
	t.Setenv("CLOUD_PROFILE", "core")
	t.Setenv("CLOUD_PLUGINS", "")

	core.Register(Register)
	selected, err := selectApps(manifest.Apps, profile.Core, "")
	if err != nil {
		t.Fatalf("selectApps(core): %v", err)
	}
	if err := VerifyRegistry(selected); err != nil {
		t.Fatalf("core profile route registry collision: %v", err)
	}
}
