// Package forgetest stands a forge up for a test the way production reaches one:
// through this process's own IAM workload identity, with no stored credential.
//
// One server plays both parts. It answers IAM's workload grant (RFC 7523) at
// /v1/iam/oauth/token, granting the scope asked, and the forge's anonymous
// /v1/identity-authority naming its own URL as the issuer and an audience. Like
// the forge it plays, it accepts only a token minted for that audience: IAM mints
// [Token] when the grant names it as the resource and [Misaddressed] otherwise,
// and every request carrying [Misaddressed] is refused 401. Every other request
// reaches the test's handler, which sees the forge calls alone.
package forgetest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Token is the JWT the stand's IAM mints for this process when it asks for the
// forge's audience: the credential every forge call presents.
const Token = "eyForge.e30.workload"

// Bearer is the Authorization header every forge call carries.
const Bearer = "Bearer " + Token

// Misaddressed is the JWT the stand's IAM mints for any other resource, none
// included. The forge refuses it.
const Misaddressed = "eyElsewhere.e30.workload"

const assertion = "projected.assertion"

// Serve starts h as the forge, advertising its own URL as its audience, and points
// this process's workload identity at it for the test (HANZO_SA_TOKEN,
// HANZO_IAM_URL, HANZO_IAM_ISSUER). Which forge a client dials is still the
// test's to say: CLOUD_FACTORY_HOST or a Source's Host.
func Serve(t testing.TB, h http.Handler) *httptest.Server { return serve(t, false, h) }

// Aliased is Serve for a forge whose ROOT_URL is not the address that reaches
// it, as git.hanzo.ai is reached through factory.hanzo.ai: dialed at 127.0.0.1,
// it advertises the same server as localhost, which attests to itself when asked.
// Token is minted only for the localhost origin.
func Aliased(t testing.TB, h http.Handler) *httptest.Server { return serve(t, true, h) }

func serve(t testing.TB, aliased bool, h http.Handler) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aud := srv.URL
		if aliased {
			aud = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
		}
		switch r.URL.Path {
		case "/v1/iam/oauth/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || r.Form.Get("assertion") != assertion {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			token := Misaddressed
			if r.Form.Get("resource") == aud {
				token = Token
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": token, "token_type": "Bearer", "expires_in": 3600, "scope": r.Form.Get("scope"),
			})
		case "/v1/identity-authority":
			if r.Header.Get("Authorization") != "" {
				http.Error(w, `{"message":"discovery is asked before any token exists"}`, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"authority": "hanzo-iam", "issuer": srv.URL, "audience": aud})
		default:
			if r.Header.Get("Authorization") == "Bearer "+Misaddressed {
				http.Error(w, `{"message":"token audience is not this forge"}`, http.StatusUnauthorized)
				return
			}
			h.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "assertion")
	if err := os.WriteFile(file, []byte(assertion), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANZO_SA_TOKEN", file)
	t.Setenv("HANZO_IAM_URL", srv.URL)
	t.Setenv("HANZO_IAM_ISSUER", srv.URL)
	return srv
}
