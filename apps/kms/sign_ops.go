// Copyright © 2026 Hanzo AI. MIT License.

package kms

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/kms/signer"
	"zap-proto.io/zip"
)

// kmsSignIn is an attestation-bound remote signing request sent to
// POST /v1/kms/sign. Arbitrary raw payloads are rejected structurally: callers
// MUST supply immutable artifact and provenance digests.
type kmsSignIn struct {
	// Algorithm optionally pins the expected signing algorithm (ed25519,
	// ed25519-minisign, ecdsa-p256, ecdsa-p384, ml-dsa-65). When omitted, the
	// key's registered algorithm is used; when set, a mismatch is refused.
	Algorithm string `json:"algorithm,omitempty" url:"-"`
	// ApprovalID identifies the release approval record when the target key's
	// policy requires human or quorum approval.
	ApprovalID string `json:"approval_id,omitempty" url:"-"`
	// ArtifactBLAKE2b512 is the optional 128-hex (64-byte) BLAKE2b-512 digest
	// of the release artifact, used for Tauri updater prehashed ("ED") minisign
	// signatures so desktop clients verify the release bundle directly.
	ArtifactBLAKE2b512 string `json:"artifact_blake2b512,omitempty" url:"-"`
	// ArtifactSHA256 is the required 64-hex (32-byte) SHA-256 digest of the
	// artifact being signed.
	ArtifactSHA256 string `json:"artifact_sha256" url:"-"`
	// ArtifactSHA384 is the optional 96-hex (48-byte) SHA-384 digest of the
	// artifact, used for Cosign-compatible ECDSA P-384 digest signing.
	ArtifactSHA384 string `json:"artifact_sha384,omitempty" url:"-"`
	// CallerSub optionally echoes the authenticated workload subject; when
	// supplied it must match the holder minted from the verified IAM token.
	CallerSub string `json:"caller_sub,omitempty" url:"-"`
	// CommitSHA is the required immutable 40-hex (SHA-1) or 64-hex (SHA-256)
	// Git commit SHA. Mutable refs such as branch names or tags are refused.
	CommitSHA string `json:"commit_sha" url:"-"`
	// KeyRef names the non-exportable signing key within the caller's org.
	KeyRef string `json:"key_ref" url:"-"`
	// Mode selects "envelope" (domain-separated canonical attestation envelope,
	// default) or "digest" (Cosign / Tauri minisign digest signing).
	Mode string `json:"mode,omitempty" url:"-"`
	// ProvenanceDigest is the required 64-hex (32-byte) SHA-256 digest of the
	// build provenance statement binding this artifact.
	ProvenanceDigest string `json:"provenance_digest" url:"-"`
	// ReleaseVersion is the optional semantic release version bound into the
	// signature envelope or minisign trusted comment.
	ReleaseVersion string `json:"release_version,omitempty" url:"-"`
	// RepoID is the required repository identifier (for example "hanzoai/desktop")
	// validated against the key's allowed repository policy.
	RepoID string `json:"repo_id" url:"-"`
	// WorkflowRef is the optional CI workflow reference validated against the
	// key's allowed workflow policy.
	WorkflowRef string `json:"workflow_ref,omitempty" url:"-"`
	// WorkflowSHA is the optional immutable 40-hex or 64-hex commit SHA pinning
	// the workflow definition. Required when the key restricts allowed workflows.
	WorkflowSHA string `json:"workflow_sha,omitempty" url:"-"`
}

// kmsSignReceipt is the immutable receipt returned by POST /v1/kms/sign. It
// carries the signature, public verification metadata, bound digests, and
// audit identifier, and NEVER carries private key material.
type kmsSignReceipt struct {
	// Algorithm is the signing algorithm used to produce Signature.
	Algorithm string `json:"algorithm"`
	// ApprovalID is the approval record bound into the signature, when present.
	ApprovalID string `json:"approval_id,omitempty"`
	// ArtifactSHA256 is the normalized 64-hex SHA-256 digest that was signed.
	ArtifactSHA256 string `json:"artifact_sha256"`
	// AuditID is the unique random identifier correlating this receipt with the
	// tamper-evident KMS audit trail.
	AuditID string `json:"audit_id"`
	// CallerSub is the authenticated workload identity recorded for this sign.
	CallerSub string `json:"caller_sub"`
	// CommitSHA is the normalized immutable commit SHA bound into the signature.
	CommitSHA string `json:"commit_sha"`
	// KeyID is the non-exportable signing key identifier.
	KeyID string `json:"key_id"`
	// KeyVersion is the version of the signing key that produced Signature.
	KeyVersion uint32 `json:"key_version"`
	// MinisignPublicKey is the 2-line minisign public key text for
	// ed25519-minisign keys.
	MinisignPublicKey string `json:"minisign_public_key,omitempty"`
	// Mode is the signing mode ("envelope" or "digest") used.
	Mode string `json:"mode"`
	// ProvenanceDigest is the normalized 64-hex provenance digest bound into
	// the signature.
	ProvenanceDigest string `json:"provenance_digest"`
	// PublicKey is the public verification key (PEM SPKI for ECDSA, Tauri
	// base64-wrapped minisign pubkey for ed25519-minisign, or base64 raw bytes).
	PublicKey string `json:"public_key"`
	// ReleaseVersion is the release version bound into the signature, if any.
	ReleaseVersion string `json:"release_version,omitempty"`
	// RepoID is the repository identifier bound into the signature.
	RepoID string `json:"repo_id"`
	// Signature is the base64-encoded signature (Tauri `.sig` base64 for
	// ed25519-minisign, ASN.1 DER for ECDSA, or raw bytes for Ed25519/ML-DSA-65).
	Signature string `json:"signature"`
	// SignedAt is the UTC RFC 3339 timestamp when the signature was produced.
	SignedAt time.Time `json:"signed_at"`
	// TrustedComment is the signed minisign trusted comment for ed25519-minisign
	// signatures.
	TrustedComment string `json:"trusted_comment,omitempty"`
}

// kmsPublicKeyIn identifies the non-exportable signing key whose public half
// is requested via GET /v1/kms/keys/{keyRef}/public.
type kmsPublicKeyIn struct {
	// KeyRef is the non-exportable signing key identifier in the caller's org.
	KeyRef string `json:"key_ref" url:"keyRef"`
}

// kmsPublicKey is the public metadata returned by
// GET /v1/kms/keys/{keyRef}/public. It NEVER contains private key material.
type kmsPublicKey struct {
	// Algorithm is the signing algorithm bound to this key.
	Algorithm string `json:"algorithm"`
	// CreatedAt is the UTC timestamp when this non-exportable key was minted.
	CreatedAt time.Time `json:"created_at"`
	// Disabled reports whether the key has been disabled from signing.
	Disabled bool `json:"disabled,omitempty"`
	// Fingerprint is the lowercase hex SHA-256 digest of the canonical public key.
	Fingerprint string `json:"fingerprint,omitempty"`
	// KeyID is the non-exportable signing key identifier.
	KeyID string `json:"key_id"`
	// KeyVersion is the active version number of this key.
	KeyVersion uint32 `json:"key_version"`
	// MinisignKeyID is the 16-hex minisign key identifier for ed25519-minisign
	// keys.
	MinisignKeyID string `json:"minisign_key_id,omitempty"`
	// MinisignPublicKey is the 2-line minisign public key text for
	// ed25519-minisign keys.
	MinisignPublicKey string `json:"minisign_public_key,omitempty"`
	// NonExportable is always true: private key material never leaves KMS.
	NonExportable bool `json:"non_exportable"`
	// PublicKey is the public verification key material.
	PublicKey string `json:"public_key"`
}

// kmsImportKeyIn is the SuperAdmin-only write-only key custody migration
// request sent to POST /v1/kms/keys/import. Every field carries `url:"-"` so
// private key material and passphrases can never be supplied via query strings.
type kmsImportKeyIn struct {
	// Algorithm names the signing scheme for the imported key (ed25519,
	// ed25519-minisign, tauri-minisign, ecdsa-p256, ecdsa-p384, ml-dsa-65).
	Algorithm string `json:"algorithm" url:"-"`
	// AllowedCallers restricts signing to these authenticated caller subjects
	// when non-empty.
	AllowedCallers []string `json:"allowed_callers,omitempty" url:"-"`
	// AllowedModes restricts signing to listed SignModes ("envelope", "digest")
	// when non-empty.
	AllowedModes []string `json:"allowed_modes,omitempty" url:"-"`
	// AllowedRepos restricts signing to these repository IDs when non-empty.
	AllowedRepos []string `json:"allowed_repos,omitempty" url:"-"`
	// AllowedWorkflows restricts signing to these CI workflow references when
	// non-empty (requires immutable workflow_sha on sign requests).
	AllowedWorkflows []string `json:"allowed_workflows,omitempty" url:"-"`
	// KeyID is the path-safe non-exportable signing key identifier within the
	// caller's org (stored under `signing-keys/<key_id>`).
	KeyID string `json:"key_id" url:"-"`
	// MinisignKeyID optionally pins the 16-hex minisign key ID when importing a
	// raw Ed25519 seed as ed25519-minisign. Ignored when importing a minisign
	// secret key file, whose authenticated key ID is preserved verbatim.
	MinisignKeyID string `json:"minisign_key_id,omitempty" url:"-"`
	// Passphrase optionally decrypts an encrypted minisign private key in-memory
	// before immediately re-sealing into KMS AES-256-GCM custody. Zeroized on
	// return and never stored or echoed.
	Passphrase string `json:"passphrase,omitempty" url:"-"`
	// PrivateKey carries the private signing key material to seal into
	// non-exportable custody (raw/base64/hex seed, encrypted or unencrypted
	// minisign/Tauri secret key, PKCS#8/SEC1 PEM/DER, or ML-DSA-65 private key).
	// Zeroized immediately after sealing and never returned or logged.
	PrivateKey string `json:"private_key" url:"-"`
	// RequireApproval requires a non-empty approval_id on every sign request.
	RequireApproval bool `json:"require_approval,omitempty" url:"-"`
	// Rotate permits replacing an existing key of the same algorithm by
	// incrementing key_version (v -> v+1). When false, existing key_ids are
	// refused with HTTP 409 Conflict.
	Rotate bool `json:"rotate,omitempty" url:"-"`
}

// kmsKeyMetadata is the public-only receipt returned by
// POST /v1/kms/keys/import. It NEVER contains private key bytes.
type kmsKeyMetadata struct {
	// Algorithm is the normalized signing algorithm bound to this key.
	Algorithm string `json:"algorithm"`
	// AllowedCallers lists caller subjects permitted to sign with this key.
	AllowedCallers []string `json:"allowed_callers,omitempty"`
	// AllowedModes lists signing modes permitted for this key.
	AllowedModes []string `json:"allowed_modes,omitempty"`
	// AllowedRepos lists repository IDs permitted to sign with this key.
	AllowedRepos []string `json:"allowed_repos,omitempty"`
	// AllowedWorkflows lists CI workflow references permitted to sign with this key.
	AllowedWorkflows []string `json:"allowed_workflows,omitempty"`
	// CreatedAt is the UTC timestamp when this key version was sealed.
	CreatedAt time.Time `json:"created_at"`
	// Disabled reports whether the key is disabled from signing.
	Disabled bool `json:"disabled,omitempty"`
	// Fingerprint is the lowercase hex SHA-256 digest of the canonical public key.
	Fingerprint string `json:"fingerprint"`
	// KeyID is the non-exportable signing key identifier.
	KeyID string `json:"key_id"`
	// KeyVersion is the active version number of this key.
	KeyVersion uint32 `json:"key_version"`
	// MinisignKeyID is the 16-hex minisign key identifier for ed25519-minisign keys.
	MinisignKeyID string `json:"minisign_key_id,omitempty"`
	// MinisignPublicKey is the 2-line minisign public key text for
	// ed25519-minisign keys.
	MinisignPublicKey string `json:"minisign_public_key,omitempty"`
	// NonExportable is always true: private key material never leaves KMS.
	NonExportable bool `json:"non_exportable"`
	// PublicKey is the public verification key material.
	PublicKey string `json:"public_key"`
	// RequireApproval reports whether sign requests require an approval_id.
	RequireApproval bool `json:"require_approval,omitempty"`
}

// kmsVerifyIn is the input to POST /v1/kms/verify. Verification touches ONLY
// public key metadata and requires zero private key access.
type kmsVerifyIn struct {
	// Algorithm optionally pins the expected signing algorithm.
	Algorithm string `json:"algorithm,omitempty" url:"-"`
	// ApprovalID is the approval record bound into an envelope signature.
	ApprovalID string `json:"approval_id,omitempty" url:"-"`
	// ArtifactBLAKE2b512 is the optional 128-hex BLAKE2b-512 digest for
	// verifying prehashed ("ED") Tauri minisign signatures.
	ArtifactBLAKE2b512 string `json:"artifact_blake2b512,omitempty" url:"-"`
	// ArtifactSHA256 is the 64-hex SHA-256 digest of the artifact to verify.
	ArtifactSHA256 string `json:"artifact_sha256" url:"-"`
	// ArtifactSHA384 is the optional 96-hex SHA-384 digest for ECDSA P-384
	// digest verification.
	ArtifactSHA384 string `json:"artifact_sha384,omitempty" url:"-"`
	// CallerSub is the caller identity bound into an envelope signature.
	CallerSub string `json:"caller_sub,omitempty" url:"-"`
	// CommitSHA is the immutable commit SHA bound into an envelope signature.
	CommitSHA string `json:"commit_sha,omitempty" url:"-"`
	// KeyRef names the signing key whose public half verifies Signature.
	KeyRef string `json:"key_ref" url:"-"`
	// KeyVersion optionally pins the key version bound into an envelope.
	KeyVersion uint32 `json:"key_version,omitempty" url:"-"`
	// Mode selects "envelope" (default) or "digest" verification.
	Mode string `json:"mode,omitempty" url:"-"`
	// ProvenanceDigest is the 64-hex provenance digest bound into an envelope.
	ProvenanceDigest string `json:"provenance_digest,omitempty" url:"-"`
	// ReleaseVersion is the release version bound into an envelope signature.
	ReleaseVersion string `json:"release_version,omitempty" url:"-"`
	// RepoID is the repository identifier bound into an envelope signature.
	RepoID string `json:"repo_id,omitempty" url:"-"`
	// Signature is the base64-encoded signature produced by POST /v1/kms/sign.
	Signature string `json:"signature" url:"-"`
	// WorkflowRef is the workflow reference bound into an envelope signature.
	WorkflowRef string `json:"workflow_ref,omitempty" url:"-"`
	// WorkflowSHA is the immutable workflow commit SHA bound into an envelope.
	WorkflowSHA string `json:"workflow_sha,omitempty" url:"-"`
}

// kmsVerifyOut reports the public-key verification outcome from
// POST /v1/kms/verify.
type kmsVerifyOut struct {
	// Algorithm is the verified key's signing algorithm.
	Algorithm string `json:"algorithm"`
	// KeyID is the verified key identifier.
	KeyID string `json:"key_id"`
	// KeyVersion is the verified key version.
	KeyVersion uint32 `json:"key_version"`
	// Reason explains why verification failed when Valid is false.
	Reason string `json:"reason,omitempty"`
	// TrustedComment is the verified minisign trusted comment when Valid is true
	// for ed25519-minisign signatures.
	TrustedComment string `json:"trusted_comment,omitempty"`
	// Valid is true when the cryptographic signature and bindings verify.
	Valid bool `json:"valid"`
}

// signArtifact signs an attestation-bound artifact digest using a non-exportable
// signing key in your org.
//
// Private signing keys never leave KMS: CI and release services submit immutable
// artifact and provenance digests (`artifact_sha256`, `repo_id`, `commit_sha`,
// `provenance_digest`) with a short-lived authenticated IAM/OIDC workload token,
// and receive an immutable SignReceipt after policy and tamper-evident audit
// enforcement pass.
//
// Admission is strictly fail-closed: the caller must be a SuperAdmin holding an
// access token, hold a declared `sign` grant for `/signing-keys/<key_ref>@signing`,
// or be explicitly listed in the key's `allowed_callers` policy. Every allowed
// and denied signing attempt is appended to the audit trail before any signature
// leaves the process.
func (o ops) signArtifact(ctx context.Context, in *kmsSignIn) (*kmsSignReceipt, error) {
	org, err := o.admit(ctx, cloud.Member)
	if err != nil {
		return nil, err
	}
	c, _ := cloud.Request(ctx)
	var p principal.Principal
	if c != nil {
		p, _ = principal.Minted(c)
	}
	if p.Holder == "" {
		return nil, zip.ErrForbidden("kms: remote signing requires an authenticated workload or user access token")
	}
	if sub := strings.TrimSpace(in.CallerSub); sub != "" && sub != p.Holder {
		return nil, zip.ErrForbidden("kms: caller_sub does not match authenticated token holder")
	}
	keyRef := strings.TrimSpace(in.KeyRef)
	if !signer.ValidKeyID(keyRef) {
		return nil, zip.ErrBadRequest("kms: key_ref is required and must be a valid key identifier")
	}

	info, err := o.s.State.kms.SigningPublicKey(ctx, org, keyRef)
	if err != nil {
		return nil, mapSignerErr(err)
	}

	pol := o.s.State.grants.policy()
	a := cloud.AuthorityIn(ctx)
	verdict := verdictDeny
	switch {
	case a.Super && p.Holder != "":
		verdict = verdictSuper
	case pol.Allow(p.Holder, org, Sign, "/"+signer.NonExportableSubtree, keyRef, signingEnv):
		verdict = verdictGrant
	case len(info.Policy.AllowedCallers) > 0 && slices.Contains(info.Policy.AllowedCallers, p.Holder):
		verdict = verdictGrant
	}

	auditRef := fmt.Sprintf("/%s/%s@%s", signer.NonExportableSubtree, keyRef, signingEnv)
	if verdict == verdictDeny {
		_ = o.record(ctx, c, p, org, Sign, auditRef, verdictDeny)
		return nil, zip.ErrForbidden(fmt.Sprintf("kms: %s is not authorized to sign with key %s in org %s", p.Holder, keyRef, org))
	}

	req := signer.SignRequest{
		KeyRef:             keyRef,
		Algorithm:          signer.Algorithm(strings.TrimSpace(in.Algorithm)),
		Mode:               signer.SignMode(strings.TrimSpace(in.Mode)),
		ArtifactSHA256:     in.ArtifactSHA256,
		ArtifactSHA384:     in.ArtifactSHA384,
		ArtifactBLAKE2b512: in.ArtifactBLAKE2b512,
		RepoID:             in.RepoID,
		CommitSHA:          in.CommitSHA,
		ProvenanceDigest:   in.ProvenanceDigest,
		ReleaseVersion:     in.ReleaseVersion,
		ApprovalID:         in.ApprovalID,
		CallerSub:          p.Holder,
		WorkflowRef:        in.WorkflowRef,
		WorkflowSHA:        in.WorkflowSHA,
	}

	var auditErr error
	receipt, err := o.s.State.kms.SignArtifact(ctx, org, req, func(hookCtx context.Context, r *signer.SignReceipt) error {
		detailRef := fmt.Sprintf("%s#audit=%s&sha256=%s&commit=%s", auditRef, r.AuditID, r.ArtifactSHA256, r.CommitSHA)
		auditErr = o.record(hookCtx, c, p, org, Sign, detailRef, verdict)
		return auditErr
	})
	if err != nil {
		if auditErr != nil {
			return nil, auditErr
		}
		if errors.Is(err, signer.ErrPolicyDenied) || errors.Is(err, signer.ErrKeyDisabled) {
			_ = o.record(ctx, c, p, org, Sign, auditRef, verdictDeny)
		}
		return nil, mapSignerErr(err)
	}

	return &kmsSignReceipt{
		Algorithm:         string(receipt.Algorithm),
		ApprovalID:        receipt.ApprovalID,
		ArtifactSHA256:    receipt.ArtifactSHA256,
		AuditID:           receipt.AuditID,
		CallerSub:         receipt.CallerSub,
		CommitSHA:         receipt.CommitSHA,
		KeyID:             receipt.KeyID,
		KeyVersion:        receipt.KeyVersion,
		MinisignPublicKey: receipt.MinisignPublicKey,
		Mode:              string(receipt.Mode),
		ProvenanceDigest:  receipt.ProvenanceDigest,
		PublicKey:         receipt.PublicKey,
		ReleaseVersion:    receipt.ReleaseVersion,
		RepoID:            receipt.RepoID,
		Signature:         receipt.Signature,
		SignedAt:          receipt.SignedAt,
		TrustedComment:    receipt.TrustedComment,
	}, nil
}

// publicKey returns the public key, algorithm, and version for a non-exportable
// signing key in your org.
//
// Zero private key material is touched or returned. Publish and verification
// pipelines fetch the public half here to verify release signatures offline.
func (o ops) publicKey(ctx context.Context, in *kmsPublicKeyIn) (*kmsPublicKey, error) {
	org, err := o.admit(ctx, cloud.Member)
	if err != nil {
		return nil, err
	}
	keyRef := strings.TrimSpace(in.KeyRef)
	if !signer.ValidKeyID(keyRef) {
		return nil, zip.ErrBadRequest("kms: keyRef is required and must be a valid key identifier")
	}
	info, err := o.s.State.kms.SigningPublicKey(ctx, org, keyRef)
	if err != nil {
		return nil, mapSignerErr(err)
	}
	return &kmsPublicKey{
		Algorithm:         string(info.Algorithm),
		CreatedAt:         info.CreatedAt,
		Disabled:          info.Disabled,
		Fingerprint:       info.Fingerprint,
		KeyID:             info.KeyID,
		KeyVersion:        info.KeyVersion,
		MinisignKeyID:     info.MinisignKeyID,
		MinisignPublicKey: info.MinisignPublicKey,
		NonExportable:     true,
		PublicKey:         info.PublicKey,
	}, nil
}

// importKey imports an existing private signing key into non-exportable KMS
// custody (`signing-keys/*`) for seamless key custody migration.
//
// Strictly SuperAdmin-only (`owner == "admin"` IAM predicate via `cloud.Super`,
// requiring an authenticated access token holder): customer org admins and
// non-SuperAdmin members are refused with HTTP 403. Private material is
// decrypted in-memory when encrypted (for example an encrypted Tauri minisign
// key), sealed immediately under a per-key AES-256-GCM DEK with AAD binding,
// and zeroized before returning.
//
// Write-only: the response returns ONLY public key metadata (`key_id`,
// `key_version`, `algorithm`, `public_key`, `fingerprint`, `allowed_callers`)
// and NEVER returns private key bytes. Any `/v1/kms/secrets` read, write, or
// delete targeting `signing-keys/*` remains refused with HTTP 403.
func (o ops) importKey(ctx context.Context, in *kmsImportKeyIn) (*kmsKeyMetadata, error) {
	org, err := o.admit(ctx, cloud.Super)
	if err != nil {
		return nil, err
	}
	c, _ := cloud.Request(ctx)
	var p principal.Principal
	if c != nil {
		p, _ = principal.Minted(c)
	}
	if !cloud.AuthorityIn(ctx).Super || p.Holder == "" {
		return nil, zip.ErrForbidden("kms: importing signing keys requires a SuperAdmin access token")
	}

	keyID := strings.TrimSpace(in.KeyID)
	if !signer.ValidKeyID(keyID) {
		return nil, zip.ErrBadRequest("kms: key_id is required and must be a valid key identifier")
	}
	alg, err := signer.ParseAlgorithm(in.Algorithm)
	if err != nil {
		return nil, mapSignerErr(err)
	}
	if strings.TrimSpace(in.PrivateKey) == "" {
		return nil, zip.ErrBadRequest("kms: private_key is required")
	}

	var allowedModes []signer.SignMode
	for _, rawMode := range in.AllowedModes {
		m, err := signer.ParseMode(rawMode, alg)
		if err != nil {
			return nil, mapSignerErr(err)
		}
		allowedModes = append(allowedModes, m)
	}

	auditRef := fmt.Sprintf("/%s/%s@%s", signer.NonExportableSubtree, keyID, signingEnv)
	if err := o.record(ctx, c, p, org, Write, auditRef, verdictSuper); err != nil {
		return nil, err
	}

	privBuf := []byte(in.PrivateKey)
	passBuf := []byte(in.Passphrase)
	meta, err := o.s.State.kms.ImportSigningKey(ctx, org, signer.ImportKeyRequest{
		KeyID:         keyID,
		Algorithm:     alg,
		PrivateKey:    privBuf,
		Passphrase:    passBuf,
		MinisignKeyID: strings.TrimSpace(in.MinisignKeyID),
		Policy: signer.KeyPolicy{
			AllowedRepos:     in.AllowedRepos,
			AllowedCallers:   in.AllowedCallers,
			AllowedWorkflows: in.AllowedWorkflows,
			AllowedModes:     allowedModes,
			RequireApproval:  in.RequireApproval,
		},
		Rotate: in.Rotate,
	})
	if err != nil {
		return nil, mapSignerErr(err)
	}

	modesOut := make([]string, 0, len(meta.Policy.AllowedModes))
	for _, m := range meta.Policy.AllowedModes {
		modesOut = append(modesOut, string(m))
	}
	return &kmsKeyMetadata{
		Algorithm:         string(meta.Algorithm),
		AllowedCallers:    meta.Policy.AllowedCallers,
		AllowedModes:      modesOut,
		AllowedRepos:      meta.Policy.AllowedRepos,
		AllowedWorkflows:  meta.Policy.AllowedWorkflows,
		CreatedAt:         meta.CreatedAt,
		Disabled:          meta.Disabled,
		Fingerprint:       meta.Fingerprint,
		KeyID:             meta.KeyID,
		KeyVersion:        meta.KeyVersion,
		MinisignKeyID:     meta.MinisignKeyID,
		MinisignPublicKey: meta.MinisignPublicKey,
		NonExportable:     true,
		PublicKey:         meta.PublicKey,
		RequireApproval:   meta.Policy.RequireApproval,
	}, nil
}

// verifySignature verifies an artifact signature against a non-exportable key's
// public half in your org with zero private key access.
//
// Publish and verification stages call this endpoint to confirm that a signed
// artifact digest and attestation bindings match the org's public key before
// publishing artifacts.
func (o ops) verifySignature(ctx context.Context, in *kmsVerifyIn) (*kmsVerifyOut, error) {
	org, err := o.admit(ctx, cloud.Member)
	if err != nil {
		return nil, err
	}
	keyRef := strings.TrimSpace(in.KeyRef)
	if !signer.ValidKeyID(keyRef) {
		return nil, zip.ErrBadRequest("kms: key_ref is required and must be a valid key identifier")
	}
	res, err := o.s.State.kms.VerifyArtifactSignature(ctx, org, signer.VerifyRequest{
		KeyRef:             keyRef,
		Signature:          in.Signature,
		Algorithm:          signer.Algorithm(strings.TrimSpace(in.Algorithm)),
		Mode:               signer.SignMode(strings.TrimSpace(in.Mode)),
		KeyVersion:         in.KeyVersion,
		ArtifactSHA256:     in.ArtifactSHA256,
		ArtifactSHA384:     in.ArtifactSHA384,
		ArtifactBLAKE2b512: in.ArtifactBLAKE2b512,
		RepoID:             in.RepoID,
		CommitSHA:          in.CommitSHA,
		ProvenanceDigest:   in.ProvenanceDigest,
		ReleaseVersion:     in.ReleaseVersion,
		ApprovalID:         in.ApprovalID,
		CallerSub:          in.CallerSub,
		WorkflowRef:        in.WorkflowRef,
		WorkflowSHA:        in.WorkflowSHA,
	})
	if err != nil {
		return nil, mapSignerErr(err)
	}
	return &kmsVerifyOut{
		Algorithm:      string(res.Algorithm),
		KeyID:          res.KeyID,
		KeyVersion:     res.KeyVersion,
		Reason:         res.Reason,
		TrustedComment: res.TrustedComment,
		Valid:          res.Valid,
	}, nil
}

func mapSignerErr(err error) error {
	switch {
	case errors.Is(err, signer.ErrKeyNotFound):
		return zip.ErrNotFound("signing key not found")
	case errors.Is(err, signer.ErrKeyExists):
		return zip.Errorf(http.StatusConflict, "%s", err.Error())
	case errors.Is(err, signer.ErrKeyNonExportable):
		return zip.ErrForbidden("key is non-exportable; use POST /v1/kms/sign")
	case errors.Is(err, signer.ErrPolicyDenied), errors.Is(err, signer.ErrKeyDisabled):
		return zip.ErrForbidden(err.Error())
	case errors.Is(err, signer.ErrInvalidRequest),
		errors.Is(err, signer.ErrInvalidPassphrase),
		errors.Is(err, signer.ErrUnsupportedAlgorithm),
		errors.Is(err, signer.ErrAlgorithmMismatch):
		return zip.ErrBadRequest(err.Error())
	case errors.Is(err, ErrMasterKeyMissing):
		return zip.Errorf(http.StatusServiceUnavailable, "%s", ErrMasterKeyMissing.Error())
	default:
		return zip.Errorf(http.StatusBadGateway, "%v", err)
	}
}
