// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/spec"
	"hanzo.ai/iam/pkg/model"
	"hanzo.ai/iam/pkg/schema"
	iamstore "hanzo.ai/iam/pkg/store"
	"hanzo.ai/orm"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// setupPath is the one-time first-admin bootstrap endpoint for embedded local
// IAM stores. Disabled in production and once any owner=="admin" user exists.
const (
	setupPath         = "/v1/iam/setup"
	devAdminAppName   = "hanzo-admin"
	devAdminSecretKey = "admin-client-secret"
)

var setupMu sync.Mutex

func init() {
	spec.Open(setupPath, http.MethodPost)
}

// SetupTokenPath returns where the one-time random setup token is written
// (mode 0600) on first boot of an embedded local IAM store.
func SetupTokenPath(dir string) string {
	return filepath.Join(devKeysDir(dir), "setup-token")
}

func hasAdminUser(ctx context.Context, db orm.DB) (bool, error) {
	rows, err := orm.TypedQuery[schema.User](db).Filter("Owner=", "admin").GetAll(ctx)
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

// ensureSetupToken writes a fresh cryptographically random one-time token file
// (mode 0600) when an embedded local IAM store has no owner=="admin" user yet,
// and removes any stale token file once an admin exists. Only the path is
// logged — never the token value itself.
func ensureSetupToken(ctx context.Context, db orm.DB, dir string) error {
	if !devBootstrapAllowed() || db == nil {
		return nil
	}
	tokenPath := SetupTokenPath(dir)
	existsAdmin, err := hasAdminUser(ctx, db)
	if err != nil {
		return fmt.Errorf("check admin user: %w", err)
	}
	if existsAdmin {
		if err := os.Remove(tokenPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove completed setup token: %w", err)
		}
		return nil
	}
	if raw, err := os.ReadFile(tokenPath); err == nil && strings.TrimSpace(string(raw)) != "" {
		luxlog.Default().Info("iam first-boot setup pending: POST "+setupPath+" with X-Setup-Token from token file to create initial owner=admin account", "token_file", tokenPath)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
		return fmt.Errorf("mkdir setup token dir: %w", err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Errorf("generate setup token: %w", err)
	}
	if err := writeSynced(tokenPath, []byte(hex.EncodeToString(buf)+"\n")); err != nil {
		return fmt.Errorf("write setup token: %w", err)
	}
	luxlog.Default().Info("iam first-boot setup token created: POST "+setupPath+" with X-Setup-Token from token file to create initial owner=admin account", "token_file", tokenPath)
	return nil
}

type setupRequest struct {
	Token       string `json:"token,omitempty"`
	Username    string `json:"username"`
	Email       string `json:"email"`
	Password    string `json:"password"`
	DisplayName string `json:"displayName,omitempty"`
}

type setupResponse struct {
	ID          string `json:"id"`
	Owner       string `json:"owner"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email"`
	IsAdmin     bool   `json:"isAdmin"`
	ClientID    string `json:"clientId"`
	TOTPSecret  string `json:"totpSecret"`
	OTPAuthURL  string `json:"otpauthUrl"`
}

func ensureDevAdminApp(ctx context.Context, db orm.DB, dir string) error {
	if existingOrg, _ := iamstore.GetOrganizationByName(ctx, db, "admin"); existingOrg == nil {
		org := orm.New[model.Organization](db)
		org.Owner, org.Name = "admin", "admin"
		org.DisplayName = "Admin"
		org.SetId("admin/admin")
		if err := org.CreateCtx(ctx); err != nil {
			return fmt.Errorf("seed admin org: %w", err)
		}
	}
	secretPath := filepath.Join(devKeysDir(dir), devAdminSecretKey)
	var clientSecret string
	if raw, err := os.ReadFile(secretPath); err == nil && strings.TrimSpace(string(raw)) != "" {
		clientSecret = strings.TrimSpace(string(raw))
	} else {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return fmt.Errorf("generate admin client secret: %w", err)
		}
		clientSecret = hex.EncodeToString(buf)
		if err := writeSynced(secretPath, []byte(clientSecret+"\n")); err != nil {
			return fmt.Errorf("write admin client secret: %w", err)
		}
	}
	existingApp, _ := iamstore.GetApplicationByName(ctx, db, "admin", devAdminAppName)
	if existingApp == nil {
		app := orm.New[model.Application](db)
		app.Owner, app.Name = "admin", devAdminAppName
		app.DisplayName = "Hanzo Admin"
		app.Organization = "admin"
		app.ClientId = devAdminAppName
		app.ClientSecret = clientSecret
		app.Cert = devCertName
		app.Platform = true
		app.EnablePassword = true
		app.EnableSignUp = false
		app.EnableWebAuthn = true
		app.GrantTypes = []string{"authorization_code", "refresh_token"}
		app.RedirectUris = devRedirectURIs()
		app.ExpireInHours = 24
		app.RefreshExpireInHours = 168
		app.SetId("admin/" + devAdminAppName)
		if err := app.CreateCtx(ctx); err != nil {
			return fmt.Errorf("seed admin app: %w", err)
		}
	}
	return nil
}

type setupOps struct {
	dir string
}

func mountSetup(app *zip.App, dir string) {
	o := setupOps{dir: dir}
	app.Post(setupPath, o.setup,
		zip.WithStatus(http.StatusCreated),
		zip.WithSummary("Bootstrap the initial owner=admin account using the one-time setup token"),
	)
}

func (o setupOps) setup(ctx context.Context, req *setupRequest) (*setupResponse, error) {
	if !devBootstrapAllowed() {
		return nil, zip.Errorf(http.StatusForbidden, "first-admin setup is only available in local embedded bootstrap mode")
	}
	db := DB()
	if db == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "iam identity store is not open")
	}

	setupMu.Lock()
	defer setupMu.Unlock()

	tokenPath := SetupTokenPath(o.dir)
	wantRaw, err := os.ReadFile(tokenPath)
	if err != nil {
		return nil, zip.Errorf(http.StatusForbidden, "first-admin setup token is not present (setup already completed or disabled)")
	}
	want := strings.TrimSpace(string(wantRaw))
	if want == "" {
		return nil, zip.Errorf(http.StatusForbidden, "first-admin setup token is empty")
	}

	var got string
	if c, ok := cloud.Request(ctx); ok {
		got = strings.TrimSpace(c.Header("X-Setup-Token"))
	}
	if got == "" && req != nil {
		got = strings.TrimSpace(req.Token)
	}
	if len(got) != len(want) || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return nil, zip.Errorf(http.StatusForbidden, "invalid setup token")
	}

	existsAdmin, err := hasAdminUser(ctx, db)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "check admin user: %v", err)
	}
	if existsAdmin {
		_ = os.Remove(tokenPath)
		return nil, zip.ErrConflict("an owner=admin user already exists")
	}

	var username, email, password, displayName string
	if req != nil {
		username = strings.TrimSpace(req.Username)
		email = strings.TrimSpace(req.Email)
		password = req.Password
		displayName = strings.TrimSpace(req.DisplayName)
	}
	if username == "" || strings.ContainsAny(username, "/ \t\r\n") {
		return nil, zip.ErrBadRequest("username is required and cannot contain '/' or whitespace")
	}
	if email == "" || !strings.Contains(email, "@") {
		return nil, zip.ErrBadRequest("a valid email is required")
	}
	if len(password) < 8 {
		return nil, zip.ErrBadRequest("password must be at least 8 characters")
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to hash password")
	}

	if displayName == "" {
		displayName = username
	}
	now := time.Now().UTC().Format(time.RFC3339)
	id := "admin/" + username

	if err := ensureDevAdminApp(ctx, db, o.dir); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "ensure admin app: %v", err)
	}

	totpBytes := make([]byte, 20)
	if _, err := rand.Read(totpBytes); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "failed to generate totp secret")
	}
	totpSecret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(totpBytes)
	otpURL := "otpauth://totp/" + url.PathEscape("Hanzo:"+id) + "?secret=" + totpSecret + "&issuer=Hanzo"

	u := orm.New[schema.User](db)
	u.Owner = "admin"
	u.Name = username
	u.DisplayName = displayName
	u.Email = email
	u.IsAdmin = true
	u.PasswordHash = string(hash)
	u.PasswordType = "bcrypt"
	u.TotpSecret = totpSecret
	u.PreferredMfaType = "app"
	u.SignupApplication = devAdminAppName
	u.CreatedTime = now
	u.UpdatedTime = now
	u.SetId(id)
	if err := u.CreateCtx(ctx); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "create admin user: %v", err)
	}

	_ = os.Remove(tokenPath)
	return &setupResponse{
		ID:          id,
		Owner:       "admin",
		Name:        username,
		DisplayName: displayName,
		Email:       email,
		IsAdmin:     true,
		ClientID:    devAdminAppName,
		TOTPSecret:  totpSecret,
		OTPAuthURL:  otpURL,
	}, nil
}
