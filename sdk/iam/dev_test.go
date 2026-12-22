package iam

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDevBootstrapAllowed_StrictAllowlist(t *testing.T) {
	t.Run("refuses unset and non-dev CLOUD_ENV even when IAM_DEV_BOOTSTRAP=1", func(t *testing.T) {
		t.Setenv(DevBootstrapEnv, "1")
		for _, envVal := range []string{
			"",
			"   ",
			"staging",
			"canary",
			"prod",
			"production",
			"prod-us",
			"mainnet",
			"MAINNET",
			"preview",
		} {
			t.Setenv("CLOUD_ENV", envVal)
			if DevBootstrapAllowed() {
				t.Errorf("DevBootstrapAllowed() with CLOUD_ENV=%q = true, want false", envVal)
			}
		}
	})

	t.Run("allows only explicit dev/local/test with IAM_DEV_BOOTSTRAP=1", func(t *testing.T) {
		t.Setenv(DevBootstrapEnv, "1")
		for _, envVal := range []string{"dev", "local", "test", "DEV", " Local ", "TEST"} {
			t.Setenv("CLOUD_ENV", envVal)
			if !DevBootstrapAllowed() {
				t.Errorf("DevBootstrapAllowed() with CLOUD_ENV=%q = false, want true", envVal)
			}
		}
	})

	t.Run("refuses dev/local/test when IAM_DEV_BOOTSTRAP is not 1", func(t *testing.T) {
		t.Setenv("CLOUD_ENV", "local")
		for _, boot := range []string{"", "0", "true", "yes"} {
			t.Setenv(DevBootstrapEnv, boot)
			if DevBootstrapAllowed() {
				t.Errorf("DevBootstrapAllowed() with %s=%q = true, want false", DevBootstrapEnv, boot)
			}
		}
	})
}

func TestDevMintCreds_FailClosedWithoutAllowedEnv(t *testing.T) {
	dir := t.TempDir()
	secretPath := DevMintCredsPath(dir)
	if err := os.MkdirAll(filepath.Dir(secretPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretPath, []byte("ephemeral-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CLOUD_DATA_DIR", dir)
	t.Setenv(DevBootstrapEnv, "1")

	for _, denied := range []string{"", "staging", "canary", "prod", "prod-us"} {
		t.Setenv("CLOUD_ENV", denied)
		if id, sec := DevMintCreds(); id != "" || sec != "" {
			t.Fatalf("DevMintCreds() with CLOUD_ENV=%q = (%q, %q), want empty", denied, id, sec)
		}
	}

	t.Setenv("CLOUD_ENV", "local")
	id, sec := DevMintCreds()
	if id != DevConsoleClientID || sec != "ephemeral-secret" {
		t.Fatalf("DevMintCreds() with CLOUD_ENV=local = (%q, %q), want (%q, %q)", id, sec, DevConsoleClientID, "ephemeral-secret")
	}
}
