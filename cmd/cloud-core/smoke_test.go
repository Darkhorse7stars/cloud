// Copyright © 2026 Hanzo AI. MIT License.

package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/manifest/profile"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestCoreBinaryLinksOnlyCoreAndNothingPrivate(t *testing.T) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("test binary carries no build info")
	}
	privatePrefixes := []string{
		"github.com/" + "hanzo-inc/",
		"github.com/hanzoai/" + "plans",
		"github.com/hanzoai/" + "pricing",
		"github.com/hanzoai/" + "licensing",
		"github.com/hanzoai/" + "newsletter",
		"github.com/hanzoai/" + "git",
		"github.com/luxfi/" + "aml",
		"lux.network/" + "aml",
		"github.com/" + "lux-private/",
		"github.com/luxfi/" + "private",
		"lux.network/" + "private",
	}
	for _, dep := range info.Deps {
		for _, prefix := range privatePrefixes {
			if dep.Path == prefix || strings.HasPrefix(dep.Path, prefix+"/") || (strings.HasSuffix(prefix, "/") && strings.HasPrefix(dep.Path, prefix)) {
				t.Errorf("core binary links private module %s", dep.Path)
			}
		}
	}

	cmd := exec.Command("go", "list", "-deps", ".")
	cmd.Env = append(cmd.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	forbidden := map[string]bool{
		"hanzo.ai/cloud/cmd/cloud/full":      true,
		"hanzo.ai/cloud/apps/commerce":       true,
		"hanzo.ai/cloud/apps/dns":            true,
		"hanzo.ai/cloud/apps/skills":         true,
		"hanzo.ai/cloud/apps/workflow":       true,
		"hanzo.ai/cloud/apps/billing":        true,
		"hanzo.ai/cloud/apps/auto":           true,
		"hanzo.ai/cloud/apps/flow":           true,
		"hanzo.ai/cloud/apps/allowance":      true,
		"hanzo.ai/cloud/apps/prompt":         true,
		"hanzo.ai/cloud/apps/webhook":        true,
		"hanzo.ai/cloud/apps/usage":          true,
		"hanzo.ai/cloud/apps/destination":    true,
		"hanzo.ai/cloud/apps/pref":           true,
		"hanzo.ai/cloud/apps/device":         true,
		"hanzo.ai/cloud/apps/notify":         true,
		"hanzo.ai/cloud/apps/entitlement":    true,
		"hanzo.ai/cloud/apps/registry":       true,
		"hanzo.ai/cloud/apps/compliance":     true,
		"hanzo.ai/cloud/apps/reward":         true,
		"hanzo.ai/cloud/apps/triage":         true,
		"hanzo.ai/cloud/apps/agents/compose": true,
		"hanzo.ai/cloud/apps/environment":    true,
		"hanzo.ai/cloud/apps/git":            true,
		"hanzo.ai/cloud/apps/transport":      true,
		"hanzo.ai/cloud/apps/research":       true,
		"hanzo.ai/cloud/apps/science":        true,
		"hanzo.ai/cloud/apps/train":          true,
	}
	for pkg := range strings.FieldsSeq(string(out)) {
		if forbidden[pkg] {
			t.Errorf("cmd/cloud-core must not link non-core package %s", pkg)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func totpCode(secret string, now time.Time) (string, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil {
		return "", err
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(now.Unix()/30))
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := (binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff) % 1000000
	return fmt.Sprintf("%06d", code), nil
}

func TestCoreBinaryBootSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary boot smoke test in -short mode")
	}
	bin := filepath.Join(t.TempDir(), "cloud-core")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(build.Environ(), "CGO_ENABLED=1", "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build cloud-core: %v\n%s", err, out)
	}

	httpAddr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	zapAddr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	dataDir := t.TempDir()
	runDir := t.TempDir()
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	cmd := exec.Command(bin, "--listen", httpAddr, "--zap", zapAddr)
	cmd.Env = append(os.Environ(),
		"CLOUD_BRAND=hanzo",
		"CLOUD_IAM_ISSUER=https://hanzo.id",
		"IAM_ISSUER=https://hanzo.id",
		"CLOUD_DATA_DIR="+dataDir,
		"ZIP_RUNTIME_DIR="+runDir,
		"CLOUD_MASTER_KEY="+key,
		"CLOUD_SQL_DSN=",
		"CLOUD_ENV=local",
		"O11Y_PROBES=false",
		"O11Y_UPSTREAM=",
		"O11Y_DATASTORE_DSN=",
		"DATASTORE_ADDR=",
		"CLOUD_PUBSUB_URL=",
		"S3_ADMIN_ACCESS_KEY=",
		"S3_ADMIN_SECRET_KEY=",
		"CLOUD_OBJECT_STORE=",
		"CLOUD_EVENT_STORE=",
		"CLOUD_TASK_STORE=",
		"CLOUD_BASE_EMBED=",
		"IAM_DEV_BOOTSTRAP=",
		"CLOUD_PROFILE="+profile.Core.String(),
		"CLOUD_PLUGINS=",
	)
	// Strip explicitly cleared env keys so host-level defaults kick in truly unset.
	filtered := make([]string, 0, len(cmd.Env))
	drop := map[string]bool{
		"CLOUD_OBJECT_STORE": true,
		"CLOUD_EVENT_STORE":  true,
		"CLOUD_TASK_STORE":   true,
		"CLOUD_BASE_EMBED":   true,
		"IAM_DEV_BOOTSTRAP":  true,
		"CLOUD_AUDIT_LOCAL":  true,
		"O11Y_UPSTREAM":      true,
		"O11Y_DATASTORE_DSN": true,
		"DATASTORE_ADDR":     true,
		"CLOUD_PUBSUB_URL":   true,
		"CLOUD_KMS_ADDR":     true,
		"IAM_ISSUER":         true,
		"CLOUD_IAM_ISSUER":   true,
	}
	for _, kv := range cmd.Env {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] {
			continue
		}
		filtered = append(filtered, kv)
	}
	cmd.Env = filtered
	var logBuf syncBuffer
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start cloud-core: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(os.Interrupt)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
	})

	baseURL := "http://" + httpAddr
	client := &http.Client{Timeout: 10 * time.Second}
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("cloud-core did not become healthy in 20s; logs:\n%s", logBuf.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	// On a clean install with empty CLOUD_DATA_DIR and zero external services,
	// every core health route must answer 200 JSON (no 503 *_no_store, no 502, no HTML).
	for _, tc := range []struct {
		path string
	}{
		{"/healthz"},
		{"/v1/openapi.json"},
		{"/v1/platform/capabilities"},
		{"/v1/iam/health"},
		{"/v1/base/health"},
		{"/v1/s3/health"},
		{"/v1/o11y/health"},
		{"/v1/project/health"},
		{"/v1/task/health"},
		{"/v1/event/health"},
		{"/v1/settings/health"},
		{"/v1/models"},
	} {
		resp, err := client.Get(baseURL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("core route GET %s returned %d (want 200): %s\nlogs:\n%s", tc.path, resp.StatusCode, body, logBuf.String())
		}
		if strings.Contains(string(body), "<html") {
			t.Errorf("core route GET %s fell through to HTML: %.160s", tc.path, body)
		}
		if strings.Contains(string(body), `"not_enabled"`) {
			t.Errorf("core route GET %s returned not_enabled: %s", tc.path, body)
		}
	}

	// Capabilities document must reflect all core capabilities (including iam) available,
	// and non-core unavailable.
	capResp, err := client.Get(baseURL + "/v1/platform/capabilities")
	if err != nil {
		t.Fatalf("GET /v1/platform/capabilities: %v", err)
	}
	var capDoc struct {
		Capabilities map[string]struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		} `json:"capabilities"`
	}
	if err := json.NewDecoder(capResp.Body).Decode(&capDoc); err != nil {
		_ = capResp.Body.Close()
		t.Fatalf("decode capabilities: %v", err)
	}
	_ = capResp.Body.Close()
	for _, name := range []string{"iam", "base", "s3", "o11y", "project", "task", "event", "settings", "ai"} {
		if !capDoc.Capabilities[name].Available {
			t.Errorf("core capability %q reported unavailable: %+v", name, capDoc.Capabilities[name])
		}
	}
	for _, name := range []string{"commerce", "dns", "billing", "sandbox"} {
		if capDoc.Capabilities[name].Available {
			t.Errorf("non-core capability %q must be unavailable in core profile", name)
		}
	}

	// First-admin bootstrap via one-time random setup token file (never a default credential).
	tokenPath := filepath.Join(dataDir, "iam", "keys", "setup-token")
	rawTok, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("read first-boot setup token %s: %v\nlogs:\n%s", tokenPath, err, logBuf.String())
	}
	setupToken := strings.TrimSpace(string(rawTok))
	if len(setupToken) < 32 {
		t.Fatalf("setup token too short: %d chars", len(setupToken))
	}
	if strings.Contains(logBuf.String(), setupToken) {
		t.Errorf("setup token value must not be logged in plaintext")
	}

	pwBytes := make([]byte, 16)
	if _, err := rand.Read(pwBytes); err != nil {
		t.Fatal(err)
	}
	adminPassword := "Smk!" + hex.EncodeToString(pwBytes)

	doJSON := func(method, path, bearer, setupTok string, body any) (int, []byte) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, merr := json.Marshal(body)
			if merr != nil {
				t.Fatalf("marshal %s %s: %v", method, path, merr)
			}
			rd = bytes.NewReader(b)
		}
		req, rerr := http.NewRequest(method, baseURL+path, rd)
		if rerr != nil {
			t.Fatalf("new req %s %s: %v", method, path, rerr)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if setupTok != "" {
			req.Header.Set("X-Setup-Token", setupTok)
		}
		resp, derr := client.Do(req)
		if derr != nil {
			t.Fatalf("%s %s: %v", method, path, derr)
		}
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, respBody
	}

	if code, body := doJSON(http.MethodPost, "/v1/iam/setup", "", "wrong-token", map[string]string{
		"username": "rootadmin",
		"email":    "rootadmin@example.com",
		"password": adminPassword,
	}); code != http.StatusForbidden {
		t.Fatalf("setup with wrong token = %d %s, want 403", code, body)
	}

	code, setupBody := doJSON(http.MethodPost, "/v1/iam/setup", "", setupToken, map[string]string{
		"username":    "rootadmin",
		"email":       "rootadmin@example.com",
		"password":    adminPassword,
		"displayName": "Root Admin",
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /v1/iam/setup = %d %s, want 201\nlogs:\n%s", code, setupBody, logBuf.String())
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("setup token file must be deleted after completion, err=%v", err)
	}
	if code, body := doJSON(http.MethodPost, "/v1/iam/setup", "", setupToken, map[string]string{
		"username": "second",
		"email":    "second@example.com",
		"password": adminPassword,
	}); code != http.StatusForbidden {
		t.Fatalf("replayed setup = %d %s, want 403", code, body)
	}

	// Authenticate via the real OAuth2 Authorization Code + PKCE + TOTP MFA flow
	// against the dedicated hanzo-admin client (owner=="admin" requires both
	// Organization=="admin" confinement and mandatory 2FA).
	var setupOut struct {
		ClientID   string `json:"clientId"`
		TOTPSecret string `json:"totpSecret"`
	}
	if err := json.Unmarshal(setupBody, &setupOut); err != nil || setupOut.ClientID == "" || setupOut.TOTPSecret == "" {
		t.Fatalf("decode setup response: %v (%s)", err, setupBody)
	}
	verifierRaw := make([]byte, 32)
	if _, err := rand.Read(verifierRaw); err != nil {
		t.Fatal(err)
	}
	codeVerifier := base64.RawURLEncoding.EncodeToString(verifierRaw)
	sum := sha256.Sum256([]byte(codeVerifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	redirectURI := "http://127.0.0.1/callback"

	doJSONWithCookies := func(method, path, bearer, setupTok, cookie string, body any) (int, []byte, http.Header) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, merr := json.Marshal(body)
			if merr != nil {
				t.Fatalf("marshal %s %s: %v", method, path, merr)
			}
			rd = bytes.NewReader(b)
		}
		req, rerr := http.NewRequest(method, baseURL+path, rd)
		if rerr != nil {
			t.Fatalf("new req %s %s: %v", method, path, rerr)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if setupTok != "" {
			req.Header.Set("X-Setup-Token", setupTok)
		}
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		resp, derr := client.Do(req)
		if derr != nil {
			t.Fatalf("%s %s: %v", method, path, derr)
		}
		respBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, respBody, resp.Header
	}

	loginCode, loginBody, loginHdr := doJSONWithCookies(http.MethodPost, "/v1/iam/login", "", "", "", map[string]string{
		"application":         setupOut.ClientID,
		"organization":        "admin",
		"username":            "rootadmin",
		"password":            adminPassword,
		"type":                "code",
		"clientId":            setupOut.ClientID,
		"redirectUri":         redirectURI,
		"scope":               "openid profile email",
		"codeChallenge":       codeChallenge,
		"codeChallengeMethod": "S256",
	})
	if loginCode != http.StatusOK {
		t.Fatalf("POST /v1/iam/login = %d %s, want 200", loginCode, loginBody)
	}
	var loginEnv struct {
		Status string `json:"status"`
		Data   string `json:"data"`
	}
	if err := json.Unmarshal(loginBody, &loginEnv); err != nil || loginEnv.Status != "ok" {
		t.Fatalf("POST /v1/iam/login unexpected envelope: %s", loginBody)
	}
	authCode := loginEnv.Data
	if authCode == "NextMfa" {
		var cookieParts []string
		var challenge string
		for _, sc := range loginHdr.Values("Set-Cookie") {
			kv, _, _ := strings.Cut(sc, ";")
			cookieParts = append(cookieParts, kv)
			if k, v, ok := strings.Cut(kv, "="); ok && strings.HasSuffix(k, "challenge") {
				challenge = v
			}
		}
		passcode, err := totpCode(setupOut.TOTPSecret, time.Now())
		if err != nil {
			t.Fatalf("generate totp code: %v", err)
		}
		mfaCode, mfaBody, _ := doJSONWithCookies(http.MethodPost, "/v1/iam/login", "", "", strings.Join(cookieParts, "; "), map[string]string{
			"application":         setupOut.ClientID,
			"organization":        "admin",
			"type":                "code",
			"clientId":            setupOut.ClientID,
			"redirectUri":         redirectURI,
			"scope":               "openid profile email",
			"codeChallenge":       codeChallenge,
			"codeChallengeMethod": "S256",
			"challenge":           challenge,
			"mfaType":             "app",
			"passcode":            passcode,
		})
		if mfaCode != http.StatusOK {
			t.Fatalf("MFA login = %d %s, want 200", mfaCode, mfaBody)
		}
		if err := json.Unmarshal(mfaBody, &loginEnv); err != nil || loginEnv.Status != "ok" || loginEnv.Data == "" || loginEnv.Data == "NextMfa" {
			t.Fatalf("MFA login unexpected envelope: %s", mfaBody)
		}
		authCode = loginEnv.Data
	}

	secretRaw, err := os.ReadFile(filepath.Join(dataDir, "iam", "keys", "admin-client-secret"))
	if err != nil {
		t.Fatalf("read admin client secret: %v", err)
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"redirect_uri":  {redirectURI},
		"client_id":     {setupOut.ClientID},
		"client_secret": {strings.TrimSpace(string(secretRaw))},
		"code_verifier": {codeVerifier},
	}
	tokResp, err := client.Post(baseURL+"/v1/iam/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("POST /v1/iam/oauth/token: %v", err)
	}
	tokBody, _ := io.ReadAll(tokResp.Body)
	_ = tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/iam/oauth/token = %d %s, want 200", tokResp.StatusCode, tokBody)
	}
	var tokOut struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(tokBody, &tokOut); err != nil || tokOut.AccessToken == "" {
		t.Fatalf("decode access_token: %v (%s)", err, tokBody)
	}
	jwtParts := strings.Split(tokOut.AccessToken, ".")
	if len(jwtParts) != 3 {
		t.Fatalf("access_token is not a 3-part JWT")
	}
	claimsRaw, err := base64.RawURLEncoding.DecodeString(jwtParts[1])
	if err != nil {
		t.Fatalf("decode JWT payload: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(claimsRaw, &claims); err != nil {
		t.Fatalf("unmarshal JWT claims: %v", err)
	}
	if claims["owner"] != "admin" {
		t.Fatalf("JWT owner claim = %v, want admin (claims=%v)", claims["owner"], claims)
	}
	token := tokOut.AccessToken

	// 1. project: create + list
	if code, body := doJSON(http.MethodPost, "/v1/project", token, "", map[string]string{
		"name": "Smoke Site",
		"slug": "smoke-site",
	}); code != http.StatusCreated {
		t.Fatalf("POST /v1/project = %d %s, want 201", code, body)
	}
	if code, body := doJSON(http.MethodGet, "/v1/project", token, "", nil); code != http.StatusOK || !strings.Contains(string(body), "smoke-site") {
		t.Fatalf("GET /v1/project = %d %s, want 200 containing smoke-site", code, body)
	}

	// 2. settings: write + read
	if code, body := doJSON(http.MethodPut, "/v1/settings/platform-console", token, "", map[string]any{
		"config": map[string]any{"theme": "dark"},
	}); code != http.StatusOK {
		t.Fatalf("PUT /v1/settings/platform-console = %d %s, want 200", code, body)
	}
	if code, body := doJSON(http.MethodGet, "/v1/settings/platform-console", token, "", nil); code != http.StatusOK || !strings.Contains(string(body), `"dark"`) {
		t.Fatalf("GET /v1/settings/platform-console = %d %s, want 200 containing dark", code, body)
	}

	// 3. s3 (local embedded object.Store): create bucket + put/get blob + list objects
	if code, body := doJSON(http.MethodPost, "/v1/s3/buckets", token, "", map[string]string{"name": "smoke"}); code != http.StatusCreated {
		t.Fatalf("POST /v1/s3/buckets = %d %s, want 201", code, body)
	}
	putReq, _ := http.NewRequest(http.MethodPut, baseURL+"/v1/s3/buckets/smoke/blob/hello.txt", strings.NewReader("hello-embedded-s3"))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putReq.Header.Set("Content-Type", "text/plain")
	putResp, err := client.Do(putReq)
	if err != nil {
		t.Fatalf("PUT s3 blob: %v", err)
	}
	putBody, _ := io.ReadAll(putResp.Body)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT s3 blob = %d %s, want 200", putResp.StatusCode, putBody)
	}
	getReq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/s3/buckets/smoke/blob/hello.txt", nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	getResp, err := client.Do(getReq)
	if err != nil {
		t.Fatalf("GET s3 blob: %v", err)
	}
	getBody, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || string(getBody) != "hello-embedded-s3" {
		t.Fatalf("GET s3 blob = %d %q, want 200 hello-embedded-s3", getResp.StatusCode, string(getBody))
	}
	if code, body := doJSON(http.MethodGet, "/v1/s3/buckets/smoke/objects", token, "", nil); code != http.StatusOK || !strings.Contains(string(body), "hello.txt") {
		t.Fatalf("GET s3 objects = %d %s, want 200 containing hello.txt", code, body)
	}

	// 4. event (embedded SQLite + in-process bus): record + query
	evBody, _ := json.Marshal(map[string]any{
		"type":       "pageview",
		"event":      "$pageview",
		"timestamp":  time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		"distinctId": "rootadmin",
		"path":       "/smoke",
	})
	evReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/event", bytes.NewReader(evBody))
	evReq.Header.Set("Authorization", "Bearer "+token)
	evReq.Header.Set("Content-Type", "application/json")
	// Set a browser User-Agent so audience bot classification counts this pageview.
	evReq.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X) HanzoSmoke/1.0")
	evResp, err := client.Do(evReq)
	if err != nil {
		t.Fatalf("POST /v1/event: %v", err)
	}
	evRespBody, _ := io.ReadAll(evResp.Body)
	_ = evResp.Body.Close()
	if evResp.StatusCode != http.StatusOK || !strings.Contains(string(evRespBody), `"accepted":1`) {
		t.Fatalf("POST /v1/event = %d %s, want 200 accepted:1", evResp.StatusCode, evRespBody)
	}
	if code, body := doJSON(http.MethodGet, "/v1/event/insights/events", token, "", nil); code != http.StatusOK || !strings.Contains(string(body), "/smoke") {
		t.Fatalf("GET /v1/event/insights/events = %d %s, want 200 containing /smoke", code, body)
	}
	if code, body := doJSON(http.MethodGet, "/v1/event/overview?range=24h", token, "", nil); code != http.StatusOK || !strings.Contains(string(body), `"pageviews":1`) {
		t.Fatalf("GET /v1/event/overview = %d %s, want 200 with pageviews:1", code, body)
	}

	// 5. task (embedded tracker Store): create project + create issue + list issues
	if code, body := doJSON(http.MethodPost, "/v1/task/projects", token, "", map[string]string{
		"key":  "CORE",
		"name": "Core Board",
	}); code != http.StatusCreated {
		t.Fatalf("POST /v1/task/projects = %d %s, want 201", code, body)
	}
	if code, body := doJSON(http.MethodPost, "/v1/task/projects/CORE/issues", token, "", map[string]string{
		"title":    "Smoke task",
		"status":   "todo",
		"priority": "high",
	}); code != http.StatusCreated {
		t.Fatalf("POST /v1/task/projects/CORE/issues = %d %s, want 201", code, body)
	}
	if code, body := doJSON(http.MethodGet, "/v1/task/projects/CORE/issues", token, "", nil); code != http.StatusOK || !strings.Contains(string(body), "Smoke task") {
		t.Fatalf("GET /v1/task/projects/CORE/issues = %d %s, want 200 containing Smoke task", code, body)
	}

	// 6. base + o11y + ai
	if code, body := doJSON(http.MethodGet, "/v1/base/bases", token, "", nil); code != http.StatusOK {
		t.Fatalf("GET /v1/base/bases = %d %s, want 200", code, body)
	}
	if code, body := doJSON(http.MethodGet, "/v1/o11y/health", token, "", nil); code != http.StatusOK {
		t.Fatalf("GET /v1/o11y/health = %d %s, want 200", code, body)
	}
	if code, body := doJSON(http.MethodGet, "/v1/models", token, "", nil); code != http.StatusOK {
		t.Fatalf("GET /v1/models = %d %s, want 200", code, body)
	}

	// Non-core routes must return 404 not_enabled.
	for _, path := range []string{
		"/v1/commerce/health",
		"/v1/dns/health",
		"/v1/billing/plans",
		"/.well-known/acp.json",
		"/v1/sandbox/health",
	} {
		resp, err := client.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("non-core GET %s = %d %s, want 404 not_enabled", path, resp.StatusCode, body)
			continue
		}
		var errPayload map[string]string
		if err := json.Unmarshal(body, &errPayload); err != nil || errPayload["error"] != "not_enabled" {
			t.Errorf("non-core GET %s body = %s, want error=not_enabled", path, body)
		}
	}
}
