package host

// Reading a REQUEST for the two facts the differentiator turns on: which class
// of credential it presented, and whether the identity boundary validated it.
// The lane rule those two feed is a pure function and is specified where it
// lives, in edge (lane_test.go).

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"hanzo.ai/cloud/apps/gateway/edge"
	"zap-proto.io/zip"
)

// The whole claim of the differentiator is that the classification reads OUR
// issuance and not the client's self-description. If a user-agent string could
// move a caller between lanes, the classification would be worth nothing.
func TestCredentialClass_ReadsTheCredentialNotTheClient(t *testing.T) {
	cases := []struct {
		name   string
		org    string
		auth   string
		apiKey string
		ua     string
		want   string
	}{
		{"validated secret key", "acme", "Bearer sk-live-1", "", "curl/8", edge.CredSecret},
		// hk- is not one of the two key shapes (see APIKeyPrefixes: pk- and sk-).
		// It reaches no key endpoint and resolves to no principal, so it cannot raise
		// a caller into the agent lane on its own — whatever else validated this
		// request, the hk- string contributed nothing to the classification.
		{"hk- is not a key shape, so it does not classify as one", "acme", "Bearer hk-live-1", "", "", edge.CredSession},
		{"validated session bearer", "acme", "Bearer eyJhbGciOi.payload.sig", "", "Mozilla/5.0", edge.CredSession},
		{"publishable key, org resolved", "acme", "Bearer pk-live-1", "", "", edge.CredPublishable},
		{"publishable key, no org", "", "Bearer pk-live-1", "", "", edge.CredPublishable},
		{"secret-shaped but unvalidated", "", "Bearer sk-live-1", "", "", edge.CredAnonymous},
		{"session-shaped but unvalidated", "", "Bearer eyJhbGciOi.payload.sig", "", "", edge.CredAnonymous},
		{"no credential at all", "", "", "", "Mozilla/5.0", edge.CredAnonymous},
		{"key in the X-Api-Key header", "acme", "", "sk-live-1", "", edge.CredSecret},
		{"a browser user-agent cannot make a key a session", "acme", "Bearer sk-live-1", "", "Mozilla/5.0 Chrome/126", edge.CredSecret},
		{"a curl user-agent cannot make a session a key", "acme", "Bearer eyJhbGciOi.p.s", "", "curl/8.7", edge.CredSession},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			app := zip.New(zip.Config{ReadBufferSize: 16 << 10})
			app.Use(boundary()) // the boundary; without it every caller is anonymous.
			app.Raw(http.MethodGet, "/probe", func(c *zip.Ctx) error {
				got = credentialClass(c)
				return c.JSON(http.StatusOK, map[string]string{"ok": "1"})
			})
			req := httptest.NewRequest(http.MethodGet, "/probe", nil)
			if tc.org != "" {
				req.Header.Set("X-Org-Id", tc.org)
				req.Header.Set("X-User-Id", "u-"+tc.org)
			}
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			if tc.apiKey != "" {
				req.Header.Set("X-Api-Key", tc.apiKey)
			}
			if tc.ua != "" {
				req.Header.Set("User-Agent", tc.ua)
			}
			if _, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("credentialClass = %q, want %q", got, tc.want)
			}
		})
	}
}

// A fingerprint must identify a caller within a process and be useless outside
// one. The salt is per-process and keyed, so a published fingerprint cannot be
// tested against a candidate key anywhere else.
func TestFingerprint(t *testing.T) {
	if Fingerprint("") != "" {
		t.Fatal("no credential must fingerprint to nothing, not to a constant every anonymous caller shares")
	}
	a, b := Fingerprint("sk-live-1"), Fingerprint("sk-live-1")
	if a != b {
		t.Fatal("a fingerprint must be stable within a process")
	}
	if a == Fingerprint("sk-live-2") {
		t.Fatal("two credentials must not share a fingerprint")
	}
	if len(a) != fingerprintLen {
		t.Fatalf("fingerprint length = %d, want %d", len(a), fingerprintLen)
	}
	// It must not be a bare digest of the credential: with a bare digest anyone
	// holding a candidate key could confirm it against a published fingerprint.
	if a == unsaltedDigest("sk-live-1") {
		t.Fatal("the fingerprint is an unsalted digest — a published one would be brute-forceable")
	}
	// Whitespace is not a second identity for the same key.
	if Fingerprint("  sk-live-1  ") != a {
		t.Fatal("a padded credential must fingerprint to the same caller")
	}
}

// unsaltedDigest is what a NAIVE implementation would produce. It exists only so
// the test above can assert we did not write that one.
func unsaltedDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])[:fingerprintLen]
}

// The credential must be read through the SAME resolution the identity boundary
// trusts. A second answer to "which credential is this caller" would pool a
// client that authenticates by X-Authorization or by session cookie under its
// ADDRESS instead of under itself — which is exactly the caller the sensor exists
// to tell apart from its neighbours.
func TestCredentialClass_UsesTheBoundarysOwnResolution(t *testing.T) {
	cases := []struct {
		name       string
		set        func(*http.Request)
		wantClass  string
		wantSameAs string // a header spelling that must fingerprint identically
	}{
		{"Authorization bearer", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer sk-live-1")
		}, edge.CredSecret, ""},
		{"X-Authorization bearer", func(r *http.Request) {
			r.Header.Set("X-Authorization", "Bearer sk-live-1")
		}, edge.CredSecret, "Bearer sk-live-1"},
		{"X-Api-Key", func(r *http.Request) {
			r.Header.Set("X-Api-Key", "sk-live-1")
		}, edge.CredSecret, "Bearer sk-live-1"},
	}
	base := Fingerprint("sk-live-1")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var class, fp string
			app := zip.New(zip.Config{ReadBufferSize: 16 << 10})
			app.Use(boundary())
			app.Raw(http.MethodGet, "/probe", func(c *zip.Ctx) error {
				class, fp = credentialClass(c), credentialOf(c)
				return c.JSON(http.StatusOK, map[string]string{"ok": "1"})
			})
			req := httptest.NewRequest(http.MethodGet, "/probe", nil)
			req.Header.Set("X-Org-Id", "acme")
			req.Header.Set("X-User-Id", "u-acme")
			tc.set(req)
			if _, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true}); err != nil {
				t.Fatal(err)
			}
			if class != tc.wantClass {
				t.Fatalf("class = %q, want %q", class, tc.wantClass)
			}
			if fp != base {
				t.Fatalf("one credential must fingerprint to ONE caller however it is spelled: %q vs %q", fp, base)
			}
		})
	}
}
