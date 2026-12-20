// Copyright © 2026 Hanzo AI. MIT License.

package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/readiness"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestFailureInjectionOptionalSubsystemIsolation proves that a non-required
// storage/S3 subsystem failing with connection reset, HTTP 503, or init timeout
// never crashes Cloud boot:
//   - /healthz stays 200 (pure liveness)
//   - independent APIs (iam, models, sql, kv, tasks) stay 200
//   - /v1/health and /readyz report the degraded subsystem explicitly
//   - /v1/<name>/health reports status=degraded + reason
//   - degraded subsystem routes answer fail-honest 503
//   - circuit breaker prevents a retry storm (bounded attempts + trips to open)
//   - when the dependency recovers, the subsystem hot-mounts and clears degraded
//     state with zero process restart.
func TestFailureInjectionOptionalSubsystemIsolation(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode int32 // 1 = connection_reset, 2 = http_503, 3 = init_timeout
	}{
		{name: "connection_reset", mode: 1},
		{name: "http_503", mode: 2},
		{name: "init_timeout", mode: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prevTimeout := cloud.PluginInitTimeout
			prevInitial := cloud.PluginRetryInitial
			prevMax := cloud.PluginRetryMax
			prevThreshold := cloud.PluginBreakerThreshold
			cloud.PluginInitTimeout = 80 * time.Millisecond
			cloud.PluginRetryInitial = 25 * time.Millisecond
			cloud.PluginRetryMax = 120 * time.Millisecond
			cloud.PluginBreakerThreshold = 2
			t.Cleanup(func() {
				cloud.PluginInitTimeout = prevTimeout
				cloud.PluginRetryInitial = prevInitial
				cloud.PluginRetryMax = prevMax
				cloud.PluginBreakerThreshold = prevThreshold
				readiness.Clear("s3base")
			})

			var mode atomic.Int32
			mode.Store(tc.mode)
			var attempts atomic.Int64
			releaseHung := make(chan struct{})
			t.Cleanup(func() { close(releaseHung) })

			depSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode.Load() {
				case 1:
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
							return
						}
					}
					http.Error(w, "reset", http.StatusBadGateway)
				case 2:
					http.Error(w, "s3 unavailable", http.StatusServiceUnavailable)
				case 3:
					select {
					case <-releaseHung:
					case <-r.Context().Done():
					case <-time.After(2 * time.Second):
					}
					w.WriteHeader(http.StatusGatewayTimeout)
				default:
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer depSrv.Close()

			app := zip.New(zip.Config{ReadBufferSize: 16 << 10, AppName: "cloud-test", Logger: luxlog.New("test"), DisableStartupMessage: true})
			app.Raw(http.MethodGet, "/v1/health", func(c *zip.Ctx) error {
				if d := readiness.Degradations(); len(d) > 0 {
					b := healthBody("degraded")
					b["degraded"] = d
					return c.JSON(http.StatusOK, b)
				}
				return c.JSON(http.StatusOK, healthBody("ok"))
			})

			okPlugin := func(name, route string, required bool) cloud.Plugin {
				return cloud.Plugin{
					Name:     name,
					Price:    cloud.Free,
					Required: required,
					Prefixes: []string{"/v1/" + name},
					Use: func(r cloud.Router, _ cloud.Deps) error {
						r.Raw(http.MethodGet, route, func(c *zip.Ctx) error {
							return c.JSON(http.StatusOK, map[string]string{"service": name, "status": "ok"})
						})
						return nil
					},
				}
			}

			s3Plugin := cloud.Plugin{
				Name:       "s3base",
				Price:      cloud.Free,
				OwnsHealth: true,
				Prefixes:   []string{"/v1/s3base"},
				Use: func(r cloud.Router, _ cloud.Deps) error {
					attempts.Add(1)
					ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
					defer cancel()
					rq, _ := http.NewRequestWithContext(ctx, http.MethodHead, depSrv.URL+"/bucket/", nil)
					resp, err := http.DefaultClient.Do(rq)
					if err != nil {
						return fmt.Errorf("make the bucket base: %w", err)
					}
					_ = resp.Body.Close()
					if resp.StatusCode >= 400 {
						return fmt.Errorf("make the bucket base: status %d", resp.StatusCode)
					}
					r.Raw(http.MethodGet, "/v1/s3base/health", func(c *zip.Ctx) error {
						return c.JSON(http.StatusOK, map[string]string{"service": "s3base", "status": "ok"})
					})
					r.Raw(http.MethodGet, "/v1/s3base/objects", func(c *zip.Ctx) error {
						return c.JSON(http.StatusOK, map[string]any{"items": []string{"ok"}})
					})
					return nil
				},
			}

			specs := []cloud.Plugin{
				okPlugin("iam", "/v1/iam/ping", true),
				okPlugin("models", "/v1/models", false),
				okPlugin("sql", "/v1/sql/ping", false),
				okPlugin("kv", "/v1/kv/ping", false),
				okPlugin("tasks", "/v1/tasks/ping", false),
				s3Plugin,
			}

			bootStart := time.Now()
			if err := cloud.UseAll(app, specs, &cloud.Config{}, cloud.Deps{}); err != nil {
				t.Fatalf("UseAll must not abort on optional plugin failure (%s): %v", tc.name, err)
			}
			t.Cleanup(func() { _ = app.Shutdown() })

			if tc.mode == 3 && time.Since(bootStart) > time.Second {
				t.Fatalf("UseAll took %s on hung plugin, expected bounded init timeout", time.Since(bootStart))
			}

			// 1. Ops listener /healthz = 200 ok; /readyz = 200 degraded with degraded["s3base"].
			opsSrv := httptest.NewServer(healthMux())
			t.Cleanup(opsSrv.Close)

			checkOps := func(path string) (int, map[string]any) {
				t.Helper()
				resp, err := http.Get(opsSrv.URL + path)
				if err != nil {
					t.Fatalf("GET %s: %v", path, err)
				}
				defer resp.Body.Close()
				var m map[string]any
				if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
					t.Fatalf("decode %s: %v", path, err)
				}
				return resp.StatusCode, m
			}

			if code, body := checkOps("/healthz"); code != http.StatusOK || body["status"] != "ok" {
				t.Fatalf("/healthz = %d %v, want 200 ok", code, body)
			}
			if code, body := checkOps("/readyz"); code != http.StatusOK || body["status"] != "degraded" {
				t.Fatalf("/readyz = %d %v, want 200 degraded", code, body)
			} else if dm, ok := body["degraded"].(map[string]any); !ok || dm["s3base"] == nil {
				t.Fatalf("/readyz missing degraded[s3base]: %v", body)
			}

			callApp := func(path string) (int, []byte) {
				t.Helper()
				resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil), zip.TestConfig{Timeout: 5 * time.Second})
				if err != nil {
					t.Fatalf("app.Test %s: %v", path, err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(resp.Body)
				return resp.StatusCode, b
			}

			// 2. Independent APIs stay 200 OK.
			for _, p := range []string{"/v1/iam/ping", "/v1/models", "/v1/sql/ping", "/v1/kv/ping", "/v1/tasks/ping"} {
				if code, body := callApp(p); code != http.StatusOK {
					t.Fatalf("independent API %s = %d (%s), want 200", p, code, body)
				}
			}

			// 3. /v1/health reports degraded["s3base"].
			if code, body := callApp("/v1/health"); code != http.StatusOK || !strings.Contains(string(body), `"s3base"`) {
				t.Fatalf("/v1/health = %d %s, want 200 naming s3base", code, body)
			}

			// 4. /v1/s3base/health reports status=degraded + reason, and /v1/s3base/objects returns fail-honest 503.
			if code, body := callApp("/v1/s3base/health"); code != http.StatusOK || !strings.Contains(string(body), `"degraded"`) {
				t.Fatalf("/v1/s3base/health = %d %s, want 200 degraded", code, body)
			}
			if code, body := callApp("/v1/s3base/objects"); code != http.StatusServiceUnavailable || !strings.Contains(string(body), `"s3base unavailable: degraded"`) {
				t.Fatalf("/v1/s3base/objects = %d %s, want 503 degraded envelope", code, body)
			}

			// 5. Circuit breaker prevents retry storm: wait 200ms and ensure attempts stay bounded.
			time.Sleep(200 * time.Millisecond)
			if n := attempts.Load(); n > 12 {
				t.Fatalf("retry storm detected: %d attempts in 200ms (breaker should cap retries)", n)
			}

			// 6. Dependency recovers -> subsystem hot-mounts & clears degraded with ZERO restart.
			mode.Store(0)
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, still := readiness.Degradations()["s3base"]; !still {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if d := readiness.Degradations(); len(d) != 0 {
				t.Fatalf("expected s3base degradation cleared after recovery, still have %v", d)
			}
			if code, body := checkOps("/readyz"); code != http.StatusOK || body["status"] != "ok" {
				t.Fatalf("/readyz after recovery = %d %v, want 200 ok", code, body)
			}
			if code, body := callApp("/v1/s3base/health"); code != http.StatusOK || !strings.Contains(string(body), `"ok"`) {
				t.Fatalf("/v1/s3base/health after recovery = %d %s, want 200 ok", code, body)
			}
			if code, body := callApp("/v1/s3base/objects"); code != http.StatusOK || !strings.Contains(string(body), `"items"`) {
				t.Fatalf("/v1/s3base/objects after recovery = %d %s, want 200 items", code, body)
			}
		})
	}
}

// TestFailureInjectionRequiredSecurityFailsClosed proves that mandatory security
// subsystems (Required: true — e.g. iam, kms) MUST fail closed and abort startup
// rather than degrading or serving unprotected routes.
func TestFailureInjectionRequiredSecurityFailsClosed(t *testing.T) {
	for _, name := range []string{"iam", "kms"} {
		t.Run(name, func(t *testing.T) {
			app := zip.New(zip.Config{ReadBufferSize: 16 << 10, AppName: "cloud-sec-test", Logger: luxlog.New("test"), DisableStartupMessage: true})
			specs := []cloud.Plugin{
				{
					Name:     name,
					Price:    cloud.Free,
					Required: true,
					Prefixes: []string{"/v1/" + name},
					Use: func(cloud.Router, cloud.Deps) error {
						return errors.New("security store unreachable")
					},
				},
				{
					Name:     "models",
					Price:    cloud.Free,
					Prefixes: []string{"/v1/models"},
					Use: func(r cloud.Router, _ cloud.Deps) error {
						r.Raw(http.MethodGet, "/v1/models", func(c *zip.Ctx) error {
							return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
						})
						return nil
					},
				},
			}
			err := cloud.UseAll(app, specs, &cloud.Config{}, cloud.Deps{})
			if err == nil {
				t.Fatalf("UseAll succeeded despite Required security subsystem %q failing — MUST fail closed", name)
			}
			if !strings.Contains(err.Error(), "mount "+name) {
				t.Fatalf("unexpected error %v, want mount %s", err, name)
			}
			if app.Declares(http.MethodGet, "/v1/models") {
				t.Fatalf("unprotected route /v1/models was mounted after Required subsystem %q failed", name)
			}
		})
	}
}
