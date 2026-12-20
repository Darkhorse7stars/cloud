package cloud

// The Factory's runner token is no session here.
//
// IAM mints it for an organization's CI runner (iam internal/oidc runner.go): an
// access token for client hanzo-git, scope `runner`, the org alone in `orgs` with the
// role admin, no `type`, and the signed marker `hanzo_runner`. That shape is also a
// person who administers the org, and the marker is the only thing that tells them
// apart, so the boundary refuses the marker itself rather than leaning on a scope
// vocabulary that a runner minted with another scope would sidestep.

import (
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"hanzo.ai/authz"
	"zap-proto.io/zip"
)

// runnerClaims is the claim set IAM signs for acme's runner, field for field.
func runnerClaims(org string) idClaims {
	c := tokenClaims("hanzo-git", org, "", false, time.Now().Add(time.Hour))
	c.Subject = org + "/" + org + "-runner"
	c.TokenType = "access-token"
	c.Scope = "runner"
	c.Orgs = []authz.Membership{{Org: org, Role: authz.Admin}}
	c.Runner = &authz.RunnerMark{For: org, Kind: "org", ID: "reg_x"}
	return c
}

func TestRunnerTokenIsNoSession(t *testing.T) {
	_, key, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jwksServer(t, key.Public().(*mldsa65.PublicKey)).URL
	v := newIdentityValidator(testIssuer, jwks, 0)

	// The same claims without the marker are the person who administers acme: the
	// control that makes every refusal below the marker's and nothing else's. Its
	// scope is one this API grants, so scope is not what refuses the runner either.
	person := runnerClaims("acme")
	person.Scope = "openid"
	person.Runner = nil
	if c, err := v.validate(signWith(t, key, person)); err != nil || !orgAdmin(c, "acme") {
		t.Fatalf("control: the person with the runner's claims is not acme's admin: %v", err)
	}

	t.Run("the boundary refuses the token as it is minted", func(t *testing.T) {
		if _, err := v.validate(signWith(t, key, runnerClaims("acme"))); !errors.Is(err, errRunnerToken) {
			t.Fatalf("validate = %v, want errRunnerToken", err)
		}
	})

	t.Run("the marker alone refuses it, whatever its scope", func(t *testing.T) {
		c := runnerClaims("acme")
		c.Scope = "openid"
		if _, err := v.validate(signWith(t, key, c)); !errors.Is(err, errRunnerToken) {
			t.Fatalf("validate = %v, want errRunnerToken", err)
		}
	})

	t.Run("a request carrying it is refused, never served as nobody", func(t *testing.T) {
		var strikes []bool
		var refusals []error
		prev := hostHooks.Load()
		t.Cleanup(func() { hostHooks.Store(prev) })
		h := hooks()
		h.Nobody = func(_ *zip.Ctx, refusal error, strike bool) error {
			refusals, strikes = append(refusals, refusal), append(strikes, strike)
			return refusal
		}
		SetHooks(h)

		for _, scope := range []string{"runner", "openid"} {
			c := runnerClaims("acme")
			c.Scope = scope
			reached := false
			app := zip.New(zip.Config{ReadBufferSize: 16 << 10})
			app.Use(SanitizeIdentity(v))
			app.Raw(http.MethodGet, "/probe", func(c *zip.Ctx) error {
				reached = true
				return c.JSON(http.StatusOK, map[string]string{"ok": "1"})
			})
			req := httptest.NewRequest(http.MethodGet, "/probe", nil)
			req.Header.Set("Authorization", "Bearer "+signWith(t, key, c))
			resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
			if err != nil {
				t.Fatalf("Test request: %v", err)
			}
			if resp.StatusCode != http.StatusUnauthorized || reached {
				t.Fatalf("a runner token of scope %q: status %d, handler reached %v; want 401 and not reached", scope, resp.StatusCode, reached)
			}
		}
		if len(strikes) != 2 {
			t.Fatalf("the refusal was not finished through the boundary's one exit: %d calls", len(strikes))
		}
		for i, strike := range strikes {
			if strike || refusals[i] != runnerRefusal {
				t.Fatalf("call %d: strike %v, refusal %v; a runner token is refused without a strike", i, strike, refusals[i])
			}
		}

		app, got := newIdentityApp(t, v)
		probe(t, app, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+signWith(t, key, person))
		})
		if got.org != "acme" || !got.orgAdmin {
			t.Fatalf("control: the person is not acme's admin through the boundary: %+v", *got)
		}
	})

	t.Run("the token validator every sign-in asks refuses it", func(t *testing.T) {
		tv := NewTokenValidator(testIssuer+WellKnown, fakeClient(testIssuer, jwks))
		if _, err := tv.Validate(signWith(t, key, runnerClaims("acme"))); !errors.Is(err, errRunnerToken) {
			t.Fatalf("Validate = %v, want errRunnerToken", err)
		}
	})
}
