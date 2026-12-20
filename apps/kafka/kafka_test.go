package kafka

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"hanzo.ai/cloud/sdk"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func testDeps() cloud.Deps { return cloud.Deps{} }
func testApp() *zip.App    { return zip.New(zip.Config{Logger: luxlog.New("test")}) }

// TestMountEnabledFailsClosedWhenPubSubUnreachable: enabled with an unreachable
// PubSub, Mount returns an error (never a phantom broker) — the fail-closed,
// no-silent-half-embed guarantee.
func TestMountFailsClosedWhenPubSubUnreachable(t *testing.T) {
	broker = nil
	t.Setenv("CLOUD_PUBSUB_URL", "nats://127.0.0.1:1") // the ONE bus knob; refused, fast
	t.Setenv("CLOUD_KAFKA_PORT", "0")
	if err := Use(testApp(), testDeps()); err == nil {
		t.Fatal("enabled Mount with unreachable pubsub must fail closed")
	}
	if broker != nil {
		t.Fatal("failed Mount must not leave a broker ref")
	}
}

// TestMountRefusesAnUnreadableRetention: a retention that does not parse fails
// Mount, naming the variable, instead of quietly taking the default.
func TestMountRefusesAnUnreadableRetention(t *testing.T) {
	for key, val := range map[string]string{
		"CLOUD_KAFKA_RETENTION":       "a week",
		"CLOUD_KAFKA_RETENTION_BYTES": "1GiB",
	} {
		t.Run(key, func(t *testing.T) {
			broker = nil
			t.Setenv("CLOUD_PUBSUB_URL", "nats://127.0.0.1:1")
			t.Setenv("CLOUD_KAFKA_PORT", "0")
			t.Setenv(key, val)
			err := Use(testApp(), testDeps())
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("Use with %s=%q: err %v; want one naming %s", key, val, err, key)
			}
			if broker != nil {
				t.Fatal("failed Mount must not leave a broker ref")
			}
		})
	}
}

// TestMountDialsPubSubZTWithoutCoreDNS verifies that apps/kafka routes both
// tls://...@pubsub.zt:4222 and zt://pubsub through sdk/zt's custom NATS dialer
// with zero CoreDNS lookup ("no such host").
func TestMountDialsPubSubZTWithoutCoreDNS(t *testing.T) {
	for _, rawURL := range []string{
		"tls://user:pass@pubsub.zt:4222",
		"zt://pubsub",
	} {
		t.Run(rawURL, func(t *testing.T) {
			broker = nil
			var dialedHost atomic.Value
			restore := cloudzt.SetPubSubDialerForTest(func(_ context.Context, host string) (net.Conn, error) {
				dialedHost.Store(host)
				return nil, errors.New("zt fabric dial intercepted")
			})
			t.Cleanup(restore)

			t.Setenv("CLOUD_PUBSUB_URL", rawURL)
			t.Setenv("CLOUD_KAFKA_PORT", "0")
			// Disable TLS CA requirement in unit test so dial reaches the zt custom dialer directly.
			t.Setenv("CLOUD_PUBSUB_TLS_INSECURE", "true")

			err := Use(testApp(), testDeps())
			if err == nil {
				t.Fatalf("expected intercepted dial error for %q", rawURL)
			}
			got, _ := dialedHost.Load().(string)
			if got != "pubsub.zt" {
				t.Fatalf("zt dialer host = %q, want %q (err=%v)", got, "pubsub.zt", err)
			}
			if strings.Contains(err.Error(), "no such host") {
				t.Fatalf("kafka fell back to CoreDNS lookup on %q: %v", rawURL, err)
			}
			if broker != nil {
				t.Fatal("failed Mount must not leave a broker ref")
			}
		})
	}
}
