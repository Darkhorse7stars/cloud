package postgres

import (
	"testing"

	"hanzo.ai/cloud/manifest"
)

func TestInSessionRequiresSessionMarker(t *testing.T) {
	dir := t.TempDir()

	// Real DSN inherited by a direct-SQL child must NOT trigger session mode,
	// even when ZIP_ADDR and ZIP_RUNTIME_DIR are set.
	t.Setenv("ZIP_ADDR", "/tmp/sandbox.sock")
	t.Setenv("ZIP_RUNTIME_DIR", dir)
	t.Setenv(Env, "postgres://cloud:secret@sql.example.com:5432/cloud?sslmode=require")
	if inSession() {
		t.Fatal("inSession() = true for real CLOUD_SQL_DSN; direct child must connect to real DSN")
	}

	// Marker DSN with ZIP_ADDR + ZIP_RUNTIME_DIR activates session brokering.
	t.Setenv(Env, manifest.SQLSessionMarker)
	if !inSession() {
		t.Fatal("inSession() = false for session marker with ZIP_ADDR and ZIP_RUNTIME_DIR")
	}

	// Missing ZIP_RUNTIME_DIR disables session mode even with marker.
	t.Setenv("ZIP_RUNTIME_DIR", "")
	if inSession() {
		t.Fatal("inSession() = true without ZIP_RUNTIME_DIR")
	}

	// Non-subprocess (no ZIP_ADDR) disables session mode.
	t.Setenv("ZIP_RUNTIME_DIR", dir)
	t.Setenv("ZIP_ADDR", "")
	if inSession() {
		t.Fatal("inSession() = true without ZIP_ADDR")
	}
}
