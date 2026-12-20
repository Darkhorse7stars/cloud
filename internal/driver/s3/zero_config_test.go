package s3

import (
	"os"
	"path/filepath"
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestZeroConfigS3DefaultsToZTInClusterMode(t *testing.T) {
	t.Setenv("S3_ADMIN_ACCESS_KEY", "ak-test")
	t.Setenv("S3_ADMIN_SECRET_KEY", "sk-test")
	t.Setenv("S3_ADMIN_ENDPOINT", "")
	t.Setenv("S3_ZAP_ENDPOINT", "")
	t.Setenv("S3_ZAP_ADDR", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "kubernetes.default.svc")
	t.Setenv("ZT_CONTROLLER_URL", "")

	a := New()
	if !a.ZAPConfigured() || a.ZAPEndpoint() != cloudzt.DefaultS3Endpoint {
		t.Fatalf("cluster mode zero-config S3 => ZAPConfigured=%v ZAPEndpoint=%q, want true %q",
			a.ZAPConfigured(), a.ZAPEndpoint(), cloudzt.DefaultS3Endpoint)
	}

	// Explicit S3_ZAP_ENDPOINT still overrides.
	t.Setenv("S3_ZAP_ENDPOINT", "zap+pq://s3-custom.internal:18901")
	a = New()
	if a.ZAPEndpoint() != "zap+pq://s3-custom.internal:18901" {
		t.Fatalf("explicit S3_ZAP_ENDPOINT override lost: got %q", a.ZAPEndpoint())
	}

	// Explicit BYO S3_ADMIN_ENDPOINT still stays on HTTP adapter.
	t.Setenv("S3_ZAP_ENDPOINT", "")
	t.Setenv("S3_ADMIN_ENDPOINT", "s3.amazonaws.com")
	a = New()
	if a.ZAPConfigured() {
		t.Fatalf("explicit BYO S3_ADMIN_ENDPOINT must not force ZAP, got %q", a.ZAPEndpoint())
	}
}

func TestResolveZAPTLSEnv_AutoLoadsDefaultPQTLSPath(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"tls.crt", "tls.key", "ca.crt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("stub"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(dir))
	for _, k := range []string{
		envS3ZAPTLSCert, envS3ZAPTLSKey, envS3ZAPTLSCA, envS3ZAPTLSServerName,
		envHanzoZAPTLSCert, envHanzoZAPTLSKey, envHanzoZAPTLSCA, envHanzoZAPTLSServerName,
		envHanzoPQTLSDIR,
	} {
		t.Setenv(k, "")
	}

	cert, key, ca, _, err := resolveZAPTLSEnv()
	if err != nil {
		t.Fatalf("resolveZAPTLSEnv: %v", err)
	}
	if cert != filepath.Join(dir, "tls.crt") || key != filepath.Join(dir, "tls.key") || ca != filepath.Join(dir, "ca.crt") {
		t.Fatalf("auto-load paths = (%q, %q, %q), want under %q", cert, key, ca, dir)
	}
}
