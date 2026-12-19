package plane

import (
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
)

func TestTransportServe_PreservesFailClosedPurePQOnNonLoopback(t *testing.T) {
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")

	srv := Transport().Serve("0.0.0.0:0", func(ctx *fasthttp.RequestCtx) {})
	err := srv.ListenAndServe()
	if err == nil || !strings.Contains(err.Error(), "refusing plaintext ZAP listener on non-loopback") {
		_ = srv.Close()
		t.Fatalf("Transport().Serve(0.0.0.0:0) = %v, want fail-closed plaintext refusal", err)
	}
}
