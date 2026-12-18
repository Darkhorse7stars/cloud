// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	cloudiam "hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/iam/pkg/model"
	"hanzo.ai/iam/pkg/schema"
	iamstore "hanzo.ai/iam/pkg/store"
	"hanzo.ai/orm"
	luxlog "lux.network/log"
)

// DevBootstrapEnv opts an ephemeral local dev deployment (such as `hanzo up`)
// into initializing a fresh encrypted identity store + RS256 signing key when
// `{dir}/iam/iam.db` does not exist yet.
//
// Production safety: unset by default, and unconditionally refused whenever
// CLOUD_ENV names a production/mainnet environment so a missing volume mount
// in production can never silently mint an empty identity database.
const DevBootstrapEnv = cloudiam.DevBootstrapEnv

const (
	devCertName    = "cert-local"
	devDefaultOrg  = "hanzo"
	devAppName     = "hanzo-app"
	devConsoleName = cloudiam.DevConsoleClientID
)

func devBootstrapAllowed() bool { return cloudiam.DevBootstrapAllowed() }

// devOTPLogEnabled opts local dev into printing email/SMS OTP codes to stdout
// when no real SMTP/Twilio provider is configured. Off by default so local dev
// defaults cleanly to normal email+password sign-in/sign-up + OAuth + Web3
// wallet connect without trapping developers on an unreachable email-code step.
func devOTPLogEnabled() bool {
	return devBootstrapAllowed() && strings.TrimSpace(os.Getenv("IAM_DEV_EMAIL_OTP")) == "1"
}

// devCodeSigninEnabled reports whether local dev has a real email/SMS delivery
// provider configured (SMTP/Resend/SendGrid/Postmark/Mailgun/Twilio) or has
// explicitly opted into console OTP logging (IAM_DEV_EMAIL_OTP=1).
func devCodeSigninEnabled() bool {
	if devOTPLogEnabled() {
		return true
	}
	for _, k := range []string{
		"SMTP_HOST",
		"RESEND_API_KEY",
		"SENDGRID_API_KEY",
		"POSTMARK_API_KEY",
		"MAILGUN_API_KEY",
		"TWILIO_ACCOUNT_SID",
		"SMS_PROVIDER",
	} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

func devKeysDir(dir string) string {
	return filepath.Join(filepath.Dir(StorePath(dir)), "keys")
}

// devRedirectURIs lists canonical local-dev callback URLs. IAM's
// IsRedirectUriValid matches any port on loopback hosts (localhost / 127.0.0.1)
// when the path matches, plus explicit local dev domains.
func devRedirectURIs() []string {
	return []string{
		"http://localhost/callback",
		"http://localhost/auth/callback",
		"http://127.0.0.1/callback",
		"http://127.0.0.1/auth/callback",
		"http://localhost/v1/iam/callback",
		"http://127.0.0.1/v1/iam/callback",
		"http://localhost/v1/iam/oauth/callback",
		"http://127.0.0.1/v1/iam/oauth/callback",
		"http://[::1]/callback",
		"http://[::1]/auth/callback",
		"https://hanzo.local/callback",
		"https://hanzo.local/auth/callback",
		"https://app.hanzo.local/callback",
		"https://app.hanzo.local/auth/callback",
		"https://console.hanzo.local/callback",
		"https://console.hanzo.local/auth/callback",
		"https://platform.hanzo.local/callback",
		"https://platform.hanzo.local/auth/callback",
		"https://cloud.hanzo.local/callback",
		"https://cloud.hanzo.local/auth/callback",
		"https://hanzo.zt/callback",
		"https://hanzo.zt/auth/callback",
		"https://app.hanzo.zt/callback",
		"https://app.hanzo.zt/auth/callback",
		"https://platform.hanzo.zt/callback",
		"https://platform.hanzo.zt/auth/callback",
		"https://cloud.hanzo.zt/callback",
		"https://cloud.hanzo.zt/auth/callback",
	}
}

func ensureDevSigningKeysEnv(dir string) {
	if !devBootstrapAllowed() {
		return
	}
	if strings.TrimSpace(os.Getenv("IAM_SIGNING_KEYS")) == "" && exists(devKeysDir(dir)) {
		_ = os.Setenv("IAM_SIGNING_KEYS", devKeysDir(dir))
	}
	// Default host-relative issuers in local dev when no issuer is pinned so
	// fresh `hanzo up` boots without requiring manual IAM_ISSUER configuration.
	if strings.TrimSpace(os.Getenv("IAM_ISSUER")) == "" &&
		strings.TrimSpace(os.Getenv("IAM_ISSUER_MAP")) == "" &&
		strings.TrimSpace(os.Getenv("IAM_DEV_HOST_RELATIVE")) == "" {
		_ = os.Setenv("IAM_DEV_HOST_RELATIVE", "1")
	}
	// Grant the bootstrapped local dev hanzo-console confidential client the
	// key-mint, key-resolve, and org/user-admin capabilities when unset so
	// POST /v1/account/keys and Bearer sk-* calls work out of the box.
	for _, envKey := range []string{
		"IAM_KEY_MINT_ALLOWED_APPS",
		"IAM_KEY_RESOLVE_APPS",
		"IAM_PUBLISHABLE_RESOLVE_APPS",
		"IAM_ORG_ADMIN_APPS",
		"IAM_USER_ADMIN_APPS",
	} {
		if strings.TrimSpace(os.Getenv(envKey)) == "" {
			_ = os.Setenv(envKey, devConsoleName)
		}
	}
}

func ensureDevRSAKey(keyPath string) (*rsa.PrivateKey, error) {
	if exists(keyPath) {
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read signing key: %w", err)
		}
		block, _ := pem.Decode(raw)
		if block == nil {
			return nil, fmt.Errorf("decode signing key pem: invalid block")
		}
		if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			return k, nil
		}
		if anyKey, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
			if k, ok := anyKey.(*rsa.PrivateKey); ok {
				return k, nil
			}
		}
		return nil, fmt.Errorf("parse rsa signing key: unsupported format")
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate rsa key: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	if err := writeSynced(keyPath, pemBytes); err != nil {
		return nil, fmt.Errorf("write signing key: %w", err)
	}
	return key, nil
}

func selfSignedDevCertPEM(key *rsa.PrivateKey) (string, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return "", fmt.Errorf("generate cert serial: %w", err)
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "hanzo-local",
			Organization: []string{"Hanzo Local Dev"},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", fmt.Errorf("create self-signed x509 cert: %w", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: der,
	})), nil
}

func ensureDevConsoleSecret(dir string) (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("IAM_MINT_CLIENT_SECRET")); explicit != "" {
		return explicit, nil
	}
	secretPath := cloudiam.DevMintCredsPath(dir)
	if exists(secretPath) {
		raw, err := os.ReadFile(secretPath)
		if err != nil {
			return "", fmt.Errorf("read dev console secret: %w", err)
		}
		if secret := strings.TrimSpace(string(raw)); secret != "" {
			return secret, nil
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate dev console secret: %w", err)
	}
	secret := hex.EncodeToString(buf)
	if err := writeSynced(secretPath, []byte(secret+"\n")); err != nil {
		return "", fmt.Errorf("write dev console secret: %w", err)
	}
	return secret, nil
}

func seedDevEntities(ctx context.Context, db orm.DB, certPEM, consoleSecret string) error {
	existingCert, _ := iamstore.GetCert(ctx, db, "admin", devCertName)
	if existingCert == nil {
		cert := orm.New[model.Cert](db)
		cert.Owner, cert.Name = "admin", devCertName
		cert.DisplayName = "Local Dev Signing Cert"
		cert.Scope = "JWT"
		cert.Type, cert.CryptoAlgorithm, cert.BitSize = "x509", "RS256", 2048
		cert.ExpireInYears = 10
		cert.Certificate = certPEM
		cert.SetId("admin/" + devCertName)
		if err := cert.CreateCtx(ctx); err != nil {
			return fmt.Errorf("seed local cert: %w", err)
		}
	} else if strings.TrimSpace(existingCert.Certificate) == "" && certPEM != "" {
		existingCert.Certificate = certPEM
		if existingCert.Scope == "" {
			existingCert.Scope = "JWT"
		}
		if existingCert.ExpireInYears == 0 {
			existingCert.ExpireInYears = 10
		}
		if err := existingCert.UpdateCtx(ctx); err != nil {
			return fmt.Errorf("repair local cert pem: %w", err)
		}
	}

	if existingOrg, _ := iamstore.GetOrganizationByName(ctx, db, devDefaultOrg); existingOrg == nil {
		org := orm.New[model.Organization](db)
		org.Owner, org.Name = "admin", devDefaultOrg
		org.DisplayName = "Hanzo"
		org.SetId("admin/" + devDefaultOrg)
		if err := org.CreateCtx(ctx); err != nil {
			return fmt.Errorf("seed local org %s: %w", devDefaultOrg, err)
		}
	}

	if existingApp, _ := iamstore.GetApplicationByName(ctx, db, "admin", devAppName); existingApp == nil {
		app := orm.New[model.Application](db)
		app.Owner, app.Name = "admin", devAppName
		app.DisplayName = "Hanzo App"
		app.Organization = devDefaultOrg
		app.ClientId = devAppName
		app.Cert = devCertName
		app.Platform = true
		app.EnablePassword = true
		app.EnableCodeSignin = devCodeSigninEnabled()
		app.EnableSignUp = true
		app.EnableWebAuthn = true
		app.OrgChoiceMode = "create"
		app.GrantTypes = []string{"authorization_code", "refresh_token", "client_credentials"}
		app.RedirectUris = devRedirectURIs()
		app.ExpireInHours = 24
		app.RefreshExpireInHours = 168
		app.SetId("admin/" + devAppName)
		if err := app.CreateCtx(ctx); err != nil {
			return fmt.Errorf("seed local app %s: %w", devAppName, err)
		}
	} else if repairDevApp(existingApp, "") {
		if err := existingApp.UpdateCtx(ctx); err != nil {
			return fmt.Errorf("repair local app %s: %w", devAppName, err)
		}
	}

	existingConsole, _ := iamstore.GetApplicationByName(ctx, db, "admin", devConsoleName)
	if existingConsole == nil {
		console := orm.New[model.Application](db)
		console.Owner, console.Name = "admin", devConsoleName
		console.DisplayName = "Hanzo Console"
		console.Organization = devDefaultOrg
		console.ClientId = devConsoleName
		console.ClientSecret = consoleSecret
		console.Cert = devCertName
		console.Platform = true
		console.EnablePassword = true
		console.EnableCodeSignin = devCodeSigninEnabled()
		console.EnableSignUp = true
		console.EnableWebAuthn = true
		console.OrgChoiceMode = "create"
		console.GrantTypes = []string{"authorization_code", "refresh_token", "client_credentials"}
		console.RedirectUris = devRedirectURIs()
		console.ExpireInHours = 24
		console.RefreshExpireInHours = 168
		console.SetId("admin/" + devConsoleName)
		if err := console.CreateCtx(ctx); err != nil {
			return fmt.Errorf("seed local app %s: %w", devConsoleName, err)
		}
	} else if repairDevApp(existingConsole, consoleSecret) {
		if err := existingConsole.UpdateCtx(ctx); err != nil {
			return fmt.Errorf("repair local app %s: %w", devConsoleName, err)
		}
	}

	if err := seedDevOAuthProviders(ctx, db); err != nil {
		return err
	}

	if err := seedDevPublishableKeys(ctx, db); err != nil {
		return err
	}

	return nil
}

// bootstrapDevStore creates a minimal local identity store with a generated
// RS256 signing key + self-signed X.509 PEM certificate and default org/apps so
// local clusters (`hanzo up`) boot with a working, encrypted-at-rest embedded
// IAM instead of failing closed.
func bootstrapDevStore(dir string) error {
	path := StorePath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("iam dev bootstrap: mkdir %s: %w", filepath.Dir(path), err)
	}

	keysDir := devKeysDir(dir)
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		return fmt.Errorf("iam dev bootstrap: mkdir keys %s: %w", keysDir, err)
	}

	keyPath := filepath.Join(keysDir, devCertName)
	key, err := ensureDevRSAKey(keyPath)
	if err != nil {
		return fmt.Errorf("iam dev bootstrap: %w", err)
	}
	certPEM, err := selfSignedDevCertPEM(key)
	if err != nil {
		return fmt.Errorf("iam dev bootstrap: %w", err)
	}
	consoleSecret, err := ensureDevConsoleSecret(dir)
	if err != nil {
		return fmt.Errorf("iam dev bootstrap: %w", err)
	}
	ensureDevSigningKeysEnv(dir)

	db, err := iamstore.Open("sqlite", path, "")
	if err != nil {
		return fmt.Errorf("iam dev bootstrap: open sqlite store: %w", err)
	}
	defer db.Close()

	if err := seedDevEntities(context.Background(), db, certPEM, consoleSecret); err != nil {
		return fmt.Errorf("iam dev bootstrap: %w", err)
	}

	luxlog.Default().Info("iam dev bootstrap initialized local identity store", "store", path, "keys", keysDir)
	return nil
}

// repairDevStore idempotently ensures an existing local-dev bootstrapped store
// has a valid self-signed X.509 PEM certificate on admin/cert-local and the
// baseline hanzo org + hanzo-app / hanzo-console applications.
func repairDevStore(ctx context.Context, db orm.DB, dir string) error {
	if !devBootstrapAllowed() || db == nil {
		return nil
	}
	keysDir := devKeysDir(dir)
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		return fmt.Errorf("iam dev repair: mkdir keys %s: %w", keysDir, err)
	}
	keyPath := filepath.Join(keysDir, devCertName)
	var certPEM string
	if existingCert, _ := iamstore.GetCert(ctx, db, "admin", devCertName); existingCert == nil || strings.TrimSpace(existingCert.Certificate) == "" {
		key, err := ensureDevRSAKey(keyPath)
		if err != nil {
			return fmt.Errorf("iam dev repair: %w", err)
		}
		certPEM, err = selfSignedDevCertPEM(key)
		if err != nil {
			return fmt.Errorf("iam dev repair: %w", err)
		}
	}
	consoleSecret, err := ensureDevConsoleSecret(dir)
	if err != nil {
		return fmt.Errorf("iam dev repair: %w", err)
	}
	ensureDevSigningKeysEnv(dir)
	if err := seedDevEntities(ctx, db, certPEM, consoleSecret); err != nil {
		return fmt.Errorf("iam dev repair: %w", err)
	}
	return nil
}

// repairDevApp idempotently backfills local-dev redirect URIs, email OTP login
// support, and (when provided) the console client secret on an existing dev app.
func repairDevApp(app *model.Application, secret string) bool {
	changed := false
	if secret != "" && strings.TrimSpace(app.ClientSecret) == "" {
		app.ClientSecret = secret
		changed = true
	}
	if !app.EnablePassword {
		app.EnablePassword = true
		changed = true
	}
	if !app.EnableSignUp {
		app.EnableSignUp = true
		changed = true
	}
	if !app.EnableWebAuthn {
		app.EnableWebAuthn = true
		changed = true
	}
	wantCode := devCodeSigninEnabled()
	if app.EnableCodeSignin != wantCode {
		app.EnableCodeSignin = wantCode
		changed = true
	}
	have := make(map[string]bool, len(app.RedirectUris))
	for _, u := range app.RedirectUris {
		have[u] = true
	}
	for _, u := range devRedirectURIs() {
		if !have[u] {
			app.RedirectUris = append(app.RedirectUris, u)
			have[u] = true
			changed = true
		}
	}
	return changed
}

// devPublishableKeys lists the public, non-secret first-party @hanzo/event
// publishable keys (ORG_KEY in @hanzo/event) seeded ONLY during local dev
// bootstrap so local site/app analytics beacons to POST /v1/event resolve
// without requiring a user Bearer JWT. Never seeded in production.
var devPublishableKeys = []struct {
	org  string
	name string
	key  string
}{
	{org: "hanzo", name: "dev-event-hanzo", key: "pk-CmfLA2K6kvsPflrS9DSkt06H_kSoQB_21sjedt6VJdc"},
	{org: "lux", name: "dev-event-lux", key: "pk-gUZp6ZVfhJzSwK-rb4oLbVkpCnMBx5uSCpxf_5yEhQk"},
	{org: "zoo", name: "dev-event-zoo", key: "pk-3TKpKnERV9AQSsBUERWkZejC1O1mUxc1jRzsP3MPbs4"},
}

func seedDevPublishableKeys(ctx context.Context, db orm.DB) error {
	now := time.Now().UTC().Format(time.RFC3339)
	for _, dk := range devPublishableKeys {
		if existing, err := iamstore.PublishableKeyByAccessKey(ctx, db, dk.key, time.Now()); err == nil && existing != nil {
			continue
		}
		k := orm.New[schema.Key](db)
		k.Owner = dk.org
		k.Name = dk.name
		k.DisplayName = "Local Dev Publishable Analytics Key (" + dk.org + ")"
		k.Type = "Organization"
		k.Organization = dk.org
		k.AccessKey = dk.key
		k.Scope = schema.KeyScopePublish
		k.State = "Active"
		k.CreatedTime = now
		k.UpdatedTime = now
		k.SetId(dk.org + "/" + dk.name)
		if err := k.CreateCtx(ctx); err != nil {
			return fmt.Errorf("seed local publishable key %s: %w", dk.name, err)
		}
	}
	return nil
}

const (
	// Public (non-secret) localhost OAuth app IDs configured for local dev.
	// Applied ONLY when the corresponding client secret env var is present
	// under non-production IAM_DEV_BOOTSTRAP=1.
	defaultDevGitHubAppID    = "6048323"
	defaultDevGitHubClientID = "Iv23liteMrQBMMKICoLj"
	defaultDevGoogleClientID = "113591532635-i9hse6g1grc18bd327m2upbvki7qf3er.apps.googleusercontent.com"
)

type devOAuthProviderSpec struct {
	name            string
	displayName     string
	typ             string
	scopes          string
	idEnvs          []string
	secretEnvs      []string
	defaultClientID string
}

var devOAuthProviderSpecs = []devOAuthProviderSpec{
	{
		name:            "provider-github",
		displayName:     "GitHub",
		typ:             "GitHub",
		scopes:          "read:user+user:email",
		idEnvs:          []string{"GITHUB_CLIENT_ID", "GITHUB_APP_CLIENT_ID"},
		secretEnvs:      []string{"GITHUB_CLIENT_SECRET", "GITHUB_APP_CLIENT_SECRET"},
		defaultClientID: defaultDevGitHubClientID,
	},
	{
		name:            "provider-google",
		displayName:     "Google",
		typ:             "Google",
		scopes:          "openid profile email",
		idEnvs:          []string{"GOOGLE_CLIENT_ID"},
		secretEnvs:      []string{"GOOGLE_CLIENT_SECRET"},
		defaultClientID: defaultDevGoogleClientID,
	},
}

func firstNonEmptyEnv(names []string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

// seedDevOAuthProviders upserts local-dev GitHub and Google OAuth providers and
// attaches them to hanzo-app and hanzo-console when the corresponding
// GITHUB_CLIENT_ID/SECRET and GOOGLE_CLIENT_ID/SECRET env vars are both set.
// Strictly gated on devBootstrapAllowed() — never executes in production.
func seedDevOAuthProviders(ctx context.Context, db orm.DB) error {
	if !devBootstrapAllowed() {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var attached []string
	for _, spec := range devOAuthProviderSpecs {
		clientSecret := firstNonEmptyEnv(spec.secretEnvs)
		if clientSecret == "" {
			continue
		}
		clientID := firstNonEmptyEnv(spec.idEnvs)
		if clientID == "" {
			clientID = spec.defaultClientID
		}
		if clientID == "" {
			continue
		}
		if spec.name == "provider-github" && strings.TrimSpace(os.Getenv("GITHUB_APP_ID")) == "" {
			_ = os.Setenv("GITHUB_APP_ID", defaultDevGitHubAppID)
		}
		existing, _ := iamstore.GetProvider(ctx, db, "admin", spec.name)
		if existing == nil {
			prov := orm.New[schema.Provider](db)
			prov.Owner = "admin"
			prov.Name = spec.name
			prov.CreatedTime = now
			prov.DisplayName = spec.displayName
			prov.Category = "OAuth"
			prov.Type = spec.typ
			prov.Method = "Normal"
			prov.ClientId = clientID
			prov.ClientSecret = clientSecret
			prov.Scopes = spec.scopes
			prov.SetId("admin/" + spec.name)
			if err := prov.CreateCtx(ctx); err != nil {
				return fmt.Errorf("seed local oauth provider %s: %w", spec.name, err)
			}
		} else if existing.ClientId != clientID ||
			existing.ClientSecret != clientSecret ||
			existing.Category != "OAuth" ||
			existing.Type != spec.typ ||
			existing.Scopes != spec.scopes {
			existing.DisplayName = spec.displayName
			existing.Category = "OAuth"
			existing.Type = spec.typ
			existing.Method = "Normal"
			existing.ClientId = clientID
			existing.ClientSecret = clientSecret
			existing.Scopes = spec.scopes
			if err := existing.UpdateCtx(ctx); err != nil {
				return fmt.Errorf("update local oauth provider %s: %w", spec.name, err)
			}
		}
		attached = append(attached, spec.name)
	}
	if len(attached) == 0 {
		return nil
	}
	for _, appName := range []string{devAppName, devConsoleName} {
		app, err := iamstore.GetApplicationByName(ctx, db, "admin", appName)
		if err != nil || app == nil {
			continue
		}
		changed := false
		for _, provName := range attached {
			found := false
			for _, item := range app.Providers {
				if item != nil && item.Name == provName && (item.Owner == "" || item.Owner == "admin") {
					found = true
					if !item.CanSignIn || !item.CanSignUp {
						item.CanSignIn = true
						item.CanSignUp = true
						changed = true
					}
					break
				}
			}
			if !found {
				app.Providers = append(app.Providers, &schema.ProviderItem{
					Owner:     "admin",
					Name:      provName,
					CanSignUp: true,
					CanSignIn: true,
					CanUnlink: true,
				})
				changed = true
			}
		}
		if changed {
			if err := app.UpdateCtx(ctx); err != nil {
				return fmt.Errorf("attach local oauth providers to %s: %w", appName, err)
			}
		}
	}
	return nil
}
