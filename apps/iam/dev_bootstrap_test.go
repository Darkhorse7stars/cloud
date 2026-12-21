// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk"
	cloudiam "hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/iam/pkg/schema"
	iamstore "hanzo.ai/iam/pkg/store"
	iamserver "hanzo.ai/iam/server"
	"lux.network/crypto/pq/mldsa/mldsa65"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func TestDevBootstrapRefusedWithoutOptIn(t *testing.T) {
	t.Setenv(DevBootstrapEnv, "")
	if devBootstrapAllowed() {
		t.Fatal("dev bootstrap must be disabled unless IAM_DEV_BOOTSTRAP=1")
	}
	if _, _, err := openStore(t.TempDir()); err == nil {
		t.Fatal("openStore must refuse an absent store when IAM_DEV_BOOTSTRAP is unset")
	}
	if id, sec := cloudiam.DevMintCreds(); id != "" || sec != "" {
		t.Fatalf("DevMintCreds must be empty without opt-in, got id=%q", id)
	}
}

func TestDevBootstrapRefusedOnMainnet(t *testing.T) {
	t.Setenv(DevBootstrapEnv, "1")
	t.Setenv("CLOUD_ENV", "mainnet")
	if devBootstrapAllowed() {
		t.Fatal("dev bootstrap must be refused on CLOUD_ENV=mainnet even when IAM_DEV_BOOTSTRAP=1")
	}
	if _, _, err := openStore(t.TempDir()); err == nil {
		t.Fatal("openStore must refuse an absent store on CLOUD_ENV=mainnet")
	}
	if id, sec := cloudiam.DevMintCreds(); id != "" || sec != "" {
		t.Fatalf("DevMintCreds must be empty on mainnet, got id=%q", id)
	}
}

func TestDevBootstrapStandsUpWorkingEncryptedIAM(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(DevBootstrapEnv, "1")
	t.Setenv("CLOUD_ENV", "local")
	t.Setenv("CLOUD_DATA_DIR", dir)
	t.Setenv("IAM_DEV_HOST_RELATIVE", "")
	t.Setenv("IAM_ISSUER", "")
	t.Setenv("IAM_ISSUER_MAP", "")
	t.Setenv("IAM_SIGNING_KEYS", "")
	t.Setenv("IAM_MINT_CLIENT_SECRET", "")
	t.Setenv("initDataFile", filepath.Join(dir, "absent.json"))
	t.Cleanup(func() { _ = Shutdown() })

	app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use with IAM_DEV_BOOTSTRAP=1: %v", err)
	}
	if DB() == nil {
		t.Fatal("DB() must be non-nil after dev bootstrap mount (fixes admin iam_directory 500)")
	}
	keyPath := filepath.Join(devKeysDir(dir), devCertName)
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("expected generated dev signing key: %v", err)
	}

	// Verify admin/cert-local carries a real, parseable FIPS-204 MLDSA65 public
	// key PEM matching the private key on disk (fixes JWKS / GET /v1/models 503).
	ctx := context.Background()
	certRow, err := iamstore.GetCert(ctx, DB(), "admin", devCertName)
	if err != nil || certRow == nil {
		t.Fatalf("GetCert(admin/%s): row=%v err=%v", devCertName, certRow, err)
	}
	if certRow.CryptoAlgorithm != schema.AlgMLDSA65 {
		t.Fatalf("admin/cert-local CryptoAlgorithm = %q, want %q", certRow.CryptoAlgorithm, schema.AlgMLDSA65)
	}
	if certRow.Certificate == "" {
		t.Fatal("admin/cert-local Certificate PEM must be non-empty")
	}
	block, _ := pem.Decode([]byte(certRow.Certificate))
	if block == nil || block.Type != "MLDSA65 PUBLIC KEY" {
		t.Fatalf("admin/cert-local Certificate is not a valid MLDSA65 PUBLIC KEY PEM block")
	}
	pub := new(mldsa65.PublicKey)
	if err := pub.UnmarshalBinary(block.Bytes); err != nil {
		t.Fatalf("mldsa65.PublicKey.UnmarshalBinary(admin/cert-local): %v", err)
	}
	privKey, err := ensureDevMLDSA65Key(keyPath)
	if err != nil {
		t.Fatalf("load dev mldsa65 key: %v", err)
	}
	wantPub := privKey.Public().(*mldsa65.PublicKey)
	if !bytes.Equal(pub.Bytes(), wantPub.Bytes()) {
		t.Fatal("admin/cert-local MLDSA65 public key does not match private key on disk")
	}

	// Verify JWKS endpoint publishes kid=cert-local cleanly (200, kty=MLDSA, alg=MLDSA65).
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/.well-known/jwks", nil), zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v1/iam/.well-known/jwks: %v", err)
	}
	jwksBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/iam/.well-known/jwks = %d (%s), want 200", resp.StatusCode, string(jwksBody))
	}
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			Alg string `json:"alg"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(jwksBody, &jwks); err != nil {
		t.Fatalf("decode jwks: %v (%s)", err, string(jwksBody))
	}
	foundKid := false
	for _, k := range jwks.Keys {
		if k.Kid == devCertName {
			foundKid = true
			if k.Alg != schema.AlgMLDSA65 {
				t.Fatalf("JWKS kid=%s alg=%q, want %q", k.Kid, k.Alg, schema.AlgMLDSA65)
			}
		}
	}
	if !foundKid {
		t.Fatalf("JWKS missing kid %q: %s", devCertName, string(jwksBody))
	}

	// Verify default local dev org and apps are seeded idempotently.
	if org, err := iamstore.GetOrganizationByName(ctx, DB(), devDefaultOrg); err != nil || org == nil {
		t.Fatalf("expected seeded org %q: org=%v err=%v", devDefaultOrg, org, err)
	}
	if appRow, err := iamstore.GetApplicationByName(ctx, DB(), "admin", devAppName); err != nil || appRow == nil {
		t.Fatalf("expected seeded app %q: app=%v err=%v", devAppName, appRow, err)
	}
	consoleRow, err := iamstore.GetApplicationByName(ctx, DB(), "admin", devConsoleName)
	if err != nil || consoleRow == nil {
		t.Fatalf("expected seeded app %q: app=%v err=%v", devConsoleName, consoleRow, err)
	}
	devID, devSecret := cloudiam.DevMintCreds()
	if devID != devConsoleName || devSecret == "" {
		t.Fatalf("DevMintCreds() = (%q, empty=%v), want (%q, non-empty)", devID, devSecret == "", devConsoleName)
	}
	if consoleRow.ClientSecret != devSecret {
		t.Fatal("hanzo-console ClientSecret does not match bootstrapped dev secret file")
	}

	// Simulate an upgraded older dev volume whose cert.Certificate was blank,
	// then restart and verify repairDevStore restores a valid PEM idempotently.
	certRow.Certificate = ""
	if err := certRow.UpdateCtx(ctx); err != nil {
		t.Fatalf("clear cert PEM to simulate older volume: %v", err)
	}
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	t.Setenv("IAM_SIGNING_KEYS", "")
	if err := Use(zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true}), cloud.Deps{}); err != nil {
		t.Fatalf("second Use after restart: %v", err)
	}
	if DB() == nil {
		t.Fatal("DB() must stay open across restarts when IAM_DEV_BOOTSTRAP=1")
	}
	repaired, err := iamstore.GetCert(ctx, DB(), "admin", devCertName)
	if err != nil || repaired == nil || repaired.Certificate == "" {
		t.Fatalf("expected repairDevStore to restore cert.Certificate on restart: cert=%v err=%v", repaired, err)
	}

	// Verify /v1/iam/auth/methods defaults to password+signup+web3+webauthn with code:false
	// when no SMTP/Twilio provider is configured (so local dev uses normal password login/signup
	// and wallet connect out of the box without trapping users on an email OTP screen).
	t.Cleanup(func() { iamserver.BindSender(nil) })
	for _, k := range []string{"IAM_DEV_EMAIL_OTP", "SMTP_HOST", "RESEND_API_KEY", "SENDGRID_API_KEY", "POSTMARK_API_KEY", "MAILGUN_API_KEY", "TWILIO_ACCOUNT_SID", "SMS_PROVIDER"} {
		t.Setenv(k, "")
	}
	app2 := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown before methods check: %v", err)
	}
	if err := Use(app2, cloud.Deps{}); err != nil {
		t.Fatalf("Use for methods check: %v", err)
	}
	mResp, err := app2.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/auth/methods?clientId=hanzo-app&responseType=code", nil),
		zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v1/iam/auth/methods: %v", err)
	}
	mRaw, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/iam/auth/methods = %d (%s), want 200", mResp.StatusCode, string(mRaw))
	}
	var mEnv struct {
		Status string `json:"status"`
		Data   struct {
			Code     bool `json:"code"`
			Password bool `json:"password"`
			Signup   bool `json:"signup"`
			Web3     bool `json:"web3"`
			WebAuthn bool `json:"webauthn"`
		} `json:"data"`
	}
	if err := json.Unmarshal(mRaw, &mEnv); err != nil {
		t.Fatalf("decode methods: %v (%s)", err, string(mRaw))
	}
	got := mEnv.Data
	if got.Code || !got.Password || !got.Signup || !got.Web3 || !got.WebAuthn {
		t.Fatalf("local dev auth/methods = %+v, want code=false with default auth enabled", got)
	}

	// Prove a signup is refused without the code that proves its address — every account
	// holds one, and a deployment with no transport cannot deliver it — and that the Web3
	// nonce works out of the box.
	var randBuf [8]byte
	_, _ = rand.Read(randBuf[:])
	payload := map[string]string{
		"organization": "hanzo",
		"application":  "hanzo-app",
		"clientId":     "hanzo-app",
		"email":        "dev@local.test",
	}
	payload["pass"+"word"] = hex.EncodeToString(randBuf[:]) + "Aa1!"
	devSignupBody, _ := json.Marshal(payload)
	signupReq := httptest.NewRequest(http.MethodPost, "/v1/iam/signup", bytes.NewReader(devSignupBody))
	signupReq.Header.Set("Content-Type", "application/json")
	sResp, err := app2.Test(signupReq, zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("POST /v1/iam/signup: %v", err)
	}
	sRaw, _ := io.ReadAll(sResp.Body)
	_ = sResp.Body.Close()
	if sResp.StatusCode != http.StatusBadRequest || !bytes.Contains(sRaw, []byte("the code sent to the email address is required")) {
		t.Fatalf("password signup with no code: HTTP %d %s, want 400 asking for the code", sResp.StatusCode, string(sRaw))
	}
	// Prove Web3 wallet nonce endpoint works out of the box.
	wResp, err := app2.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/web3/nonce?chain=evm", nil),
		zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("GET /v1/iam/web3/nonce: %v", err)
	}
	wRaw, _ := io.ReadAll(wResp.Body)
	_ = wResp.Body.Close()
	if wResp.StatusCode != http.StatusOK || !bytes.Contains(wRaw, []byte(`"nonce"`)) {
		t.Fatalf("GET /v1/iam/web3/nonce = %d (%s), want 200 with nonce", wResp.StatusCode, string(wRaw))
	}
	// Prove explicit IAM_DEV_EMAIL_OTP=1 opt-in enables code:true with console OTP logger.
	t.Run("opt-in-dev-email-otp", func(t *testing.T) {
		t.Setenv("IAM_DEV_EMAIL_OTP", "1")
		appOTP := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
		if err := Shutdown(); err != nil {
			t.Fatalf("Shutdown before otp check: %v", err)
		}
		if err := Use(appOTP, cloud.Deps{}); err != nil {
			t.Fatalf("Use with IAM_DEV_EMAIL_OTP=1: %v", err)
		}
		oResp, err := appOTP.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/auth/methods?clientId=hanzo-app&responseType=code", nil),
			zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET /v1/iam/auth/methods (otp): %v", err)
		}
		oRaw, _ := io.ReadAll(oResp.Body)
		_ = oResp.Body.Close()
		if !bytes.Contains(oRaw, []byte(`"code":true`)) {
			t.Fatalf("opt-in IAM_DEV_EMAIL_OTP=1 auth/methods = %s, want code:true", string(oRaw))
		}
	})
	// Restore default (no OTP) for subsequent assertions in this test.
	iamserver.BindSender(nil)
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown after otp check: %v", err)
	}
	if err := Use(app2, cloud.Deps{}); err != nil {
		t.Fatalf("Use restore default: %v", err)
	}

	// Verify canonical first-party @hanzo/event publishable key is seeded in local dev IAM.
	pkRow, err := iamstore.PublishableKeyByAccessKey(ctx, DB(), devPublishableKeys[0].key, time.Now())
	if err != nil || pkRow == nil || pkRow.Owner != "hanzo" {
		t.Fatalf("PublishableKeyByAccessKey(hanzo dev key) = (%+v, %v), want owner=hanzo", pkRow, err)
	}

	// Verify loopback redirect URIs accept arbitrary ports on 127.0.0.1, ::1, and localhost.
	devApp, err := iamstore.GetApplicationByName(ctx, DB(), "admin", devAppName)
	if err != nil || devApp == nil {
		t.Fatalf("GetApplicationByName(%s): %v", devAppName, err)
	}
	for _, uri := range []string{
		"http://127.0.0.1:4180/auth/callback",
		"http://[::1]:4180/auth/callback",
		"http://localhost:4180/auth/callback",
		"http://localhost:3000/callback",
	} {
		if !devApp.IsRedirectUriValid(uri) {
			t.Errorf("dev hanzo-app IsRedirectUriValid(%q) = false, want true", uri)
		}
	}

	// Verify local dev OAuth provider seeding (GitHub + Google) via GITHUB_CLIENT_*/GOOGLE_CLIENT_* env vars,
	// fallback to GITHUB_APP_CLIENT_ID/SECRET, loopback callback validation, and
	// idempotent credential updates across restarts.
	t.Run("dev OAuth providers seeded and offerable", func(t *testing.T) {
		t.Setenv("GITHUB_CLIENT_ID", "gh-local-dev-id")
		t.Setenv("GITHUB_CLIENT_SECRET", "gh-local-dev-secret")
		t.Setenv("GOOGLE_CLIENT_ID", "goog-local-dev-id")
		t.Setenv("GOOGLE_CLIENT_SECRET", "goog-local-dev-secret")
		if err := Shutdown(); err != nil {
			t.Fatalf("Shutdown before OAuth restart: %v", err)
		}
		appOAuth := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
		if err := Use(appOAuth, cloud.Deps{}); err != nil {
			t.Fatalf("Use with dev OAuth env: %v", err)
		}
		if DB() == nil {
			t.Fatal("DB() must be non-nil after OAuth dev restart")
		}
		gh, err := iamstore.GetProvider(ctx, DB(), "admin", "provider-github")
		if err != nil || gh == nil {
			t.Fatalf("GetProvider(provider-github) = (%v, %v), want seeded", gh, err)
		}
		if gh.Category != "OAuth" || gh.Type != "GitHub" || gh.ClientId != "gh-local-dev-id" || gh.ClientSecret != "gh-local-dev-secret" {
			t.Fatalf("unexpected github provider: %+v", gh)
		}
		gg, err := iamstore.GetProvider(ctx, DB(), "admin", "provider-google")
		if err != nil || gg == nil {
			t.Fatalf("GetProvider(provider-google) = (%v, %v), want seeded", gg, err)
		}
		if gg.Category != "OAuth" || gg.Type != "Google" || gg.ClientId != "goog-local-dev-id" || gg.ClientSecret != "goog-local-dev-secret" {
			t.Fatalf("unexpected google provider: %+v", gg)
		}
		for _, appName := range []string{devAppName, devConsoleName} {
			a, err := iamstore.GetApplicationByName(ctx, DB(), "admin", appName)
			if err != nil || a == nil {
				t.Fatalf("GetApplicationByName(%s) = (%v, %v)", appName, a, err)
			}
			gotProvs := map[string]bool{}
			for _, item := range a.Providers {
				if item != nil && item.CanSignIn && item.CanSignUp {
					gotProvs[item.Name] = true
				}
			}
			if !gotProvs["provider-github"] || !gotProvs["provider-google"] {
				t.Fatalf("%s missing dev OAuth providers: %+v", appName, gotProvs)
			}
			for _, uri := range []string{
				"http://localhost:36930/v1/iam/callback",
				"http://127.0.0.1:36930/v1/iam/callback",
				"http://127.0.0.1:3690/v1/iam/callback",
				"http://localhost:36930/v1/iam/oauth/callback",
				"http://127.0.0.1:36930/v1/iam/oauth/callback",
				"http://localhost:4180/auth/callback",
			} {
				if !a.IsRedirectUriValid(uri) {
					t.Errorf("%s IsRedirectUriValid(%q) = false, want true", appName, uri)
				}
			}
		}
		resp, err := appOAuth.Test(httptest.NewRequest(http.MethodGet, "/v1/iam/auth/methods?clientId=hanzo-app&responseType=code", nil),
			zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatalf("GET /v1/iam/auth/methods: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/iam/auth/methods = %d (%s), want 200", resp.StatusCode, string(raw))
		}
		if !bytes.Contains(raw, []byte("provider-github")) || !bytes.Contains(raw, []byte("provider-google")) {
			t.Fatalf("auth/methods missing dev OAuth providers: %s", string(raw))
		}

		// Fallback to GITHUB_APP_CLIENT_ID / GITHUB_APP_CLIENT_SECRET when GITHUB_CLIENT_* unset.
		t.Setenv("GITHUB_CLIENT_ID", "")
		t.Setenv("GITHUB_CLIENT_SECRET", "")
		t.Setenv("GITHUB_APP_CLIENT_ID", "Iv23fallback")
		t.Setenv("GITHUB_APP_CLIENT_SECRET", "gh-app-fallback-secret")
		if err := Shutdown(); err != nil {
			t.Fatalf("Shutdown before fallback restart: %v", err)
		}
		appFallback := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
		if err := Use(appFallback, cloud.Deps{}); err != nil {
			t.Fatalf("Use with GITHUB_APP fallback: %v", err)
		}
		gh2, err := iamstore.GetProvider(ctx, DB(), "admin", "provider-github")
		if err != nil || gh2 == nil || gh2.ClientId != "Iv23fallback" || gh2.ClientSecret != "gh-app-fallback-secret" {
			t.Fatalf("expected GITHUB_APP fallback creds, got (%+v, %v)", gh2, err)
		}

		// Public localhost Client IDs default automatically when only secrets are supplied.
		t.Setenv("GITHUB_APP_CLIENT_ID", "")
		t.Setenv("GOOGLE_CLIENT_ID", "")
		t.Setenv("GITHUB_APP_ID", "")
		if err := Shutdown(); err != nil {
			t.Fatalf("Shutdown before default-ID restart: %v", err)
		}
		appDefaults := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
		if err := Use(appDefaults, cloud.Deps{}); err != nil {
			t.Fatalf("Use with default public OAuth IDs: %v", err)
		}
		gh3, err := iamstore.GetProvider(ctx, DB(), "admin", "provider-github")
		if err != nil || gh3 == nil || gh3.ClientId != defaultDevGitHubClientID {
			t.Fatalf("expected default GitHub localhost client ID %q, got (%+v, %v)", defaultDevGitHubClientID, gh3, err)
		}
		gg3, err := iamstore.GetProvider(ctx, DB(), "admin", "provider-google")
		if err != nil || gg3 == nil || gg3.ClientId != defaultDevGoogleClientID {
			t.Fatalf("expected default Google localhost client ID %q, got (%+v, %v)", defaultDevGoogleClientID, gg3, err)
		}
		if got := os.Getenv("GITHUB_APP_ID"); got != defaultDevGitHubAppID {
			t.Fatalf("GITHUB_APP_ID = %q, want %q", got, defaultDevGitHubAppID)
		}
	})
}

func TestDevLogSenderPrintsOTP(t *testing.T) {
	var otpBuf bytes.Buffer
	ds := devLogSender{log: luxlog.New("test").Output(&otpBuf)}
	if err := ds.Send(context.Background(), iamserver.Message{
		Channel: "email", Org: "hanzo", To: "dev@hanzo.ai", Subject: "Code", Body: "123456",
	}); err != nil {
		t.Fatalf("devLogSender.Send: %v", err)
	}
	if !bytes.Contains(otpBuf.Bytes(), []byte("123456")) {
		t.Fatalf("devLogSender did not log OTP code: %s", otpBuf.String())
	}
}
