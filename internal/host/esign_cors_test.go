package host

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/gateway/edge"
	"zap-proto.io/zip"
)

// The signing page is served from the platform console, a different origin from the
// API, so every call it makes to /v1/esign/o/... is cross-origin: a JSON POST
// preflights, and the browser reads the answer only if the edge allows the origin.
// These pin that the one edge policy covers the signer's routes — the console's
// origin gets a credentialed answer to preflight and request alike, and any other
// site reads the same routes without credentials, which is all a token link needs.
func TestEdgeCORS_ServesTheSigningPage(t *testing.T) {
	app := zip.New(zip.Config{ReadBufferSize: 16 << 10})
	app.Use(EdgeCORS(staticPol(t, edge.Policy{}), nil))
	ok := func(c *zip.Ctx) error { return c.JSON(200, map[string]string{"ok": "1"}) }
	app.Raw(http.MethodGet, "/v1/esign/o/:org/sign/:token", ok)
	app.Raw(http.MethodPost, "/v1/esign/o/:org/sign/:token/fields/:fieldId", ok)
	app.Raw(http.MethodPost, "/v1/esign/o/:org/sign/:token/complete", ok)
	app.Raw(http.MethodPost, "/v1/esign/o/:org/sign/:token/reject", ok)
	app.Raw(http.MethodGet, "/v1/esign/o/:org/sign/:token/download", ok)

	call := func(method, path, origin string, header map[string]string) *http.Response {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Origin", origin)
		for k, v := range header {
			req.Header.Set(k, v)
		}
		res, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return res
	}
	const token = "/v1/esign/o/acme/sign/0123456789abcdef"

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, token},
		{http.MethodPost, token + "/fields/f1"},
		{http.MethodPost, token + "/complete"},
		{http.MethodPost, token + "/reject"},
		{http.MethodGet, token + "/download"},
	} {
		// The console: preflight and request both credentialed, the origin echoed.
		pre := call(http.MethodOptions, route.path, "https://platform.hanzo.ai", map[string]string{
			"Access-Control-Request-Method":  route.method,
			"Access-Control-Request-Headers": "content-type",
		})
		if pre.StatusCode != http.StatusNoContent ||
			pre.Header.Get("Access-Control-Allow-Origin") != "https://platform.hanzo.ai" ||
			pre.Header.Get("Access-Control-Allow-Credentials") != "true" ||
			!strings.Contains(pre.Header.Get("Access-Control-Allow-Methods"), route.method) ||
			!strings.EqualFold(pre.Header.Get("Access-Control-Allow-Headers"), "content-type") {
			t.Errorf("preflight %s %s from the console: %d %v", route.method, route.path, pre.StatusCode, pre.Header)
		}
		res := call(route.method, route.path, "https://platform.hanzo.ai", nil)
		if res.StatusCode != 200 || res.Header.Get("Access-Control-Allow-Origin") != "https://platform.hanzo.ai" ||
			res.Header.Get("Access-Control-Allow-Credentials") != "true" {
			t.Errorf("%s %s from the console: %d %v", route.method, route.path, res.StatusCode, res.Header)
		}

		// Another site reads it, anonymously: no credentials, and the origin is echoed
		// rather than a wildcard.
		other := call(route.method, route.path, "https://shop.customer.example", nil)
		if other.Header.Get("Access-Control-Allow-Origin") != "https://shop.customer.example" ||
			other.Header.Get("Access-Control-Allow-Credentials") != "" {
			t.Errorf("%s %s from another site: %v", route.method, route.path, other.Header)
		}
		// An origin that is not one is told nothing.
		if null := call(route.method, route.path, "null", nil); null.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s %s answered the null origin: %v", route.method, route.path, null.Header)
		}
	}
}
