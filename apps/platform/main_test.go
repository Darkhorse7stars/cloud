package platform

import (
	"os"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/forge"
)

// mintImage stands in for this process's own image, by digest.
var mintImage = "ghcr.io/hanzoai/cloud@sha256:" + strings.Repeat("a", 64)

// TestMain runs the package as the deployment every estate build launches in: its
// own image named and the forge's audience held. A test of an unbound door says so
// (forgetAudience).
func TestMain(m *testing.M) {
	door.image = mintImage
	door.forge = forge.Authority{Origin: "https://factory.hanzo.ai", Audience: "https://factory.hanzo.ai", Advertised: true}
	door.at = time.Now().Add(24 * time.Hour)
	os.Exit(m.Run())
}
