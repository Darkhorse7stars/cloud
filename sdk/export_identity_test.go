package cloud

import (
	"crypto/rand"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"testing"
	"time"

	"hanzo.ai/authz"
	"zap-proto.io/zip"
)

// IdentityForTest hands an external test package the identity boundary as it runs,
// validating tokens from a test issuer, and a mint for bearers it accepts: a person
// whose signed membership set is orgs, home first.
func IdentityForTest(t *testing.T) (zip.Handler, func(orgs ...authz.Membership) string) {
	t.Helper()
	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	v := newIdentityValidator(testIssuer, jwksServer(t, key.Public().(*mldsa65.PublicKey)).URL, 0)
	mint := func(orgs ...authz.Membership) string {
		c := tokenClaims("hanzo-cli", orgs[0].Org, "someone@example.com", false, time.Now().Add(time.Hour))
		c.Orgs = orgs
		return signWith(t, key, c)
	}
	return SanitizeIdentity(v), mint
}
