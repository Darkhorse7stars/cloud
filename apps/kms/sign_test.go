// Copyright © 2026 Hanzo AI. MIT License.

package kms_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/blake2b"

	"hanzo.ai/cloud/apps/kms"
	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/kms/signer"
	"zap-proto.io/zip"
	"zap-proto.io/zip/middleware"
	luxlog "lux.network/log"
)

const signingGrants = `
grants:
- holder: ci-release-bot
  org: hanzo
  why: short-lived CI release workload signs desktop/cloud artifacts without ever receiving raw private keys
  sign:
  - {path: /signing-keys, env: signing, keys: [desktop-updater, release-ed25519, cosign-p256, cosign-p384, pq-mldsa65]}
- holder: greedy-reader
  org: hanzo
  why: even a wildcard secret reader must NEVER be able to export non-exportable signing keys
  read:
  - {path: /signing-keys, env: signing, keys: ["*"]}
  - {path: /, env: prod, keys: [APP_SECRET]}
  write:
  - {path: /signing-keys, env: signing, keys: ["*"]}
  - {path: /, env: prod, keys: [APP_SECRET]}
- holder: other-ci
  org: acme
  sign:
  - {path: /signing-keys, env: signing, keys: ["*"]}
`

func newSigningApp(t *testing.T) (*zip.App, *kms.Client, *audit.Recorder) {
	t.Helper()
	kms.UseGrants(t, signingGrants)
	cfg := baseCfg(t, masterKeyB64(t))
	deps := cloud.BuildDeps(cfg)
	chain, err := audit.Open(t.TempDir(), "kms", nil)
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	deps.Audit = chain
	app := zip.New(zip.Config{Logger: luxlog.Default()})
	app.Use(middleware.Recover())
	app.Use(middleware.RequestID())
	app.Use(kms.HeaderBoundary)
	if err := cloud.UseAll(app, mountSpecs(), cfg, deps); err != nil {
		t.Fatalf("UseAll: %v", err)
	}
	kc, ok := deps.KMS.(*kms.Client)
	if !ok {
		t.Fatalf("deps.KMS is %T, want *kms.Client", deps.KMS)
	}
	return app, kc, chain
}

func doSignedReq(t *testing.T, app *zip.App, method, path, org, holder string, super bool, body any) (int, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
	}
	if holder != "" {
		req.Header.Set("X-User-Id", holder)
	}
	if super {
		req.Header.Set("X-User-IsAdmin", "true")
	}
	resp, err := app.Fiber().Test(req)
	if err != nil {
		t.Fatalf("app.Test %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return resp.StatusCode, out.Bytes()
}

func sha256HexBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func sha384HexBytes(b []byte) string {
	s := sha512.Sum384(b)
	return hex.EncodeToString(s[:])
}

func blake2bHexBytes(b []byte) string {
	s := blake2b.Sum512(b)
	return hex.EncodeToString(s[:])
}

func TestRemoteSigningEndToEndAllAlgorithms(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, kc, chain := newSigningApp(t)
		ctx := context.Background()

		specs := []signer.KeySpec{
			{
				KeyID:     "desktop-updater",
				Algorithm: signer.AlgEd25519Minisign,
				Policy: signer.KeyPolicy{
					AllowedRepos: []string{"hanzoai/desktop"},
				},
			},
			{
				KeyID:     "release-ed25519",
				Algorithm: signer.AlgEd25519,
				Policy: signer.KeyPolicy{
					AllowedRepos:    []string{"hanzoai/cloud"},
					RequireApproval: true,
				},
			},
			{
				KeyID:     "cosign-p256",
				Algorithm: signer.AlgECDSAP256,
			},
			{
				KeyID:     "cosign-p384",
				Algorithm: signer.AlgECDSAP384,
			},
			{
				KeyID:     "pq-mldsa65",
				Algorithm: signer.AlgMLDSA65,
			},
		}
		for _, spec := range specs {
			info, err := kc.CreateSigningKey(ctx, "hanzo", spec)
			if err != nil {
				t.Fatalf("CreateSigningKey(%s): %v", spec.KeyID, err)
			}
			if !info.NonExportable {
				t.Fatalf("key %s must be NonExportable", spec.KeyID)
			}
		}

		// 1. Tauri updater minisign end-to-end: CI submits SHA-256 + BLAKE2b-512
		// digests only, KMS signs remotely, Desktop verifies raw bundle offline.
		bundle := bytes.Repeat([]byte("hanzo-desktop-v3.0.0-universal.app.tar.gz"), 256)
		commitSHA := "0123456789abcdef0123456789abcdef01234567"
		provDigest := sha256HexBytes([]byte("slsa-provenance-desktop-v3.0.0"))

		status, pubBody := doSignedReq(t, app, http.MethodGet, "/v1/kms/keys/desktop-updater/public", "hanzo", "ci-release-bot", false, nil)
		if status != http.StatusOK {
			t.Fatalf("GET public key status=%d body=%s", status, pubBody)
		}
		var pubResp map[string]any
		if err := json.Unmarshal(pubBody, &pubResp); err != nil {
			t.Fatalf("unmarshal public key: %v", err)
		}
		if pubResp["algorithm"] != "ed25519-minisign" || pubResp["non_exportable"] != true {
			t.Fatalf("unexpected public key payload: %+v", pubResp)
		}
		if _, leaked := pubResp["private_key"]; leaked {
			t.Fatalf("public key response must never contain private_key")
		}

		signPayload := map[string]any{
			"key_ref":            "desktop-updater",
			"artifact_sha256":    sha256HexBytes(bundle),
			"artifact_blake2b512": blake2bHexBytes(bundle),
			"repo_id":            "hanzoai/desktop",
			"commit_sha":         commitSHA,
			"provenance_digest":  provDigest,
			"release_version":    "v3.0.0",
		}
		status, signBody := doSignedReq(t, app, http.MethodPost, "/v1/kms/sign", "hanzo", "ci-release-bot", false, signPayload)
		if status != http.StatusOK {
			t.Fatalf("POST /v1/kms/sign status=%d body=%s", status, signBody)
		}
		var receipt map[string]any
		if err := json.Unmarshal(signBody, &receipt); err != nil {
			t.Fatalf("unmarshal receipt: %v", err)
		}
		sigStr, _ := receipt["signature"].(string)
		pubStr, _ := receipt["public_key"].(string)
		auditID, _ := receipt["audit_id"].(string)
		if sigStr == "" || pubStr == "" || auditID == "" {
			t.Fatalf("incomplete SignReceipt: %+v", receipt)
		}

		// Offline Tauri verifier checks raw bundle bytes against returned public key.
		if _, ok, err := signer.VerifyMinisignSignature(pubStr, sigStr, bundle, nil, nil); err != nil || !ok {
			t.Fatalf("offline Tauri minisign verify failed: ok=%v err=%v", ok, err)
		}

		// POST /v1/kms/verify also succeeds with zero private key access.
		status, verifyBody := doSignedReq(t, app, http.MethodPost, "/v1/kms/verify", "hanzo", "ci-release-bot", false, map[string]any{
			"key_ref":            "desktop-updater",
			"signature":          sigStr,
			"artifact_sha256":    sha256HexBytes(bundle),
			"artifact_blake2b512": blake2bHexBytes(bundle),
		})
		if status != http.StatusOK {
			t.Fatalf("POST /v1/kms/verify status=%d body=%s", status, verifyBody)
		}
		var vOut map[string]any
		_ = json.Unmarshal(verifyBody, &vOut)
		if vOut["valid"] != true {
			t.Fatalf("expected verify valid=true, got %s", verifyBody)
		}

		// 2. Ed25519 (with RequireApproval), ECDSA P-256, ECDSA P-384, ML-DSA-65 roundtrips.
		artifact := []byte("hanzo-cloud-release-oci-digest")
		for _, tc := range []struct {
			keyRef     string
			repo       string
			mode       string
			approvalID string
			sha384     string
		}{
			{"release-ed25519", "hanzoai/cloud", "envelope", "appr-42", ""},
			{"cosign-p256", "hanzoai/cloud", "digest", "", ""},
			{"cosign-p384", "hanzoai/cloud", "digest", "", sha384HexBytes(artifact)},
			{"pq-mldsa65", "hanzoai/cloud", "envelope", "", ""},
		} {
			body := map[string]any{
				"key_ref":           tc.keyRef,
				"mode":              tc.mode,
				"artifact_sha256":   sha256HexBytes(artifact),
				"artifact_sha384":   tc.sha384,
				"repo_id":           tc.repo,
				"commit_sha":        commitSHA,
				"provenance_digest": provDigest,
				"release_version":   "v1.2.3",
				"approval_id":       tc.approvalID,
			}
			st, sb := doSignedReq(t, app, http.MethodPost, "/v1/kms/sign", "hanzo", "ci-release-bot", false, body)
			if st != http.StatusOK {
				t.Fatalf("POST /v1/kms/sign(%s) status=%d body=%s", tc.keyRef, st, sb)
			}
			var r map[string]any
			_ = json.Unmarshal(sb, &r)

			vReq := map[string]any{
				"key_ref":           tc.keyRef,
				"signature":         r["signature"],
				"mode":              tc.mode,
				"artifact_sha256":   sha256HexBytes(artifact),
				"artifact_sha384":   tc.sha384,
				"repo_id":           tc.repo,
				"commit_sha":        commitSHA,
				"provenance_digest": provDigest,
				"release_version":   "v1.2.3",
				"approval_id":       tc.approvalID,
				"caller_sub":        "ci-release-bot",
			}
			vst, vb := doSignedReq(t, app, http.MethodPost, "/v1/kms/verify", "hanzo", "ci-release-bot", false, vReq)
			if vst != http.StatusOK {
				t.Fatalf("POST /v1/kms/verify(%s) status=%d body=%s", tc.keyRef, vst, vb)
			}
			var vo map[string]any
			_ = json.Unmarshal(vb, &vo)
			if vo["valid"] != true {
				t.Fatalf("verify(%s) expected valid=true, got %s", tc.keyRef, vb)
			}
		}

		// Audit trail must have recorded every signing operation.
		rows, _, err := chain.Query(ctx, audit.Filter{Org: "hanzo", Limit: 50})
		if err != nil {
			t.Fatalf("audit.Query: %v", err)
		}
		signAudits := 0
		for _, row := range rows {
			if row.Action == "kms.sign" {
				signAudits++
			}
		}
		if signAudits < 5 {
			t.Fatalf("expected at least 5 kms.sign audit entries, got %d", signAudits)
		}
	})
}

func TestNonExportableSecretReadRejectedAndSecretsBackwardsCompat(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, kc, _ := newSigningApp(t)
		ctx := context.Background()

		if _, err := kc.CreateSigningKey(ctx, "hanzo", signer.KeySpec{
			KeyID:     "desktop-updater",
			Algorithm: signer.AlgEd25519Minisign,
		}); err != nil {
			t.Fatalf("CreateSigningKey: %v", err)
		}

		// 1. Secret read of a non-exportable signing key MUST return 403 Forbidden
		// with explicit message — even for SuperAdmin AND even for a wildcard grant!
		for _, caller := range []struct {
			name  string
			id    string
			super bool
		}{
			{"wildcard-grant-reader", "greedy-reader", false},
			{"superadmin", "root-admin", true},
		} {
			st, body := doSignedReq(t, app, http.MethodGet, "/v1/kms/secrets/signing-keys/desktop-updater?env=signing", "hanzo", caller.id, caller.super, nil)
			if st != http.StatusForbidden {
				t.Fatalf("[%s] expected 403 on non-exportable key read, got %d: %s", caller.name, st, body)
			}
			if !strings.Contains(string(body), "key is non-exportable; use POST /v1/kms/sign") {
				t.Fatalf("[%s] expected non-exportable message, got: %s", caller.name, body)
			}

			// Put & Delete over /v1/kms/secrets/signing-keys must ALSO be rejected with 403.
			pst, pbody := doSignedReq(t, app, http.MethodPost, "/v1/kms/secrets", "hanzo", caller.id, caller.super, map[string]any{
				"path":  "/signing-keys",
				"name":  "desktop-updater",
				"env":   "signing",
				"value": "tampered-key",
			})
			if pst != http.StatusForbidden {
				t.Fatalf("[%s] expected 403 on non-exportable key put, got %d: %s", caller.name, pst, pbody)
			}

			dst, dbody := doSignedReq(t, app, http.MethodDelete, "/v1/kms/secrets/signing-keys/desktop-updater?env=signing", "hanzo", caller.id, caller.super, nil)
			if dst != http.StatusForbidden {
				t.Fatalf("[%s] expected 403 on non-exportable key delete, got %d: %s", caller.name, dst, dbody)
			}
		}

		// 2. Direct in-process Client.Get / Client.GetSecret ALSO refuses export.
		if _, err := kc.Get(kms.OrgPath("hanzo", "signing-keys"), "desktop-updater", "signing"); !errors.Is(err, kms.ErrKeyNonExportable) {
			t.Fatalf("Client.Get expected ErrKeyNonExportable, got %v", err)
		}
		if _, err := kc.GetSecret(ctx, "orgs/hanzo/signing-keys/desktop-updater@signing"); !errors.Is(err, kms.ErrKeyNonExportable) {
			t.Fatalf("Client.GetSecret expected ErrKeyNonExportable, got %v", err)
		}

		// 3. Regular /v1/kms/secrets routes remain 100% backwards-compatible.
		st, body := doSignedReq(t, app, http.MethodPost, "/v1/kms/secrets", "hanzo", "greedy-reader", false, map[string]any{
			"path":  "/",
			"name":  "APP_SECRET",
			"env":   "prod",
			"value": "regular-secret-value",
		})
		if st != http.StatusOK {
			t.Fatalf("regular POST /v1/kms/secrets failed: %d %s", st, body)
		}
		st, body = doSignedReq(t, app, http.MethodGet, "/v1/kms/secrets/APP_SECRET?env=prod", "hanzo", "greedy-reader", false, nil)
		if st != http.StatusOK || !strings.Contains(string(body), "regular-secret-value") {
			t.Fatalf("regular GET /v1/kms/secrets failed: %d %s", st, body)
		}
	})
}

func TestRemoteSigningPolicyAuthAndIsolationRejections(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app, kc, _ := newSigningApp(t)
		ctx := context.Background()

		if _, err := kc.CreateSigningKey(ctx, "hanzo", signer.KeySpec{
			KeyID:     "release-ed25519",
			Algorithm: signer.AlgEd25519,
			Policy: signer.KeyPolicy{
				AllowedRepos:    []string{"hanzoai/cloud"},
				RequireApproval: true,
			},
		}); err != nil {
			t.Fatalf("CreateSigningKey: %v", err)
		}

		validBody := map[string]any{
			"key_ref":           "release-ed25519",
			"artifact_sha256":   sha256HexBytes([]byte("bin")),
			"repo_id":           "hanzoai/cloud",
			"commit_sha":        "0123456789abcdef0123456789abcdef01234567",
			"provenance_digest": sha256HexBytes([]byte("prov")),
			"approval_id":       "appr-1",
		}

		// Ungranted org member gets 403.
		if st, _ := doSignedReq(t, app, http.MethodPost, "/v1/kms/sign", "hanzo", "random-member", false, validBody); st != http.StatusForbidden {
			t.Fatalf("ungranted member got %d, want 403", st)
		}

		// Spoofed caller_sub mismatching authenticated holder gets 403.
		spoofed := map[string]any{
			"key_ref":           "release-ed25519",
			"artifact_sha256":   sha256HexBytes([]byte("bin")),
			"repo_id":           "hanzoai/cloud",
			"commit_sha":        "0123456789abcdef0123456789abcdef01234567",
			"provenance_digest": sha256HexBytes([]byte("prov")),
			"approval_id":       "appr-1",
			"caller_sub":        "different-bot",
		}
		if st, _ := doSignedReq(t, app, http.MethodPost, "/v1/kms/sign", "hanzo", "ci-release-bot", false, spoofed); st != http.StatusForbidden {
			t.Fatalf("spoofed caller_sub got %d, want 403", st)
		}

		// Mutable commit_sha gets 400.
		badCommit := map[string]any{
			"key_ref":           "release-ed25519",
			"artifact_sha256":   sha256HexBytes([]byte("bin")),
			"repo_id":           "hanzoai/cloud",
			"commit_sha":        "main",
			"provenance_digest": sha256HexBytes([]byte("prov")),
			"approval_id":       "appr-1",
		}
		if st, _ := doSignedReq(t, app, http.MethodPost, "/v1/kms/sign", "hanzo", "ci-release-bot", false, badCommit); st != http.StatusBadRequest {
			t.Fatalf("mutable commit_sha got %d, want 400", st)
		}

		// Missing approval_id gets 403.
		noApproval := map[string]any{
			"key_ref":           "release-ed25519",
			"artifact_sha256":   sha256HexBytes([]byte("bin")),
			"repo_id":           "hanzoai/cloud",
			"commit_sha":        "0123456789abcdef0123456789abcdef01234567",
			"provenance_digest": sha256HexBytes([]byte("prov")),
		}
		if st, _ := doSignedReq(t, app, http.MethodPost, "/v1/kms/sign", "hanzo", "ci-release-bot", false, noApproval); st != http.StatusForbidden {
			t.Fatalf("missing approval_id got %d, want 403", st)
		}

		// Unauthorized repo_id gets 403.
		badRepo := map[string]any{
			"key_ref":           "release-ed25519",
			"artifact_sha256":   sha256HexBytes([]byte("bin")),
			"repo_id":           "attacker/fork",
			"commit_sha":        "0123456789abcdef0123456789abcdef01234567",
			"provenance_digest": sha256HexBytes([]byte("prov")),
			"approval_id":       "appr-1",
		}
		if st, _ := doSignedReq(t, app, http.MethodPost, "/v1/kms/sign", "hanzo", "ci-release-bot", false, badRepo); st != http.StatusForbidden {
			t.Fatalf("unauthorized repo_id got %d, want 403", st)
		}

		// Cross-org isolation: org "acme" cannot sign with or fetch public key of org "hanzo".
		if st, _ := doSignedReq(t, app, http.MethodPost, "/v1/kms/sign", "acme", "other-ci", false, validBody); st != http.StatusNotFound {
			t.Fatalf("cross-org sign got %d, want 404", st)
		}
		if st, _ := doSignedReq(t, app, http.MethodGet, "/v1/kms/keys/release-ed25519/public", "acme", "other-ci", false, nil); st != http.StatusNotFound {
			t.Fatalf("cross-org public key got %d, want 404", st)
		}

		// Concurrent HTTP -race signing.
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, body := doSignedReq(t, app, http.MethodPost, "/v1/kms/sign", "hanzo", "ci-release-bot", false, validBody)
				if st != http.StatusOK {
					t.Errorf("concurrent sign failed: %d %s", st, body)
				}
			}()
		}
		wg.Wait()
	})
}
