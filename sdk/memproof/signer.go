// Package memproof provides Pure-PQ (FIPS 204 ML-DSA-65) cryptographic proofs,
// content-addressed commit DAG primitives, verbatim-span compilation gates, and
// MIF 1.0 JSON-LD interop for Hanzo Cloud memory, O11y, Science, and Research.
package memproof

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// Algorithm is the canonical FIPS 204 Pure-PQ signature algorithm.
	Algorithm = "ML-DSA-65"

	// Domain separation contexts passed to ML-DSA-65 Sign/Verify (FIPS 204 ctx).
	ContextAudit  = "hanzo.memory.audit.v1"
	ContextRecall = "hanzo.memory.recall.v1"
)

var (
	ErrNilSigner        = errors.New("memproof: nil ML-DSA-65 signer")
	ErrInvalidPublicKey = errors.New("memproof: invalid ML-DSA-65 public key")
	ErrInvalidSignature = errors.New("memproof: invalid ML-DSA-65 signature")
	ErrKeyMismatch      = errors.New("memproof: signer public key mismatch")
)

// Signer signs memory audit entries and recall receipts with Go 1.27 stdlib
// FIPS 204 ML-DSA-65. Safe for concurrent use.
type Signer struct {
	sk           *mldsa.PrivateKey
	pk           *mldsa.PublicKey
	KeyID        string
	PublicKeyB64 string
}

// NewSigner constructs an ML-DSA-65 Signer. When seed is nil/empty, a fresh
// CSPRNG keypair is generated; when len(seed) == 32 (mldsa.PrivateKeySize), the
// keypair is derived deterministically from seed; any other non-empty seed is
// hashed with SHA-256 into a 32-byte seed.
func NewSigner(seed []byte) (*Signer, error) {
	var (
		sk  *mldsa.PrivateKey
		err error
	)
	switch len(seed) {
	case 0:
		sk, err = mldsa.GenerateKey(mldsa.MLDSA65())
	case mldsa.PrivateKeySize:
		sk, err = mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	default:
		sum := sha256.Sum256(seed)
		sk, err = mldsa.NewPrivateKey(mldsa.MLDSA65(), sum[:])
	}
	if err != nil {
		return nil, fmt.Errorf("memproof: init ML-DSA-65 key: %w", err)
	}
	return signerFromPrivate(sk), nil
}

// DeriveOrgSigner derives a deterministic tenant-scoped ML-DSA-65 signer from a
// master secret seed and org slug.
func DeriveOrgSigner(masterSeed []byte, org string) (*Signer, error) {
	if len(masterSeed) == 0 {
		return NewSigner(nil)
	}
	h := sha256.New()
	h.Write([]byte("hanzo.memory.org-signer.v1\x00"))
	h.Write(masterSeed)
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(org)))
	return NewSigner(h.Sum(nil))
}

func signerFromPrivate(sk *mldsa.PrivateKey) *Signer {
	pk := sk.PublicKey()
	raw := pk.Bytes()
	fp := sha256.Sum256(raw)
	return &Signer{
		sk:           sk,
		pk:           pk,
		KeyID:        "mldsa65:" + hex.EncodeToString(fp[:8]),
		PublicKeyB64: base64.StdEncoding.EncodeToString(raw),
	}
}

// Sign produces a deterministic FIPS 204 ML-DSA-65 signature over message under
// the given domain separation context, encoded as standard base64.
func (s *Signer) Sign(ctxLabel string, message []byte) (string, error) {
	if s == nil || s.sk == nil {
		return "", ErrNilSigner
	}
	sig, err := s.sk.SignDeterministic(message, &mldsa.Options{Context: ctxLabel})
	if err != nil {
		return "", fmt.Errorf("memproof: ML-DSA-65 sign: %w", err)
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// Verify checks a base64-encoded ML-DSA-65 signature against a base64-encoded
// ML-DSA-65 public key and domain separation context.
func Verify(pubKeyB64, ctxLabel string, message []byte, sigB64 string) error {
	pubRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubKeyB64))
	if err != nil || len(pubRaw) == 0 {
		return ErrInvalidPublicKey
	}
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pubRaw)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPublicKey, err)
	}
	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sigB64))
	if err != nil || len(sigRaw) == 0 {
		return ErrInvalidSignature
	}
	if err := mldsa.Verify(pk, message, sigRaw, &mldsa.Options{Context: ctxLabel}); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	return nil
}

// KeyIDOf returns the canonical mldsa65:<16-hex> fingerprint for a base64 public key.
func KeyIDOf(pubKeyB64 string) (string, error) {
	pubRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubKeyB64))
	if err != nil || len(pubRaw) == 0 {
		return "", ErrInvalidPublicKey
	}
	fp := sha256.Sum256(pubRaw)
	return "mldsa65:" + hex.EncodeToString(fp[:8]), nil
}
