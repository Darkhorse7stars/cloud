package security

import (
	"bytes"
	"context"
	"crypto"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

type memKMS struct {
	mu      sync.RWMutex
	secrets map[string][]byte
}

func newMemKMS() *memKMS { return &memKMS{secrets: map[string][]byte{}} }

func (m *memKMS) GetSecret(_ context.Context, ref string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.secrets[ref]
	if !ok {
		return nil, secret.ErrNone
	}
	return append([]byte(nil), v...), nil
}

func (m *memKMS) PutSecret(_ context.Context, ref string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.secrets[ref] = append([]byte(nil), value...)
	return nil
}

func (m *memKMS) DeleteSecret(_ context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.secrets[ref]; !ok {
		return secret.ErrNone
	}
	delete(m.secrets, ref)
	return nil
}

func (m *memKMS) Sign(_ context.Context, _ string, _ []byte) ([]byte, error) {
	return nil, secret.ErrNone
}

func mountAppWithKMS(t *testing.T, kms secret.Store) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	app.Use(cloud.Bridge())
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("CLOUD_DOMAIN", "api.hanzo.test")
	if err := Use(app, cloud.Deps{KMS: kms}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })
	return app
}

// generateTestPGPKey builds a Curve25519 (Ed25519 + Cv25519) keypair matching
// security@hanzo.ai, encrypted with passphrase, returning armored private and public blocks.
func generateTestPGPKey(t *testing.T, name, email, passphrase string) (privArmor, pubArmor, fp string) {
	t.Helper()
	cfg := &packet.Config{
		Algorithm:   packet.PubKeyAlgoEdDSA,
		DefaultHash: crypto.SHA256,
	}
	ent, err := openpgp.NewEntity(name, "", email, cfg)
	if err != nil {
		t.Fatalf("NewEntity: %v", err)
	}
	if passphrase != "" {
		if err := ent.PrivateKey.Encrypt([]byte(passphrase)); err != nil {
			t.Fatalf("encrypt primary key: %v", err)
		}
		for i := range ent.Subkeys {
			if err := ent.Subkeys[i].PrivateKey.Encrypt([]byte(passphrase)); err != nil {
				t.Fatalf("encrypt subkey: %v", err)
			}
		}
	}

	var privBuf bytes.Buffer
	pw, err := armor.Encode(&privBuf, openpgp.PrivateKeyType, nil)
	if err != nil {
		t.Fatalf("armor priv: %v", err)
	}
	if err := ent.SerializePrivateWithoutSigning(pw, nil); err != nil {
		t.Fatalf("serialize priv: %v", err)
	}
	_ = pw.Close()

	pub, err := armorPublicKey(ent)
	if err != nil {
		t.Fatalf("armor pub: %v", err)
	}
	return privBuf.String(), pub, entityFingerprint(ent)
}

func doAs(t *testing.T, app *zip.App, method, path, org string, hdrs map[string]string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", "u_"+org)
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := app.Test(req, testCfg)
	if err != nil {
		t.Fatalf("Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// TestPGPRoundTrip proves encrypt -> decrypt and sign -> verify (clearsign and
// detached) work end-to-end with an Ed25519/Cv25519 KMS-sealed key, including
// calls from an org machine client (hanzo-grok-bot) without ever returning key material.
func TestPGPRoundTrip(t *testing.T) {
	kms := newMemKMS()
	const pass = "super-secret-pgp-passphrase-never-leak"
	priv, _, wantFP := generateTestPGPKey(t, "Hanzo AI Security", "security@hanzo.ai", pass)
	_, researcherPub, _ := generateTestPGPKey(t, "External Researcher", "researcher@example.org", "")

	_ = kms.PutSecret(context.Background(), pgpSecretRef("hanzo", pgpPrivateKeySecret), []byte(priv))
	_ = kms.PutSecret(context.Background(), pgpSecretRef("hanzo", pgpPassphraseSecret), []byte(pass+"\n"))

	app := mountAppWithKMS(t, kms)
	botHdr := map[string]string{"X-User-Id": "hanzo-grok-bot", "X-User-IsApp": "true"}
	adminHdr := map[string]string{"X-User-IsOrgAdmin": "true"}

	// 1. Public key endpoint works for any validated org member and never returns private key.
	code, body := doAs(t, app, http.MethodGet, "/v1/security/pgp/public-key", "hanzo", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("public-key want 200, got %d (%s)", code, body)
	}
	if bytes.Contains(body, []byte("PRIVATE KEY")) || bytes.Contains(body, []byte(pass)) {
		t.Fatalf("public-key leaked secret material: %s", body)
	}
	var pubView pgpPublicKeyView
	if err := json.Unmarshal(body, &pubView); err != nil {
		t.Fatalf("public-key json: %v", err)
	}
	if pubView.Fingerprint != wantFP || !strings.Contains(pubView.PublicKey, "BEGIN PGP PUBLIC KEY BLOCK") {
		t.Fatalf("unexpected public-key view: %+v", pubView)
	}

	// 2. Encrypt to org's own key (with sign=true as bot) -> Decrypt as bot.
	report := "CRITICAL: SSRF on staging endpoint — reproduction steps attached."
	code, body = doAs(t, app, http.MethodPost, "/v1/security/pgp/encrypt", "hanzo", botHdr, pgpEncryptReq{
		Plaintext: report,
		Sign:      true,
	})
	if code != http.StatusOK {
		t.Fatalf("encrypt want 200, got %d (%s)", code, body)
	}
	var encView pgpEncryptView
	if err := json.Unmarshal(body, &encView); err != nil {
		t.Fatalf("encrypt json: %v", err)
	}
	if !encView.Signed || !strings.Contains(encView.Ciphertext, "BEGIN PGP MESSAGE") {
		t.Fatalf("unexpected encrypt view: %+v", encView)
	}

	code, body = doAs(t, app, http.MethodPost, "/v1/security/pgp/decrypt", "hanzo", botHdr, pgpDecryptReq{
		Ciphertext: encView.Ciphertext,
	})
	if code != http.StatusOK {
		t.Fatalf("decrypt want 200, got %d (%s)", code, body)
	}
	var decView pgpDecryptView
	if err := json.Unmarshal(body, &decView); err != nil {
		t.Fatalf("decrypt json: %v", err)
	}
	if decView.Plaintext != report || !decView.Signed || !decView.Verified || decView.SignerFingerprint != wantFP {
		t.Fatalf("unexpected decrypt view: %+v", decView)
	}

	// 3. Encrypt outbound reply to an external researcher's public key.
	code, body = doAs(t, app, http.MethodPost, "/v1/security/pgp/encrypt", "hanzo", botHdr, pgpEncryptReq{
		Plaintext:          "Thanks for the report — patch deployed in v1.801.619.",
		RecipientPublicKey: researcherPub,
		Sign:               true,
	})
	if code != http.StatusOK {
		t.Fatalf("encrypt outbound want 200, got %d (%s)", code, body)
	}

	// 4. Clearsign as org admin -> verify (valid + tampered invalid).
	advisory := "Hanzo Security Advisory 2026-001\nPatched in v1.801.619."
	code, body = doAs(t, app, http.MethodPost, "/v1/security/pgp/sign", "hanzo", adminHdr, pgpSignReq{
		Message: advisory,
	})
	if code != http.StatusOK {
		t.Fatalf("clearsign want 200, got %d (%s)", code, body)
	}
	var signView pgpSignView
	if err := json.Unmarshal(body, &signView); err != nil {
		t.Fatalf("sign json: %v", err)
	}
	if !strings.Contains(signView.SignedMessage, "BEGIN PGP SIGNED MESSAGE") {
		t.Fatalf("expected clearsigned block, got: %s", signView.SignedMessage)
	}

	code, body = doAs(t, app, http.MethodPost, "/v1/security/pgp/verify", "hanzo", nil, pgpVerifyReq{
		Message: signView.SignedMessage,
	})
	if code != http.StatusOK {
		t.Fatalf("verify clearsign want 200, got %d (%s)", code, body)
	}
	var verView pgpVerifyView
	_ = json.Unmarshal(body, &verView)
	if !verView.Valid || verView.SignerFingerprint != wantFP {
		t.Fatalf("expected valid clearsign verification, got %+v", verView)
	}

	tampered := strings.Replace(signView.SignedMessage, "v1.801.619", "v0.0.0", 1)
	code, body = doAs(t, app, http.MethodPost, "/v1/security/pgp/verify", "hanzo", nil, pgpVerifyReq{
		Message: tampered,
	})
	if code != http.StatusOK {
		t.Fatalf("verify tampered want 200, got %d (%s)", code, body)
	}
	_ = json.Unmarshal(body, &verView)
	if verView.Valid {
		t.Fatal("tampered clearsigned message MUST NOT verify as valid")
	}

	// 5. Detached sign -> verify.
	code, body = doAs(t, app, http.MethodPost, "/v1/security/pgp/sign", "hanzo", botHdr, pgpSignReq{
		Message:  advisory,
		Detached: true,
	})
	if code != http.StatusOK {
		t.Fatalf("detach sign want 200, got %d (%s)", code, body)
	}
	_ = json.Unmarshal(body, &signView)
	if !signView.Detached || !strings.Contains(signView.SignedMessage, "BEGIN PGP SIGNATURE") {
		t.Fatalf("expected detached sig, got %+v", signView)
	}
	code, body = doAs(t, app, http.MethodPost, "/v1/security/pgp/verify", "hanzo", nil, pgpVerifyReq{
		Message:   advisory,
		Signature: signView.SignedMessage,
	})
	if code != http.StatusOK {
		t.Fatalf("verify detached want 200, got %d (%s)", code, body)
	}
	_ = json.Unmarshal(body, &verView)
	if !verView.Valid || verView.SignerFingerprint != wantFP {
		t.Fatalf("expected valid detached verification, got %+v", verView)
	}
}

// TestRedPGPAdversarialBoundaries pins every access-control, tenant-isolation,
// and secret-redaction invariant on /v1/security/pgp/*.
func TestRedPGPAdversarialBoundaries(t *testing.T) {
	kms := newMemKMS()
	const pass = "red-team-passphrase-do-not-leak-9f8e"
	priv, _, _ := generateTestPGPKey(t, "Hanzo AI Security", "security@hanzo.ai", pass)
	_ = kms.PutSecret(context.Background(), pgpSecretRef("hanzo", pgpPrivateKeySecret), []byte(priv))
	_ = kms.PutSecret(context.Background(), pgpSecretRef("hanzo", pgpPassphraseSecret), []byte(pass))

	app := mountAppWithKMS(t, kms)

	// R1: Unauthenticated callers get 401 on every PGP route.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/security/pgp/public-key", nil},
		{http.MethodPost, "/v1/security/pgp/decrypt", pgpDecryptReq{Ciphertext: "x"}},
		{http.MethodPost, "/v1/security/pgp/sign", pgpSignReq{Message: "x"}},
		{http.MethodPost, "/v1/security/pgp/encrypt", pgpEncryptReq{Plaintext: "x"}},
		{http.MethodPost, "/v1/security/pgp/verify", pgpVerifyReq{Message: "x"}},
	} {
		code, _ := doAs(t, app, tc.method, tc.path, "", nil, tc.body)
		if code != http.StatusUnauthorized {
			t.Errorf("unauth %s %s: want 401, got %d", tc.method, tc.path, code)
		}
	}

	// R2: Ordinary non-admin org member MUST get 403 on decrypt, sign, and encrypt+sign.
	for _, tc := range []struct {
		path string
		body any
	}{
		{"/v1/security/pgp/decrypt", pgpDecryptReq{Ciphertext: "-----BEGIN PGP MESSAGE-----\nfoo\n-----END PGP MESSAGE-----"}},
		{"/v1/security/pgp/sign", pgpSignReq{Message: "hello"}},
		{"/v1/security/pgp/encrypt", pgpEncryptReq{Plaintext: "hello", Sign: true}},
	} {
		code, body := doAs(t, app, http.MethodPost, tc.path, "hanzo", nil, tc.body)
		if code != http.StatusForbidden {
			t.Errorf("non-admin member %s: want 403, got %d (%s)", tc.path, code, body)
		}
	}

	// R3: Cross-tenant isolation — another org's admin or app cannot touch hanzo's key.
	otherAdmin := map[string]string{"X-User-IsOrgAdmin": "true"}
	code, body := doAs(t, app, http.MethodPost, "/v1/security/pgp/sign", "evil-org", otherAdmin, pgpSignReq{Message: "forged"})
	if code != http.StatusServiceUnavailable {
		t.Errorf("cross-org sign: want 503 (unconfigured for evil-org), got %d (%s)", code, body)
	}
	if bytes.Contains(body, []byte("PRIVATE KEY")) || bytes.Contains(body, []byte(pass)) {
		t.Fatalf("cross-org error leaked secret material: %s", body)
	}

	// R4: Wrong passphrase in KMS must fail closed (503) and NEVER echo passphrase or private key.
	_ = kms.PutSecret(context.Background(), pgpSecretRef("hanzo", pgpPassphraseSecret), []byte("wrong-passphrase-secret-12345"))
	code, body = doAs(t, app, http.MethodPost, "/v1/security/pgp/sign", "hanzo", otherAdmin, pgpSignReq{Message: "test"})
	if code != http.StatusServiceUnavailable {
		t.Errorf("wrong passphrase: want 503, got %d (%s)", code, body)
	}
	if bytes.Contains(body, []byte("wrong-passphrase-secret-12345")) || bytes.Contains(body, []byte("PRIVATE KEY")) {
		t.Fatalf("error leaked passphrase/key: %s", body)
	}

	// R5: Oversized input (>2 MiB) rejected 400 before touching KMS.
	huge := strings.Repeat("A", maxPGPBytes+1)
	code, _ = doAs(t, app, http.MethodPost, "/v1/security/pgp/sign", "hanzo", otherAdmin, pgpSignReq{Message: huge})
	if code != http.StatusBadRequest {
		t.Errorf("oversized sign: want 400, got %d", code)
	}
}
