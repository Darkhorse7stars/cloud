package zt

import (
	"os"
	"path/filepath"
	"testing"
)

func writeBundle(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("stub-"+name), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func TestResolvePQTLSFiles_AutoLoadsDefaultDir(t *testing.T) {
	dir := t.TempDir()
	writeBundle(t, dir, "tls.crt", "tls.key", "ca.crt")
	t.Cleanup(SetDefaultPQTLSPathForTest(dir))
	t.Setenv(envHanzoZAPTLSCert, "")
	t.Setenv(envHanzoZAPTLSKey, "")
	t.Setenv(envHanzoZAPTLSCA, "")
	t.Setenv(envHanzoZAPTLSServerName, "")
	t.Setenv(envHanzoPQTLSDir, "")

	got, err := ResolvePQTLSFiles(PQTLSFiles{})
	if err != nil {
		t.Fatalf("ResolvePQTLSFiles: %v", err)
	}
	if got.CertFile != filepath.Join(dir, "tls.crt") ||
		got.KeyFile != filepath.Join(dir, "tls.key") ||
		got.CAFile != filepath.Join(dir, "ca.crt") {
		t.Fatalf("got %+v, want files under %s", got, dir)
	}
}

func TestResolvePQTLSFiles_AbsentDefaultDirReturnsEmpty(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	t.Cleanup(SetDefaultPQTLSPathForTest(missing))
	t.Setenv(envHanzoZAPTLSCert, "")
	t.Setenv(envHanzoZAPTLSKey, "")
	t.Setenv(envHanzoZAPTLSCA, "")
	t.Setenv(envHanzoPQTLSDir, "")

	got, err := ResolvePQTLSFiles(PQTLSFiles{})
	if err != nil {
		t.Fatalf("absent default dir must not error, got: %v", err)
	}
	if got.CertFile != "" || got.KeyFile != "" || got.CAFile != "" {
		t.Fatalf("expected empty paths for absent default dir, got %+v", got)
	}
}

func TestResolvePQTLSFiles_Precedence(t *testing.T) {
	defDir := t.TempDir()
	writeBundle(t, defDir, "tls.crt", "tls.key", "ca.crt")
	envDir := t.TempDir()
	writeBundle(t, envDir, "tls.crt", "tls.key", "ca.crt")
	t.Cleanup(SetDefaultPQTLSPathForTest(defDir))

	// HANZO_PQ_TLS_DIR overrides DefaultPQTLSPath.
	t.Setenv(envHanzoZAPTLSCert, "")
	t.Setenv(envHanzoZAPTLSKey, "")
	t.Setenv(envHanzoZAPTLSCA, "")
	t.Setenv(envHanzoPQTLSDir, envDir)

	got, err := ResolvePQTLSFiles(PQTLSFiles{})
	if err != nil {
		t.Fatalf("ResolvePQTLSFiles(HANZO_PQ_TLS_DIR): %v", err)
	}
	if got.CertFile != filepath.Join(envDir, "tls.crt") || got.CAFile != filepath.Join(envDir, "ca.crt") {
		t.Fatalf("HANZO_PQ_TLS_DIR must override default dir, got %+v", got)
	}

	// HANZO_ZAP_TLS_* overrides HANZO_PQ_TLS_DIR.
	t.Setenv(envHanzoZAPTLSCert, "/env/c.crt")
	t.Setenv(envHanzoZAPTLSKey, "/env/c.key")
	t.Setenv(envHanzoZAPTLSCA, "/env/ca.crt")
	t.Setenv(envHanzoZAPTLSServerName, "custom.internal")
	got, err = ResolvePQTLSFiles(PQTLSFiles{})
	if err != nil {
		t.Fatalf("ResolvePQTLSFiles(HANZO_ZAP_TLS_*): %v", err)
	}
	if got.CertFile != "/env/c.crt" || got.KeyFile != "/env/c.key" || got.CAFile != "/env/ca.crt" || got.ServerName != "custom.internal" {
		t.Fatalf("HANZO_ZAP_TLS_* must override dir, got %+v", got)
	}

	// Explicit opts override env vars.
	got, err = ResolvePQTLSFiles(PQTLSFiles{
		CertFile:   "/svc/c.crt",
		KeyFile:    "/svc/c.key",
		CAFile:     "/svc/ca.crt",
		ServerName: "svc.internal",
	})
	if err != nil {
		t.Fatalf("ResolvePQTLSFiles(explicit): %v", err)
	}
	if got.CertFile != "/svc/c.crt" || got.KeyFile != "/svc/c.key" || got.CAFile != "/svc/ca.crt" || got.ServerName != "svc.internal" {
		t.Fatalf("explicit opts must win, got %+v", got)
	}
}

func TestResolvePQTLSFiles_PartialKeypairFailsClosed(t *testing.T) {
	defDir := t.TempDir()
	writeBundle(t, defDir, "tls.crt") // missing tls.key
	t.Cleanup(SetDefaultPQTLSPathForTest(defDir))
	t.Setenv(envHanzoZAPTLSCert, "")
	t.Setenv(envHanzoZAPTLSKey, "")
	t.Setenv(envHanzoZAPTLSCA, "")
	t.Setenv(envHanzoPQTLSDir, "")

	if _, err := ResolvePQTLSFiles(PQTLSFiles{}); err == nil {
		t.Fatal("partial bundle in default dir must fail closed")
	}

	// Explicit cert without key must fail closed even when default dir is complete.
	writeBundle(t, defDir, "tls.key", "ca.crt")
	t.Setenv(envHanzoZAPTLSCert, "/only/cert.crt")
	if _, err := ResolvePQTLSFiles(PQTLSFiles{}); err == nil {
		t.Fatal("explicit cert without key must fail closed")
	}
}
