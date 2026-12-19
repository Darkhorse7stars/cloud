// Copyright © 2026 Hanzo AI. MIT License.

package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/manifest/profile"
)

func TestCoreBinaryLinksOnlyCoreAndNothingPrivate(t *testing.T) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("test binary carries no build info")
	}
	privatePrefixes := []string{
		"github.com/" + "hanzo-inc/",
		"github.com/hanzoai/" + "plans",
		"github.com/hanzoai/" + "pricing",
		"github.com/hanzoai/" + "licensing",
		"github.com/hanzoai/" + "newsletter",
		"github.com/hanzoai/" + "git",
		"github.com/luxfi/" + "aml",
		"lux.network/" + "aml",
		"github.com/" + "lux-private/",
		"github.com/luxfi/" + "private",
		"lux.network/" + "private",
	}
	for _, dep := range info.Deps {
		for _, prefix := range privatePrefixes {
			if dep.Path == prefix || strings.HasPrefix(dep.Path, prefix+"/") || (strings.HasSuffix(prefix, "/") && strings.HasPrefix(dep.Path, prefix)) {
				t.Errorf("core binary links private module %s", dep.Path)
			}
		}
	}

	cmd := exec.Command("go", "list", "-deps", ".")
	cmd.Env = append(cmd.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	forbidden := map[string]bool{
		"hanzo.ai/cloud/cmd/cloud/full":      true,
		"hanzo.ai/cloud/apps/commerce":       true,
		"hanzo.ai/cloud/apps/dns":            true,
		"hanzo.ai/cloud/apps/skills":         true,
		"hanzo.ai/cloud/apps/workflow":       true,
		"hanzo.ai/cloud/apps/billing":        true,
		"hanzo.ai/cloud/apps/auto":           true,
		"hanzo.ai/cloud/apps/flow":           true,
		"hanzo.ai/cloud/apps/allowance":      true,
		"hanzo.ai/cloud/apps/prompt":         true,
		"hanzo.ai/cloud/apps/webhook":        true,
		"hanzo.ai/cloud/apps/usage":          true,
		"hanzo.ai/cloud/apps/destination":    true,
		"hanzo.ai/cloud/apps/pref":           true,
		"hanzo.ai/cloud/apps/device":         true,
		"hanzo.ai/cloud/apps/notify":         true,
		"hanzo.ai/cloud/apps/entitlement":    true,
		"hanzo.ai/cloud/apps/registry":       true,
		"hanzo.ai/cloud/apps/compliance":     true,
		"hanzo.ai/cloud/apps/reward":         true,
		"hanzo.ai/cloud/apps/triage":         true,
		"hanzo.ai/cloud/apps/agents/compose": true,
		"hanzo.ai/cloud/apps/environment":    true,
		"hanzo.ai/cloud/apps/git":            true,
		"hanzo.ai/cloud/apps/transport":      true,
		"hanzo.ai/cloud/apps/research":       true,
		"hanzo.ai/cloud/apps/science":        true,
		"hanzo.ai/cloud/apps/train":          true,
	}
	for pkg := range strings.FieldsSeq(string(out)) {
		if forbidden[pkg] {
			t.Errorf("cmd/cloud-core must not link non-core package %s", pkg)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestCoreBinaryBootSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary boot smoke test in -short mode")
	}
	bin := filepath.Join(t.TempDir(), "cloud-core")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(build.Environ(), "CGO_ENABLED=1", "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build cloud-core: %v\n%s", err, out)
	}

	httpAddr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	zapAddr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	dataDir := t.TempDir()
	runDir := t.TempDir()
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	cmd := exec.Command(bin, "--listen", httpAddr, "--zap", zapAddr)
	cmd.Env = append(os.Environ(),
		"CLOUD_BRAND=hanzo",
		"CLOUD_IAM_ISSUER=https://hanzo.id",
		"IAM_ISSUER=https://hanzo.id",
		"CLOUD_DATA_DIR="+dataDir,
		"ZIP_RUNTIME_DIR="+runDir,
		"CLOUD_MASTER_KEY="+key,
		"CLOUD_SQL_DSN=",
		"O11Y_PROBES=false",
		"O11Y_UPSTREAM=http://127.0.0.1:1",
		"CLOUD_KMS_ADDR=http://127.0.0.1:1",
		"CLOUD_PROFILE="+profile.Core.String(),
		"CLOUD_PLUGINS=",
	)
	var logBuf strings.Builder
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start cloud-core: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(os.Interrupt)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
	})

	baseURL := "http://" + httpAddr
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("cloud-core did not become healthy in 20s; logs:\n%s", logBuf.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Core routes must answer clean JSON (never 500, never HTML, never 404 not_enabled).
	// External-backend-dependent health endpoints (s3, o11y, event) degrade with 502/503
	// when S3/o11y/NATS/datastore are absent; everything else must be < 500.
	for _, tc := range []struct {
		path  string
		allow map[int]bool
	}{
		{"/healthz", map[int]bool{http.StatusOK: true}},
		{"/v1/openapi.json", map[int]bool{http.StatusOK: true}},
		{"/v1/platform/capabilities", map[int]bool{http.StatusOK: true}},
		{"/v1/iam/health", map[int]bool{http.StatusOK: true, http.StatusServiceUnavailable: true}},
		{"/v1/base/health", map[int]bool{http.StatusOK: true}},
		{"/v1/s3/health", map[int]bool{http.StatusOK: true, http.StatusServiceUnavailable: true}},
		{"/v1/o11y/health", map[int]bool{http.StatusOK: true, http.StatusBadGateway: true, http.StatusServiceUnavailable: true}},
		{"/v1/project/health", map[int]bool{http.StatusOK: true}},
		{"/v1/task/health", map[int]bool{http.StatusOK: true}},
		{"/v1/event/health", map[int]bool{http.StatusOK: true, http.StatusServiceUnavailable: true}},
		{"/v1/settings/health", map[int]bool{http.StatusOK: true}},
		{"/v1/models", map[int]bool{http.StatusOK: true, http.StatusUnauthorized: true}},
	} {
		resp, err := client.Get(baseURL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !tc.allow[resp.StatusCode] {
			t.Errorf("core route GET %s returned %d (want %v): %s", tc.path, resp.StatusCode, tc.allow, body)
		}
		if strings.Contains(string(body), "<html") {
			t.Errorf("core route GET %s fell through to HTML: %.160s", tc.path, body)
		}
		if strings.Contains(string(body), `"not_enabled"`) {
			t.Errorf("core route GET %s returned not_enabled: %s", tc.path, body)
		}
	}

	// Capabilities document must reflect core enabled and commerce unavailable.
	capResp, err := client.Get(baseURL + "/v1/platform/capabilities")
	if err != nil {
		t.Fatalf("GET /v1/platform/capabilities: %v", err)
	}
	var capDoc struct {
		Capabilities map[string]struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		} `json:"capabilities"`
	}
	if err := json.NewDecoder(capResp.Body).Decode(&capDoc); err != nil {
		_ = capResp.Body.Close()
		t.Fatalf("decode capabilities: %v", err)
	}
	_ = capResp.Body.Close()
	for _, name := range []string{"base", "s3", "o11y", "project", "task", "event", "settings", "ai", "kms"} {
		if !capDoc.Capabilities[name].Available {
			t.Errorf("core capability %q reported unavailable: %+v", name, capDoc.Capabilities[name])
		}
	}
	// On a fresh empty CLOUD_DATA_DIR with no iam.db, iam deliberately stays degraded
	// (503 iam_no_store, reason="unavailable") rather than minting an empty identity DB.
	if iam := capDoc.Capabilities["iam"]; !iam.Available && iam.Reason != "unavailable" {
		t.Errorf("core capability \"iam\" unexpected status: %+v", iam)
	}
	for _, name := range []string{"commerce", "dns", "billing", "sandbox"} {
		if capDoc.Capabilities[name].Available {
			t.Errorf("non-core capability %q must be unavailable in core profile", name)
		}
	}

	// Non-core routes must return 404 not_enabled.
	for _, path := range []string{
		"/v1/commerce/health",
		"/v1/dns/health",
		"/v1/billing/plans",
		"/.well-known/acp.json",
		"/v1/sandbox/health",
	} {
		resp, err := client.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("non-core GET %s = %d %s, want 404 not_enabled", path, resp.StatusCode, body)
			continue
		}
		var errPayload map[string]string
		if err := json.Unmarshal(body, &errPayload); err != nil || errPayload["error"] != "not_enabled" {
			t.Errorf("non-core GET %s body = %s, want error=not_enabled", path, body)
		}
	}
}
