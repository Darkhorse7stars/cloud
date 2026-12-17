package platform

import (
	"os"
	"strings"
	"testing"
	"time"
)

// TestMain runs the package as the deployment every estate build launches in: the
// mint image pinned and the forge's audience named. A test of an unbound door
// says so (forgetAudience).
func TestMain(m *testing.M) {
	_ = os.Setenv("CLOUD_FACTORY_TOKEN_IMAGE", "ghcr.io/hanzoai/factory-token:5@sha256:"+strings.Repeat("a", 64))
	forgeAudience.value, forgeAudience.at = "https://git.hanzo.ai", time.Now().Add(24*time.Hour)
	os.Exit(m.Run())
}
