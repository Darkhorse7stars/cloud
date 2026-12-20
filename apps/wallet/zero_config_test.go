package wallet

import (
	"os"
	"path/filepath"
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestZeroConfigMPCDefaultsToZTInClusterMode(t *testing.T) {
	t.Setenv(envMPCZAPAddr, "")
	t.Setenv(envMPCAddr, "")
	t.Setenv(envSafeAPIAddr, "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("ZT_CONTROLLER_URL", "")

	// Outside cluster/ZT mode: fail closed (no default nodes).
	if nodes := resolveMPCNodes(); len(nodes) != 0 {
		t.Fatalf("outside cluster mode resolveMPCNodes()=%v, want empty", nodes)
	}
	if safe := resolveSafeAPIAddr(); safe != "" {
		t.Fatalf("outside cluster mode resolveSafeAPIAddr()=%q, want empty", safe)
	}

	// Inside cluster mode: defaults cleanly to zt://mpc and zt://mpc-api.
	t.Setenv("KUBERNETES_SERVICE_HOST", "kubernetes.default.svc")
	nodes := resolveMPCNodes()
	if len(nodes) != 1 || nodes[0] != cloudzt.DefaultMPCEndpoint {
		t.Fatalf("cluster mode resolveMPCNodes()=%v, want [%s]", nodes, cloudzt.DefaultMPCEndpoint)
	}
	if safe := resolveSafeAPIAddr(); safe != cloudzt.DefaultMPCAPIEndpoint {
		t.Fatalf("cluster mode resolveSafeAPIAddr()=%q, want %q", safe, cloudzt.DefaultMPCAPIEndpoint)
	}

	// Explicit overrides take precedence.
	t.Setenv(envMPCZAPAddr, "zap+pq://mpc-override:9801")
	t.Setenv(envSafeAPIAddr, "https://mpc-api-override:8081")
	nodes = resolveMPCNodes()
	if len(nodes) != 1 || nodes[0] != "zap+pq://mpc-override:9801" {
		t.Fatalf("explicit MPC override lost: %v", nodes)
	}
	if safe := resolveSafeAPIAddr(); safe != "https://mpc-api-override:8081" {
		t.Fatalf("explicit Safe API override lost: %q", safe)
	}
}

func TestLoadMPCZAPClientTLS_AutoLoadsDefaultPathWhenAbsentReturnsNil(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-certs")
	t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(missing))
	for _, k := range []string{envMPCZAPTLSCert, envMPCZAPTLSKey, envMPCZAPTLSCA, envMPCZAPTLSServerName, envMPCPQTLSDir} {
		t.Setenv(k, "")
	}

	cfg, err := loadMPCZAPClientTLS("mpc")
	if err != nil || cfg != nil {
		t.Fatalf("absent default dir => (nil, nil), got (%v, %v)", cfg, err)
	}

	// Partial bundle in default dir fails closed rather than silently falling back.
	partial := t.TempDir()
	if err := os.WriteFile(filepath.Join(partial, "tls.crt"), []byte("not-a-cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cloudzt.SetDefaultPQTLSPathForTest(partial))
	if _, err := loadMPCZAPClientTLS("mpc"); err == nil {
		t.Fatal("partial bundle in default PQ TLS dir must fail closed")
	}
}
