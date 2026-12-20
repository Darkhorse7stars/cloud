package cloud

import (
	"crypto/rand"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"testing"
	"time"
)

// RED r2: cloud serves the MCP server at https://mcp.hanzo.ai/v1/mcp and publishes
// RFC 9728 metadata naming exactly that as the resource (live:
// GET https://mcp.hanzo.ai/.well-known/oauth-protected-resource/v1/mcp). An MCP
// client sends it as RFC 8707 `resource`; IAM (audienceFor) makes it the token's
// only aud. addressedHere admits only api.<brand> or Domain(), so the token the
// published door asks for is refused by the same binary that asked for it.
func TestRedTheMCPDoorAcceptsTheTokenItsMetadataAsksFor(t *testing.T) {
	t.Setenv("CLOUD_DOMAIN", "")
	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jwksServer(t, key.Public().(*mldsa65.PublicKey))
	v := newIdentityValidator(testIssuer, jwks.URL, 0)
	for _, aud := range []string{"https://mcp.hanzo.ai/v1/mcp", "https://api.hanzo.ai/v1/mcp"} {
		c := tokenClaims(aud, "acme", "joe@acme.io", false, time.Now().Add(time.Hour))
		if _, err := v.validate(signWith(t, key, c)); err != nil { // Blue r4: no request origin; the published set holds it
			t.Errorf("aud %q (the resource cloud's own metadata names): refused: %v", aud, err)
		}
	}
}
