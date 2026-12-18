// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/object"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type fakeS3Store struct {
	*object.Local
	url string
}

func (f *fakeS3Store) Delegate() (object.Delegation, bool) {
	return object.Delegation{
		URL:       f.url,
		Region:    "us-east-1",
		AccessKey: "test-key",
		Secret:    "test-secret",
		PathStyle: true,
	}, true
}

func (f *fakeS3Store) Ensure(ctx context.Context, bucket string) error {
	rq, err := http.NewRequestWithContext(ctx, http.MethodHead, f.url+"/"+bucket+"/", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("s3 HEAD %s: status %d", bucket, resp.StatusCode)
	}
	return nil
}

var (
	testS3RegisterOnce sync.Once
	testS3Target       atomic.Pointer[fakeS3Store]
)

func installTestS3Driver(store *fakeS3Store) {
	testS3Target.Store(store)
	testS3RegisterOnce.Do(func() {
		object.Register(object.Driver{
			Name: "test-s3-degrade",
			Open: func() (object.Store, bool, error) {
				if os.Getenv(object.ConfigEnv) == "" {
					return nil, false, nil
				}
				s := testS3Target.Load()
				if s == nil {
					return nil, false, nil
				}
				return s, true, nil
			},
		})
	})
}

// TestPlatformWaitlistDegradesGracefullyWhenS3Down proves that an unreachable
// S3 endpoint (connection reset or 503) during boot does NOT crash base.Use or
// the host cloud process: independent APIs (/v1/models, /healthz) stay up,
// /v1/base/health reports degraded, /v1/waitlist/* answers 503, and once S3
// recovers the background exponential-backoff loop brings waitlist online.
func TestPlatformWaitlistDegradesGracefullyWhenS3Down(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode int32 // 1 = connection reset, 2 = HTTP 503
	}{
		{name: "connection_reset", mode: 1},
		{name: "http_503", mode: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mode atomic.Int32
			mode.Store(tc.mode)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				default:
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer srv.Close()

			prevInitial, prevMax := platformRetryInitial, platformRetryMax
			platformRetryInitial = 20 * time.Millisecond
			platformRetryMax = 80 * time.Millisecond
			t.Cleanup(func() {
				platformRetryInitial = prevInitial
				platformRetryMax = prevMax
			})

			dataDir := t.TempDir()
			installTestS3Driver(&fakeS3Store{Local: &object.Local{Dir: dataDir}, url: srv.URL})
			t.Cleanup(func() { testS3Target.Store(nil) })

			t.Setenv("CLOUD_BASE_EMBED", "1")
			t.Setenv("BASE_API_PREFIX", apiPrefix)
			t.Setenv("CLOUD_DATA_DIR", dataDir)
			t.Setenv("S3_ADMIN_ACCESS_KEY", "test-"+tc.name)

			app := zip.New(zip.Config{Logger: luxlog.New("test")})
			// Independent host routes that MUST stay up even when S3 is down.
			app.Raw(http.MethodGet, "/healthz", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
			})
			app.Raw(http.MethodGet, "/v1/models", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]any{"object": "list", "data": []any{}})
			})

			if err := Use(app, cloud.Deps{}); err != nil {
				t.Fatalf("base.Use must degrade gracefully when S3 fails (%s), got fatal error: %v", tc.name, err)
			}
			t.Cleanup(func() { _ = Shutdown(context.Background()) })

			// 1. Independent APIs stay 200 OK.
			for _, path := range []string{"/healthz", "/v1/models"} {
				code, body := req(t, app, http.MethodGet, path, "", nil)
				if code != http.StatusOK {
					t.Fatalf("GET %s want 200 while S3 down, got %d (%s)", path, code, body)
				}
			}

			// 2. /v1/base/health answers 200 with status="degraded".
			code, body := req(t, app, http.MethodGet, "/v1/base/health", "", nil)
			if code != http.StatusOK {
				t.Fatalf("GET /v1/base/health want 200, got %d (%s)", code, body)
			}
			var h baseHealth
			if err := json.Unmarshal(body, &h); err != nil || h.Status != "degraded" {
				t.Fatalf("GET /v1/base/health want status=degraded, got %s (err=%v)", body, err)
			}

			// 3. /v1/waitlist/* answers 503 while degraded.
			code, body = req(t, app, http.MethodGet, "/v1/waitlist/status", "", nil)
			if code != http.StatusServiceUnavailable {
				t.Fatalf("GET /v1/waitlist/status want 503 while degraded, got %d (%s)", code, body)
			}

			// 4. S3 recovers -> background retry brings platform waitlist online.
			mode.Store(0)
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				code, body = req(t, app, http.MethodGet, "/v1/base/health", "", nil)
				var cur baseHealth
				if code == http.StatusOK && json.Unmarshal(body, &cur) == nil && cur.Status == "ok" {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			code, body = req(t, app, http.MethodGet, "/v1/base/health", "", nil)
			if err := json.Unmarshal(body, &h); err != nil || h.Status != "ok" {
				t.Fatalf("expected /v1/base/health to recover to status=ok, got %d %s", code, body)
			}
			code, _ = req(t, app, http.MethodGet, "/v1/waitlist/status", "", nil)
			if code == http.StatusServiceUnavailable {
				t.Fatalf("expected /v1/waitlist/status to recover from 503 after S3 recovery")
			}
		})
	}
}
