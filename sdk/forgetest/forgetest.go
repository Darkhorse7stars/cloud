// Package forgetest stands a forge up for a test the way production reaches one:
// through this process's own IAM workload identity, with no stored credential.
//
// One server plays both parts. It answers IAM's workload grant (RFC 7523) at
// /v1/iam/oauth/token, minting [Token] for the projected assertion it wrote and
// granting the scope asked, and the forge's /v1/identity-authority naming its own
// URL as the issuer. Every other request reaches the test's handler, which sees
// the forge calls alone.
package forgetest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// Token is the JWT the stand's IAM mints for this process: the credential every
// forge call presents.
const Token = "eyForge.e30.workload"

// Bearer is the Authorization header every forge call carries.
const Bearer = "Bearer " + Token

const assertion = "projected.assertion"

// Serve starts h as the forge and points this process's workload identity at it
// for the test (HANZO_SA_TOKEN, HANZO_IAM_URL, HANZO_IAM_ISSUER). Which forge a
// client dials is still the test's to say: CLOUD_FACTORY_HOST or a Source's Host.
func Serve(t testing.TB, h http.Handler) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/iam/oauth/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || r.Form.Get("assertion") != assertion {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": Token, "token_type": "Bearer", "expires_in": 3600, "scope": r.Form.Get("scope"),
			})
		case "/v1/identity-authority":
			if r.Header.Get("Authorization") != Bearer {
				http.Error(w, `{"message":"Only signed in user is allowed to call APIs."}`, http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"authority": "hanzo-iam", "issuer": srv.URL})
		default:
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
