package cloud

import (
	"crypto/rand"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"testing"
	"time"
)

// RED r3: the origin addressedHere compares a resource-addressed aud against is
// brand.Origin(Host header) (requestOrigin). Anything that reaches :8000 directly
// (hostNetwork pods, NodePort 30315, the cloud Service) chooses the Host header,
// so it chooses which resource server's tokens cloud accepts. A forge-addressed
// token (oci-login.sh: <org>-ci, scope write:package, aud https://factory.hanzo.ai)
// replayed with Host: factory.hanzo.ai is a credential, and since write:package
// is no GrantKind its grant is empty: the whole <org>-ci principal.
func TestRedAForgeTokenIsACredentialWhenTheCallerNamesTheForgeAsHost(t *testing.T) {
	t.Setenv("CLOUD_DOMAIN", "")
	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jwksServer(t, key.Public().(*mldsa65.PublicKey))
	v := newIdentityValidator(testIssuer, jwks.URL, 0)
	for _, scope := range []string{"write:package", "write:admin write:repository", "all", "read:repository write:package"} {
		c := tokenClaims("https://factory.hanzo.ai", "hanzo", "", false, time.Now().Add(time.Hour))
		c.Scope = scope
		got, err := v.validate(signWith(t, key, c)) // Blue r4: the boundary reads no Host; the published set decides
		if err != nil {
			continue // refused: what the boundary should do
		}
		t.Errorf("forge token scope %q at Host factory.hanzo.ai: ACCEPTED, grant=%v repoRead=%v confined=%v",
			scope, got.grant, isRepoReadScoped(got), got.confined)
	}
}

// RED r3 item 5: a token legitimately addressed here whose scope names only
// non-GrantKind reach (write:package, write:admin, all) is read as its whole
// principal, though reachOf's own doc says a token is confined by what else it names.
func TestRedAScopeNamingNoGrantKindIsTheWholePrincipal(t *testing.T) {
	for _, scope := range []string{"write:package", "write:admin", "all", "read:user", "read:repository write:package"} {
		if g, err := reachOf(scope); err != nil { // Blue r4: unknown scope refuses the token
			t.Logf("scope %q -> refused: %v", scope, err)
		} else if len(g) == 0 {
			t.Errorf("scope %q names reach yet leaves the grant empty (unrestricted)", scope)
		} else {
			t.Logf("scope %q -> grant %v", scope, g)
		}
	}
}
