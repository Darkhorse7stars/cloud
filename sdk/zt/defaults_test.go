package zt

import "testing"

func TestInClusterModeAndServiceDefaults(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("ZT_CONTROLLER_URL", "")
	t.Setenv("HANZO_EGRESS_URL", "")
	t.Setenv("EGRESS_URL", "")

	if InClusterMode() {
		t.Fatal("InClusterMode must be false when cluster/ZT env vars are unset")
	}
	for _, svc := range []string{"s3", "mpc", "egress"} {
		if got := ResolveServiceEndpoint("", svc); got != "" {
			t.Fatalf("outside cluster mode ResolveServiceEndpoint(%q)=%q, want empty", svc, got)
		}
	}
	if got := DefaultEgressURL(); got != "" {
		t.Fatalf("outside cluster mode DefaultEgressURL=%q, want empty", got)
	}

	// Kubernetes cluster mode activates zt://<svc> defaults.
	t.Setenv("KUBERNETES_SERVICE_HOST", "kubernetes.default.svc")
	if !InClusterMode() {
		t.Fatal("InClusterMode must be true when KUBERNETES_SERVICE_HOST is set")
	}
	if got := ResolveServiceEndpoint("", "s3"); got != DefaultS3Endpoint {
		t.Fatalf("s3 default=%q, want %q", got, DefaultS3Endpoint)
	}
	if got := ResolveServiceEndpoint("", "mpc"); got != DefaultMPCEndpoint {
		t.Fatalf("mpc default=%q, want %q", got, DefaultMPCEndpoint)
	}
	if got := ResolveServiceEndpoint("", "egress"); got != DefaultEgressEndpoint {
		t.Fatalf("egress default=%q, want %q", got, DefaultEgressEndpoint)
	}
	if got := DefaultEgressURL(); got != DefaultEgressEndpoint {
		t.Fatalf("DefaultEgressURL in cluster=%q, want %q", got, DefaultEgressEndpoint)
	}

	// Explicit override always wins.
	if got := ResolveServiceEndpoint("zap+pq://custom.internal:9653", "egress"); got != "zap+pq://custom.internal:9653" {
		t.Fatalf("explicit override lost: got %q", got)
	}
	t.Setenv("HANZO_EGRESS_URL", "zap+pq://egress-override:9653")
	if got := DefaultEgressURL(); got != "zap+pq://egress-override:9653" {
		t.Fatalf("HANZO_EGRESS_URL override lost: got %q", got)
	}

	// ZT_CONTROLLER_URL alone also enables ZT defaults.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("ZT_CONTROLLER_URL", "https://zt-api.hanzo.ai")
	t.Setenv("HANZO_EGRESS_URL", "")
	if !InClusterMode() {
		t.Fatal("InClusterMode must be true when ZT_CONTROLLER_URL is set")
	}
	if got := DefaultEgressURL(); got != DefaultEgressEndpoint {
		t.Fatalf("DefaultEgressURL with ZT_CONTROLLER_URL=%q, want %q", got, DefaultEgressEndpoint)
	}
}
