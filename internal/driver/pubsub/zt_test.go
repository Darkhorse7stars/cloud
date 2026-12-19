package pubsub

import (
	"strings"
	"testing"
)

func TestPrepareZTURL(t *testing.T) {
	t.Run("non_zt_passthrough", func(t *testing.T) {
		raw := "nats://user:pass@pubsub.hanzo.svc.cluster.local:4222"
		got, opt := prepareZTURL(raw, nil)
		if got != raw || opt != nil {
			t.Fatalf("prepareZTURL(%q) = (%q, %v), want passthrough with nil opt", raw, got, opt)
		}
	})

	t.Run("zt_scheme_normalized_to_tls_with_dialer", func(t *testing.T) {
		got, opt := prepareZTURL("zt://user:pass@pubsub", nil)
		if opt == nil {
			t.Fatal("expected custom ZT dialer option")
		}
		if got != "tls://user:pass@pubsub.zt:4222" {
			t.Fatalf("got %q, want tls://user:pass@pubsub.zt:4222", got)
		}
	})

	t.Run("tls_dot_zt_preserves_port_and_attaches_dialer", func(t *testing.T) {
		got, opt := prepareZTURL("tls://u:p@pubsub.zt:4222", nil)
		if opt == nil {
			t.Fatal("expected custom ZT dialer option")
		}
		if !strings.HasPrefix(got, "tls://u:p@pubsub.zt:4222") {
			t.Fatalf("got %q, want tls://u:p@pubsub.zt:4222", got)
		}
	})
}
