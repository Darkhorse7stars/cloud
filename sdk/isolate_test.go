// Copyright © 2026 Hanzo AI. MIT License.

package cloud

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/readiness"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestTryMountWithDeadlineCleansUpPartialResourcesOnFailureAndLateTimeout(t *testing.T) {
	var opened atomic.Int32
	var closed atomic.Int32

	// 1. Failed spec.Use must invoke def.OnShutdown to release partial pools/workers.
	failSpec := Plugin{
		Name: "partialfail",
		Use: func(app Router, _ Deps) error {
			opened.Add(1)
			app.OnShutdown(func(context.Context) error {
				closed.Add(1)
				return nil
			})
			return errors.New("boom after opening db pool")
		},
	}
	if _, err, _ := tryMountWithDeadline(failSpec, Deps{}, []string{"/v1/partialfail"}, time.Second); err == nil {
		t.Fatal("expected error from partialfail")
	}
	if opened.Load() != 1 || closed.Load() != 1 {
		t.Fatalf("partialfail cleanup: opened=%d closed=%d, want 1/1", opened.Load(), closed.Load())
	}

	// 2. Late completion after deadline expiry must still clean up its abandoned app.
	release := make(chan struct{})
	lateDone := make(chan struct{})
	lateSpec := Plugin{
		Name: "latemount",
		Use: func(app Router, _ Deps) error {
			opened.Add(1)
			app.OnShutdown(func(context.Context) error {
				closed.Add(1)
				close(lateDone)
				return nil
			})
			<-release
			app.Group("/v1/latemount").Raw(http.MethodGet, "/ok", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"ok": "yes"})
			})
			return nil
		},
	}
	_, err, _ := tryMountWithDeadline(lateSpec, Deps{}, []string{"/v1/latemount"}, 30*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "init deadline exceeded") {
		t.Fatalf("expected deadline error, got %v", err)
	}
	close(release)
	select {
	case <-lateDone:
	case <-time.After(2 * time.Second):
		t.Fatal("abandoned late-returning mount app was never shut down (resource leak)")
	}
	if opened.Load() != 2 || closed.Load() != 2 {
		t.Fatalf("latemount cleanup: opened=%d closed=%d, want 2/2", opened.Load(), closed.Load())
	}
}

func TestDegradedSlotTearsDownHotMountedAppAndRedactsSecrets(t *testing.T) {
	origInit, origMax, origTimeout := PluginRetryInitial, PluginRetryMax, PluginInitTimeout
	PluginRetryInitial = 20 * time.Millisecond
	PluginRetryMax = 50 * time.Millisecond
	PluginInitTimeout = time.Second
	t.Cleanup(func() {
		PluginRetryInitial = origInit
		PluginRetryMax = origMax
		PluginInitTimeout = origTimeout
		readiness.Clear("hotleak")
	})

	var attempts atomic.Int32
	var appClosed atomic.Int32

	spec := Plugin{
		Name: "hotleak",
		Use: func(app Router, _ Deps) error {
			n := attempts.Add(1)
			app.OnShutdown(func(context.Context) error {
				appClosed.Add(1)
				return nil
			})
			if n < 2 {
				return errors.New("connect https://ak:topsecret@s3:9000/base: refused")
			}
			app.Group("/v1/hotleak").Raw(http.MethodGet, "/ok", func(c *zip.Ctx) error {
				return c.JSON(http.StatusOK, map[string]string{"ok": "yes"})
			})
			return nil
		},
	}

	hostApp := zip.New(zip.Config{ReadBufferSize: 16 << 10, AppName: "test-host", Logger: luxlog.Default(), DisableStartupMessage: true})
	installDegradedSlot(hostApp, spec, Deps{}, []string{"/v1/hotleak"},
		errors.New("connect https://ak:topsecret@s3:9000/base: refused"), luxlog.Default())

	if reason := readiness.Degradations()["hotleak"]; strings.Contains(reason, "topsecret") {
		t.Fatalf("unredacted secret in readiness.Degradations(): %q", reason)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, degraded := readiness.Degradations()["hotleak"]; !degraded {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, degraded := readiness.Degradations()["hotleak"]; degraded {
		t.Fatal("hotleak did not recover to ready")
	}

	// Failed attempt 1 must have already run OnShutdown (appClosed == 1).
	if got := appClosed.Load(); got != 1 {
		t.Fatalf("failed retry cleanup count = %d, want 1", got)
	}

	// Host shutdown must shut down the hot-mounted live app too (appClosed == 2).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hostApp.ShutdownWithContext(ctx); err != nil {
		t.Fatalf("hostApp.ShutdownWithContext: %v", err)
	}
	if got := appClosed.Load(); got != 2 {
		t.Fatalf("total OnShutdown count after host shutdown = %d, want 2 (1 failed retry + 1 live app)", got)
	}
}
