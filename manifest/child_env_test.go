package manifest

import (
	"slices"
	"strings"
	"testing"
)

func envValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v, true
		}
	}
	return "", false
}

// Regression test for SEV-1 child env inheritance: when SQL session brokering
// or the host session runtime dir is not active, child plugin Env must NOT
// overwrite CLOUD_SQL_DSN with postgres://session@localhost/session?sslmode=disable
// or KV_URL with kv://session@localhost (which caused children to dial
// 127.0.0.1:5432 and [::1]:6379).
func TestChildEnvPreservesSQLAndKVWhenSessionNotReady(t *testing.T) {
	t.Setenv(sqlDSNEnv, "postgres://cloud:secret@sql.example.com:5432/cloud?sslmode=require")
	t.Setenv(sqlAdminDSNEnv, "")
	t.Setenv("KV_URL", "zap+pq://kv.example.com:9653")
	t.Setenv("ZIP_RUNTIME_DIR", "")

	if SQLSessionReady() {
		t.Fatal("SQLSessionReady() = true without CLOUD_SQL_ADMIN_DSN and ZIP_RUNTIME_DIR")
	}
	if !DirectSQLRequired() {
		t.Fatal("DirectSQLRequired() = false when CLOUD_SQL_DSN is set without session brokering")
	}
	if KVSessionReady() {
		t.Fatal("KVSessionReady() = true without ZIP_RUNTIME_DIR")
	}

	affected := []string{
		"sandbox", "provider", "platform", "network", "engine",
		"studio", "search", "sync", "pubsub", "deploy",
		"mq", "eval", "compute",
	}
	for _, name := range affected {
		a, ok := Named(name)
		if !ok {
			t.Fatalf("missing manifest app %q", name)
		}
		p := a.Plugin()
		if v, set := envValue(p.Env, sqlDSNEnv); set {
			t.Errorf("%s: child Env overrode %s=%q without session brokering; must preserve parent DSN", name, sqlDSNEnv, v)
		}
		if v, set := envValue(p.Env, sqlConnsEnv); !set || v == "" {
			t.Errorf("%s: child Env missing %s budget", name, sqlConnsEnv)
		}
		if v, set := envValue(p.Env, "KV_URL"); set {
			t.Errorf("%s: child Env overrode KV_URL=%q without ZIP_RUNTIME_DIR; must preserve parent KV_URL", name, v)
		}
	}
}

func TestChildEnvPreservesSQLWhenAdminDSNMissingWithRuntimeDir(t *testing.T) {
	t.Setenv(sqlDSNEnv, "postgres://cloud:secret@sql.example.com:5432/cloud?sslmode=require")
	t.Setenv(sqlAdminDSNEnv, "")
	t.Setenv("KV_URL", "zap+pq://kv.example.com:9653")
	t.Setenv("ZIP_RUNTIME_DIR", t.TempDir())

	if SQLSessionReady() {
		t.Fatal("SQLSessionReady() = true when CLOUD_SQL_ADMIN_DSN is empty")
	}
	if !DirectSQLRequired() {
		t.Fatal("DirectSQLRequired() = false when CLOUD_SQL_ADMIN_DSN is empty")
	}
	if !KVSessionReady() {
		t.Fatal("KVSessionReady() = false when KV_URL and ZIP_RUNTIME_DIR are set")
	}

	for _, name := range []string{"sandbox", "platform", "pubsub", "analytics", "node"} {
		a, ok := Named(name)
		if !ok {
			t.Fatalf("missing manifest app %q", name)
		}
		p := a.Plugin()
		if v, set := envValue(p.Env, sqlDSNEnv); set {
			t.Errorf("%s: child Env overrode %s=%q despite missing CLOUD_SQL_ADMIN_DSN", name, sqlDSNEnv, v)
		}
		if v, set := envValue(p.Env, sqlConnsEnv); !set || v == "" {
			t.Errorf("%s: child Env missing %s", name, sqlConnsEnv)
		}
		kvVal, kvSet := envValue(p.Env, "KV_URL")
		if slices.Contains(kvDirectApps, name) {
			if kvSet {
				t.Errorf("%s: direct-KV app should inherit real KV_URL, got %q", name, kvVal)
			}
		} else if !kvSet || kvVal != KVSessionMarker {
			t.Errorf("%s: KV_URL override = (%q, %v), want (%q, true)", name, kvVal, kvSet, KVSessionMarker)
		}
	}
}

func TestChildEnvUsesSessionMarkersWhenFullyReady(t *testing.T) {
	t.Setenv(sqlDSNEnv, "postgres://cloud:secret@sql.example.com:5432/cloud?sslmode=require")
	t.Setenv(sqlAdminDSNEnv, "postgres://admin:secret@sql.example.com:5432/cloud?sslmode=require")
	t.Setenv("KV_URL", "zap+pq://kv.example.com:9653")
	t.Setenv("ZIP_RUNTIME_DIR", t.TempDir())

	if !SQLSessionReady() {
		t.Fatal("SQLSessionReady() = false when DSN, ADMIN_DSN, and ZIP_RUNTIME_DIR are all set")
	}
	if DirectSQLRequired() {
		t.Fatal("DirectSQLRequired() = true when SQL session brokering is ready")
	}
	a, ok := Named("sandbox")
	if !ok {
		t.Fatal("missing sandbox app")
	}
	p := a.Plugin()
	if v, set := envValue(p.Env, sqlDSNEnv); !set || v != SQLSessionMarker {
		t.Fatalf("sandbox %s = (%q, %v), want (%q, true)", sqlDSNEnv, v, set, SQLSessionMarker)
	}
	if v, set := envValue(p.Env, "KV_URL"); !set || v != KVSessionMarker {
		t.Fatalf("sandbox KV_URL = (%q, %v), want (%q, true)", v, set, KVSessionMarker)
	}
}
