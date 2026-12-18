package wallet

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"lux.network/geth/crypto"
)

// Scheme identifies the cryptographic signature family backing a wallet.
//
// ZERO P-256: NIST P-256 / secp256r1 / ES256 and X-Wing hybrids containing
// classical X25519 are explicitly refused at the boundary.
type Scheme string

const (
	// SchemePulsar is pure post-quantum FIPS 204 ML-DSA-65 (LP-4015 Pulsar-65
	// threshold on the MPC ring, or KMS-sealed ML-DSA-65 under KMS custody).
	SchemePulsar Scheme = "pulsar"
	// SchemeHybrid pairs a classical EVM secp256k1 key with a post-quantum
	// FIPS 204 ML-DSA-65 (Pulsar-65) key for dual-signed quantum-safe custody.
	SchemeHybrid Scheme = "hybrid"
	// SchemeFrost is Ed25519 (FROST threshold on the MPC ring, or KMS-sealed
	// Ed25519 under KMS custody).
	SchemeFrost Scheme = "frost"
	// SchemeSecp256k1 is classical EVM secp256k1 (CGGMP21 threshold on the MPC
	// ring, or KMS-sealed secp256k1 under KMS custody).
	SchemeSecp256k1 Scheme = "secp256k1"

	// DefaultScheme preserves backward compatibility for callers that omit scheme.
	DefaultScheme = SchemeSecp256k1

	// pqAddrDomainTag matches luxfi/mpc pkg/mpc/pq_schemes.go byte-for-byte so
	// KMS-custodied and MPC-custodied Pulsar wallets derive identical 0x addresses.
	pqAddrDomainTag = "LUX/MPC/PQ/ADDR/v1"
)

var (
	// ErrInvalidScheme indicates an unrecognized wallet cryptographic scheme.
	ErrInvalidScheme = errors.New("invalid wallet scheme")
	// ErrForbiddenScheme indicates an explicitly prohibited scheme (e.g. P-256 or X-Wing).
	ErrForbiddenScheme = errors.New("forbidden wallet scheme")
)

// ParseScheme validates and canonicalizes a wallet scheme string. Empty selects
// DefaultScheme (secp256k1). P-256 and X-Wing variants are explicitly rejected.
func ParseScheme(raw string) (Scheme, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return DefaultScheme, nil
	}
	switch s {
	case "p256", "p-256", "secp256r1", "nistp256", "prime256v1", "es256", "ecdsa-p256":
		return "", fmt.Errorf("%w: %q (P-256 is forbidden; use pulsar, hybrid, frost, or secp256k1)", ErrForbiddenScheme, raw)
	case "x-wing", "xwing", "x25519-mlkem768", "mlkem768-x25519":
		return "", fmt.Errorf("%w: %q (X-Wing is excluded from strict-PQ; use pulsar or hybrid)", ErrForbiddenScheme, raw)
	case "pulsar", "pulsar-m-65", "pulsar-65", "ml-dsa-65", "mldsa", "pq":
		return SchemePulsar, nil
	case "hybrid", "secp256k1+ml-dsa-65", "evm+pulsar", "hybrid-pq":
		return SchemeHybrid, nil
	case "frost", "ed25519", "eddsa":
		return SchemeFrost, nil
	case "secp256k1", "ecdsa", "cggmp21", "evm":
		return SchemeSecp256k1, nil
	default:
		return "", fmt.Errorf("%w: %q (supported: pulsar, hybrid, frost, secp256k1)", ErrInvalidScheme, raw)
	}
}

// IsPQ reports whether the scheme provides post-quantum ML-DSA-65 protection.
func (s Scheme) IsPQ() bool {
	return s == SchemePulsar || s == SchemeHybrid
}

// pqAddress derives a deterministic 20-byte 0x-prefixed custody address from a
// canonical PQ public key blob using the exact luxfi/mpc domain separator.
func pqAddress(scheme string, pubKeyBytes []byte) string {
	if len(pubKeyBytes) == 0 {
		return ""
	}
	buf := make([]byte, 0, len(pqAddrDomainTag)+len(scheme)+1+len(pubKeyBytes))
	buf = append(buf, pqAddrDomainTag...)
	buf = append(buf, scheme...)
	buf = append(buf, 0)
	buf = append(buf, pubKeyBytes...)
	sum := crypto.Keccak256(buf)
	return "0x" + hex.EncodeToString(sum[12:])
}

// joinHybridRef packs an EVM/classical handle and a Pulsar PQ handle into one
// server-side KeyRef string.
func joinHybridRef(classicalRef, pqRef string) string {
	return classicalRef + "|pq:" + pqRef
}

// splitHybridRef unpacks a hybrid KeyRef into its classical and PQ handles.
func splitHybridRef(ref string) (classicalRef, pqRef string) {
	if before, after, ok := strings.Cut(ref, "|pq:"); ok {
		return before, after
	}
	return ref, ""
}
