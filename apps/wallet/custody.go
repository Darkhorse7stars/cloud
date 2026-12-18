package wallet

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"hanzo.ai/cloud/sdk/secret"
	"lux.network/crypto/mldsa"
	"lux.network/geth/crypto"
)

// Kind selects a wallet's custody backend. One interface, four backends.
type Kind string

const (
	KindKMS      Kind = "kms"      // in-process single-sig via the embedded luxfi/kms
	KindMPC      Kind = "mpc"      // m-of-n threshold via the deployed luxfi/mpc cluster (HTTP)
	KindTreasury Kind = "treasury" // named-signer governance via luxfi/mpc's treasury surface (HTTP)
	KindSafe     Kind = "safe"     // Safe (Gnosis-Safe-style) smart wallet on the ring, owned by an MPC EOA (HTTP: :9800 keygen + :8081 deploy/propose)
)

// defaultSafeChainID is the EVM chain a Safe binds to when its wallet is
// chain-agnostic. A Safe (and its EIP-712 domain) MUST be chain-bound, so this
// defaults to the Hanzo L1 (36963); a wallet's Chain overrides it per-wallet.
const defaultSafeChainID = 36963

// Valid reports whether k is one of the three supported custody kinds.
func (k Kind) Valid() bool {
	return k == KindKMS || k == KindMPC || k == KindTreasury || k == KindSafe
}

// Tier mirrors luxfi/mpc's 9-tier wallet model (pkg/wallet/tier.go) as string
// constants so cloud never imports the mpc package. The values are the wire
// contract the cluster keys its TierPolicy on; a local mirror keeps them in ONE
// place here and refuses an unknown tier at the boundary.
type Tier string

const (
	TierHot           Tier = "hot"
	TierWarm          Tier = "warm"
	TierCold          Tier = "cold"
	TierGas           Tier = "gas"
	TierBridge        Tier = "bridge"
	TierContractAdmin Tier = "contract_admin"
	TierValidator     Tier = "validator"
	TierQuarantine    Tier = "quarantine"
	TierDR            Tier = "disaster_recovery"
)

// DefaultTier is the tier a wallet gets when the request omits one.
const DefaultTier = TierHot

// allTiers is the membership set for validTier — the mirror of AllTiers.
var allTiers = map[Tier]bool{
	TierHot: true, TierWarm: true, TierCold: true, TierGas: true, TierBridge: true,
	TierContractAdmin: true, TierValidator: true, TierQuarantine: true, TierDR: true,
}

// validTier reports whether t is one of the 9 mirrored tiers.
func validTier(t Tier) bool { return allTiers[t] }

// WalletAccount is a named grouping of wallets owned by exactly one org.
type WalletAccount struct {
	// ID is the account id, minted by the server as "acct_" + 24 hex. Wallets
	// name it as their accountId, and it becomes a segment of each of their key
	// refs — so it addresses key material and cannot be reassigned.
	ID string `json:"id"`
	// Org is the tenant that owns the account, stamped from the validated
	// principal rather than taken from the request. Every read is physically
	// scoped to it, so another tenant's accounts are not reachable at all.
	Org string `json:"org"`
	// Name is the label given at creation, trimmed and required. It groups
	// wallets: it is not a key, holds no balance, and is not unique in the org.
	Name string `json:"name"`
	// CreatedAt is when the account was opened, Unix seconds. Listings order by
	// it, newest first.
	CreatedAt int64 `json:"createdAt"`
}

// Scope is the ownership+addressing scope of custodied key material and the ONE
// key both the KMS secret ref (keyRef) and the store lookup derive from. Org is
// the tenant isolation boundary — always required, never crossed. Project, Agent,
// and AccountID are optional NARROWINGS within the org: a wallet may belong to the
// whole org (all narrowings empty), to an org project, to a specific agent, or to
// a named account grouping. One scope type, one derivation/lookup path — so a
// wallet's key material and its row are addressed identically at every layer.
type Scope struct {
	// Org is the tenant. It is the hard isolation boundary, always present and
	// never crossed, stamped from the validated principal rather than read from a
	// request. It is also the first segment of the key ref, which is what stops
	// another tenant from addressing this material.
	Org string `json:"org"`
	// Project narrows within the org to one project. On a wallet it is the
	// caller's ambient X-Project-Id at creation and never a body field, so key
	// material cannot be addressed under a scope no minter validated; the DEFAULT
	// project collapses to empty, which is what keeps an org's default-scope
	// wallet on the un-suffixed ref. Empty means the dimension is unused.
	Project string `json:"project,omitempty"`
	// Agent narrows within the org to one agent. Empty means the dimension is
	// unused — the wallet belongs to the org (or project) at large.
	Agent string `json:"agent,omitempty"`
	// AccountID names the WalletAccount grouping. Required when creating a wallet
	// and it must be an account of the caller's own org; empty in a lookup means
	// no narrowing by account.
	AccountID string `json:"accountId"`
}

// keyRef is the KMS secret ref for a KMS-custodied wallet's sealed signing key,
// derived from the FULL scope so neither another tenant — nor another scope within
// a tenant — can address this material. The org segment is the hard isolation
// boundary; each PRESENT narrowing adds a labeled segment in a fixed order (an
// absent one is omitted, never blank-joined). An org-only scope keeps the exact
// ref "orgs/<org>/wallets/<walletID>"; a scoped one is unambiguous and
// injection-safe (narrowings are validated to a slash-free charset by
// validNarrowing).
//
// The leading "orgs/<org>" is load-bearing, not decoration: the store derives the
// tenant partition from exactly those two segments (clients/kms fileOrg requires
// segs[0]=="orgs") and ANY other shape falls through to the shared _platform
// file rather than erroring. This ref began "wallets/" until now, so every
// tenant's sealed secp256k1 signing key was written to that one shared partition
// — the isolation the sentence above claims was never actually in effect.
func (s Scope) keyRef(walletID string) string {
	var b strings.Builder
	b.WriteString("orgs/")
	b.WriteString(s.Org)
	b.WriteString("/wallets")
	if s.Project != "" {
		b.WriteString("/p/")
		b.WriteString(s.Project)
	}
	if s.Agent != "" {
		b.WriteString("/a/")
		b.WriteString(s.Agent)
	}
	if s.AccountID != "" {
		b.WriteString("/c/")
		b.WriteString(s.AccountID)
	}
	b.WriteByte('/')
	b.WriteString(walletID)
	return b.String()
}

// scopePattern is the safe charset for a scope narrowing segment: a leading
// alphanumeric then alphanumerics/dot/dash/underscore, bounded — so a narrowing
// can never carry a '/' (which would let a crafted value cross into another
// wallet's ref) or blow the ref length.
var scopePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// validNarrowing reports whether a scope narrowing (project/agent/account) is a
// safe ref segment. Empty is valid — the dimension is simply unused.
func validNarrowing(s string) bool { return s == "" || scopePattern.MatchString(s) }

// Wallet is one signing identity. Custody selects the backend; KeyRef is the
// custody-internal HANDLE to the signing material (a KMS secret ref, or the mpc
// wallet id) — set by Provision, never a private-key VALUE, and never returned
// over the API. It embeds Scope, so Org/Project/Agent/AccountID promote (and stay
// flat in JSON) and the wallet is addressed through the ONE scope type.
type Wallet struct {
	// ID is the wallet id, minted by the server as "wal_" + 24 hex. It is the
	// last segment of the key ref, and it is the LEDGER SUBJECT an x402 payment
	// into this wallet credits — so it names money as well as key material.
	ID    string `json:"id"`
	Scope        // Org, Project, Agent, AccountID — the addressing scope
	// Name is the display label given at creation. It addresses nothing: the key
	// ref is derived from the scope and the id, so renaming moves no material.
	Name string `json:"name"`
	// Custody is the backend holding the signing material, fixed at creation:
	// "kms" (a secp256k1 key sealed under KMS and opened in-process), "mpc" or
	// "treasury" (an m-of-n threshold key on the deployed ring, which differ by
	// governance and not by signing mechanics), or "safe" (a Safe contract owned
	// by an MPC key). A kind the deployment has not wired refuses with 503 rather
	// than fabricating a signature.
	Custody Kind `json:"custody"`
	// Tier is the wallet tier the ring keys its TierPolicy on: hot, warm, cold,
	// gas, bridge, contract_admin, validator, quarantine or disaster_recovery.
	// It defaults to hot and is refused at the boundary if it is none of the nine.
	Tier Tier `json:"tier"`
	// Chain is the EVM chain the wallet is bound to, CAIP-2 "eip155:<n>" or a
	// bare decimal chain id. Empty is chain-agnostic: the ring signs an unbound
	// digest, and a Safe falls back to the Hanzo L1 (36963) because a Safe and
	// its EIP-712 domain must be chain-bound.
	Chain string `json:"chain"`
	// Scheme is the cryptographic signature family backing this wallet:
	// "pulsar" (pure post-quantum FIPS 204 ML-DSA-65), "hybrid" (EVM secp256k1
	// paired with ML-DSA-65), "frost" (Ed25519), or "secp256k1" (legacy EVM).
	// P-256 is never accepted.
	Scheme Scheme `json:"scheme"`
	// PQProtected reports whether this wallet carries post-quantum FIPS 204
	// ML-DSA-65 signing protection ("pulsar" and "hybrid" schemes).
	PQProtected bool `json:"pq_protected"`
	// PQPublicKey is the hex-encoded ML-DSA-65 (Pulsar-65) public key for
	// post-quantum ("pulsar" and "hybrid") wallets. Empty for classical-only
	// wallets.
	PQPublicKey string `json:"pq_public_key,omitempty"`
	// Address is the on-chain address. For kms/mpc/treasury it is the EOA a
	// signature from this wallet recovers to; for safe it is the CREATE2 address
	// of the Safe CONTRACT, which holds no key — its approvals recover to the MPC
	// owner instead. Rotating a kms wallet mints a new key and therefore a NEW
	// address, and funds and approvals at the old one do not follow; mpc,
	// treasury and safe addresses are invariant under rotation.
	Address string `json:"address"`
	KeyRef  string `json:"-"` // custody-internal handle; never serialized
	// FinanceAccount is the finance ledger account bound to this wallet — the
	// lookup that turns a ledger account back into an on-chain signer. Absent is
	// the normal state and means unbound; the column is NULL until something
	// binds it.
	FinanceAccount string `json:"financeAccount,omitempty"`
	// CreatedAt is when the wallet was provisioned, Unix seconds. Listings order
	// by it, newest first.
	CreatedAt int64 `json:"createdAt"`
}

// keyRef derives this wallet's KMS secret ref from its scope + id — the ONE
// derivation path every KMS custody operation goes through.
func (w *Wallet) keyRef() string { return w.Scope.keyRef(w.ID) }

// Fail-closed sentinels. ErrMPCNotConfigured is returned whenever an MPC/treasury
// wallet is provisioned or signed without a configured ring + internal API key —
// the operator must wire CLOUD_WALLETS_MPC_ADDR (and the KMS API-key ref).
var (
	ErrMPCNotConfigured = errors.New("mpc cluster not configured; set CLOUD_WALLETS_MPC_ADDR")
	ErrUnknownCustody   = errors.New("unknown custody kind")
)

// Custody is the ONE client. Each backend creates signing material (Provision),
// signs a 32-byte digest (Sign), and rolls the material (Rotate). Provision and
// Rotate return the resulting pubkey ADDRESS and set w.KeyRef to the backend's
// handle for that material.
type Custody interface {
	Kind() Kind
	Provision(ctx context.Context, w *Wallet) (address string, err error)       // create signing material, set w.KeyRef, return address
	Sign(ctx context.Context, w *Wallet, digest []byte) (sig []byte, err error) // sign a 32-byte digest
	Rotate(ctx context.Context, w *Wallet) (address string, err error)          // roll key material, set w.KeyRef, return address
}

// pqSigner is the optional capability a custody backend exposes when signing
// can produce a post-quantum ML-DSA-65 signature alongside (for hybrid) or as
// (for pulsar) the primary signature.
type pqSigner interface {
	SignWithPQ(ctx context.Context, w *Wallet, digest []byte) (sig, pqSig []byte, err error)
}

// ── KMS single-sig custody (the fully-exercised spine) ───────────────────────

// kmsHybridEnvelope is the sealed JSON payload stored in KMS for a hybrid
// secp256k1 + ML-DSA-65 wallet.
type kmsHybridEnvelope struct {
	ECDSA string `json:"ecdsa"`
	MLDSA string `json:"mldsa"`
}

// kmsCustody generates key material for the wallet's Scheme (secp256k1, pulsar
// ML-DSA-65, hybrid secp256k1+ML-DSA-65, or frost Ed25519), seals the private
// bytes under the embedded KMS envelope, and signs by opening them in-process.
// The plaintext key is never logged, never returned, and never leaves this
// process except sealed.
type kmsCustody struct{ kms secret.Store }

func (kmsCustody) Kind() Kind { return KindKMS }

// Provision generates key material for w.Scheme, seals its hex-encoded private
// bytes at keyRef(w), sets w.KeyRef/w.PQPublicKey/w.PQProtected, and returns
// the wallet address. Overwriting an existing ref (Rotate) is an upsert.
func (k kmsCustody) Provision(ctx context.Context, w *Wallet) (string, error) {
	scheme := w.Scheme
	if scheme == "" {
		scheme = SchemeSecp256k1
		w.Scheme = scheme
	}
	ref := w.keyRef()

	switch scheme {
	case SchemeSecp256k1:
		priv, err := crypto.GenerateKey()
		if err != nil {
			return "", fmt.Errorf("wallets: generate key: %w", err)
		}
		addr := crypto.PubkeyToAddress(priv.PublicKey).Hex()
		if err := k.kms.PutSecret(ctx, ref, []byte(hex.EncodeToString(crypto.FromECDSA(priv)))); err != nil {
			return "", fmt.Errorf("wallets: seal key: %w", err)
		}
		w.KeyRef = ref
		w.PQPublicKey = ""
		w.PQProtected = false
		return addr, nil

	case SchemePulsar:
		priv, err := mldsa.GenerateKey(rand.Reader, mldsa.MLDSA65)
		if err != nil {
			return "", fmt.Errorf("wallets: generate ML-DSA-65 key: %w", err)
		}
		pub := priv.Public().(*mldsa.PublicKey)
		pubBytes := pub.Bytes()
		if err := k.kms.PutSecret(ctx, ref, []byte(hex.EncodeToString(priv.Bytes()))); err != nil {
			return "", fmt.Errorf("wallets: seal ML-DSA-65 key: %w", err)
		}
		w.KeyRef = ref
		w.PQPublicKey = hex.EncodeToString(pubBytes)
		w.PQProtected = true
		return pqAddress("pulsar", pubBytes), nil

	case SchemeHybrid:
		ecPriv, err := crypto.GenerateKey()
		if err != nil {
			return "", fmt.Errorf("wallets: generate secp256k1 key: %w", err)
		}
		pqPriv, err := mldsa.GenerateKey(rand.Reader, mldsa.MLDSA65)
		if err != nil {
			return "", fmt.Errorf("wallets: generate ML-DSA-65 key: %w", err)
		}
		pqPub := pqPriv.Public().(*mldsa.PublicKey)
		envBytes, err := json.Marshal(kmsHybridEnvelope{
			ECDSA: hex.EncodeToString(crypto.FromECDSA(ecPriv)),
			MLDSA: hex.EncodeToString(pqPriv.Bytes()),
		})
		if err != nil {
			return "", fmt.Errorf("wallets: encode hybrid key: %w", err)
		}
		if err := k.kms.PutSecret(ctx, ref, envBytes); err != nil {
			return "", fmt.Errorf("wallets: seal hybrid key: %w", err)
		}
		w.KeyRef = ref
		w.PQPublicKey = hex.EncodeToString(pqPub.Bytes())
		w.PQProtected = true
		return crypto.PubkeyToAddress(ecPriv.PublicKey).Hex(), nil

	case SchemeFrost:
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return "", fmt.Errorf("wallets: generate Ed25519 key: %w", err)
		}
		if err := k.kms.PutSecret(ctx, ref, []byte(hex.EncodeToString(priv.Seed()))); err != nil {
			return "", fmt.Errorf("wallets: seal Ed25519 key: %w", err)
		}
		w.KeyRef = ref
		w.PQPublicKey = ""
		w.PQProtected = false
		return hex.EncodeToString(pub), nil

	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidScheme, scheme)
	}
}

// Sign opens the sealed key and signs the 32-byte digest according to w.Scheme.
func (k kmsCustody) Sign(ctx context.Context, w *Wallet, digest []byte) ([]byte, error) {
	sig, _, err := k.SignWithPQ(ctx, w, digest)
	return sig, err
}

// SignWithPQ signs the 32-byte digest and returns both the primary signature
// and (for pulsar/hybrid wallets) the ML-DSA-65 post-quantum signature.
func (k kmsCustody) SignWithPQ(ctx context.Context, w *Wallet, digest []byte) ([]byte, []byte, error) {
	if len(digest) != 32 {
		return nil, nil, fmt.Errorf("wallets: digest must be 32 bytes, got %d", len(digest))
	}
	ref := w.KeyRef
	if ref == "" {
		ref = w.keyRef()
	}
	raw, err := k.kms.GetSecret(ctx, ref)
	if err != nil {
		return nil, nil, fmt.Errorf("wallets: load key: %w", err)
	}
	scheme := w.Scheme
	if scheme == "" {
		scheme = SchemeSecp256k1
	}

	switch scheme {
	case SchemeSecp256k1:
		priv, err := crypto.HexToECDSA(strings.TrimSpace(string(raw)))
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: parse sealed key: %w", err)
		}
		sig, err := crypto.Sign(digest, priv)
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: sign: %w", err)
		}
		return sig, nil, nil

	case SchemePulsar:
		privBytes, err := hex.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: decode sealed ML-DSA-65 key: %w", err)
		}
		priv, err := mldsa.PrivateKeyFromBytes(mldsa.MLDSA65, privBytes)
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: parse sealed ML-DSA-65 key: %w", err)
		}
		sig, err := priv.Sign(rand.Reader, digest, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: ML-DSA-65 sign: %w", err)
		}
		return sig, sig, nil

	case SchemeHybrid:
		var env kmsHybridEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, nil, fmt.Errorf("wallets: parse sealed hybrid key: %w", err)
		}
		ecPriv, err := crypto.HexToECDSA(strings.TrimSpace(env.ECDSA))
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: parse sealed secp256k1 key: %w", err)
		}
		ecSig, err := crypto.Sign(digest, ecPriv)
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: hybrid secp256k1 sign: %w", err)
		}
		pqBytes, err := hex.DecodeString(strings.TrimSpace(env.MLDSA))
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: decode sealed ML-DSA-65 key: %w", err)
		}
		pqPriv, err := mldsa.PrivateKeyFromBytes(mldsa.MLDSA65, pqBytes)
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: parse sealed ML-DSA-65 key: %w", err)
		}
		pqSig, err := pqPriv.Sign(rand.Reader, digest, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("wallets: hybrid ML-DSA-65 sign: %w", err)
		}
		return ecSig, pqSig, nil

	case SchemeFrost:
		seed, err := hex.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, nil, fmt.Errorf("wallets: parse sealed Ed25519 key")
		}
		priv := ed25519.NewKeyFromSeed(seed)
		return ed25519.Sign(priv, digest), nil, nil

	default:
		return nil, nil, fmt.Errorf("%w: %q", ErrInvalidScheme, scheme)
	}
}

// Rotate generates fresh material and overwrites the sealed secret, returning
// the NEW address (a new key ⇒ a new address). PutSecret upserts, so this is
// exactly Provision over the same ref.
func (k kmsCustody) Rotate(ctx context.Context, w *Wallet) (string, error) {
	return k.Provision(ctx, w)
}

// ── MPC threshold custody (delegated to luxfi/mpc over PQ ZAP / HTTP) ────────

// mpcCustody creates an m-of-n wallet on the deployed luxfi/mpc ring (a
// threshold keygen) and signs by delegating the digest to the ring. org_id is
// the tenant scope; w.KeyRef holds the ring wallet id so Sign/Rotate can
// address it.
type mpcCustody struct{ http *mpcClient }

func (mpcCustody) Kind() Kind { return KindMPC }

func (m mpcCustody) Provision(ctx context.Context, w *Wallet) (string, error) {
	if !m.http.configured() {
		return "", ErrMPCNotConfigured
	}
	res, err := m.http.keygenScheme(ctx, w.Org, "", w.Scheme)
	if err != nil {
		return "", err
	}
	w.KeyRef = res.WalletID // the ring wallet id — the Sign handle
	w.PQPublicKey = res.PQPublicKey
	w.PQProtected = w.Scheme.IsPQ()
	return res.Address, nil
}

func (m mpcCustody) Sign(ctx context.Context, w *Wallet, digest []byte) ([]byte, error) {
	sig, _, err := m.SignWithPQ(ctx, w, digest)
	return sig, err
}

func (m mpcCustody) SignWithPQ(ctx context.Context, w *Wallet, digest []byte) ([]byte, []byte, error) {
	if !m.http.configured() {
		return nil, nil, ErrMPCNotConfigured
	}
	if len(digest) != 32 {
		return nil, nil, fmt.Errorf("wallets: digest must be 32 bytes, got %d", len(digest))
	}
	return m.http.signScheme(ctx, w.Org, w.KeyRef, w.Scheme, evmChainID(w.Chain), digest)
}

// Rotate is a no-op for a ring wallet: the threshold shares are managed inside
// the fixed-membership ring, and the public key — and therefore the address —
// is invariant. So it returns w.Address unchanged.
func (m mpcCustody) Rotate(ctx context.Context, w *Wallet) (string, error) {
	if !m.http.configured() {
		return "", ErrMPCNotConfigured
	}
	return w.Address, nil
}

// ── Treasury custody (luxfi/mpc named-signer governance over PQ ZAP / HTTP) ──

// treasuryCustody is a reserve/treasury wallet backed by the SAME m-of-n ring
// threshold primitive as KindMPC. The distinction is governance, not signing
// mechanics: a treasury wallet's quorum policy (e.g. 3-of-5 named signers) is
// enforced by the finance/treasury policy layer over this primitive, not by a
// separate ring route. Same fail-closed rule.
type treasuryCustody struct{ http *mpcClient }

func (treasuryCustody) Kind() Kind { return KindTreasury }

func (t treasuryCustody) Provision(ctx context.Context, w *Wallet) (string, error) {
	if !t.http.configured() {
		return "", ErrMPCNotConfigured
	}
	res, err := t.http.keygenScheme(ctx, w.Org, "", w.Scheme)
	if err != nil {
		return "", err
	}
	w.KeyRef = res.WalletID
	w.PQPublicKey = res.PQPublicKey
	w.PQProtected = w.Scheme.IsPQ()
	return res.Address, nil
}

func (t treasuryCustody) Sign(ctx context.Context, w *Wallet, digest []byte) ([]byte, error) {
	sig, _, err := t.SignWithPQ(ctx, w, digest)
	return sig, err
}

func (t treasuryCustody) SignWithPQ(ctx context.Context, w *Wallet, digest []byte) ([]byte, []byte, error) {
	if !t.http.configured() {
		return nil, nil, ErrMPCNotConfigured
	}
	if len(digest) != 32 {
		return nil, nil, fmt.Errorf("wallets: digest must be 32 bytes, got %d", len(digest))
	}
	return t.http.signScheme(ctx, w.Org, w.KeyRef, w.Scheme, evmChainID(w.Chain), digest)
}

// Rotate preserves the address (ring-managed shares, invariant public key).
func (t treasuryCustody) Rotate(ctx context.Context, w *Wallet) (string, error) {
	if !t.http.configured() {
		return "", ErrMPCNotConfigured
	}
	return w.Address, nil
}

// evmChainID extracts the numeric EVM chain id from a wallet Chain string. It
// accepts a CAIP-2 "eip155:<n>" form or a bare decimal; anything else ⇒ 0
// (chain-agnostic), which the ring treats as an unbound digest sign.
func evmChainID(chain string) int {
	s := strings.TrimSpace(chain)
	if i := strings.LastIndex(s, ":"); i >= 0 {
		s = s[i+1:]
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	if s == "" {
		return 0
	}
	return n
}

// ── Safe smart-wallet custody (deployed luxfi/mpc ring: :9800 + :8081) ────────

// safeCustody is a Safe (Gnosis-Safe-style) smart wallet owned by a threshold MPC
// EOA on the deployed ring. It composes the TWO ring planes without importing
// github.com/luxfi/mpc: the :9800 internal threshold API (mpcClient — keygen for
// the owner EOA + owner-approval signing) and the :8081 product API (safeClient —
// CREATE2 Safe deploy + EIP-712 Safe-tx propose). A Safe is a CONTRACT (no key of
// its own): its "signature" is the MPC EOA owner's approval. Same fail-closed rule
// as KindMPC — a Safe/address/signature is never fabricated.
type safeCustody struct {
	mpc  *mpcClient
	safe *safeClient
}

func (safeCustody) Kind() Kind { return KindSafe }

// Provision mints the owner EOA (threshold keygen on :9800), then deploys a
// counterfactual Safe owned by that EOA (threshold 1) on the wallet's EVM chain
// (:8081). w.Address becomes the CREATE2-predicted Safe contract address; w.KeyRef
// encodes BOTH ring handles ("<mpcWalletID>|<smartWalletID>").
func (s safeCustody) Provision(ctx context.Context, w *Wallet) (string, error) {
	if !s.mpc.configured() || !s.safe.configured() {
		return "", ErrMPCNotConfigured
	}
	if w.Scheme != "" && w.Scheme != SchemeSecp256k1 && w.Scheme != SchemeHybrid {
		return "", fmt.Errorf("%w: safe custody requires secp256k1 or hybrid scheme, got %q", ErrInvalidScheme, w.Scheme)
	}
	// The ring's Safe surface is VAULT-scoped and resolves the owner wallet by its
	// db primary key, so the MPC wallet must be created through the :8081 product
	// API (vault → wallet), which persists the db.Wallet row the deploy needs —
	// NOT the :9800 internal keygen (which mints a threshold key with no db.Wallet,
	// so deploy 404s "wallet not found"). One vault per Safe wallet, named for it.
	name := "hanzo-safe-" + w.ID
	vaultID, err := s.safe.createVault(ctx, w.Org, name)
	if err != nil {
		return "", err
	}
	wl, err := s.safe.createWallet(ctx, w.Org, vaultID, name)
	if err != nil {
		return "", err
	}
	sw, err := s.safe.deploySafe(ctx, w.Org, wl.ID, safeChain(w.Chain), []string{wl.EVMAddress}, 1)
	if err != nil {
		return "", err
	}
	// KeyRef = <internal threshold-key id> | <smart-wallet id> (plus optional
	// "|pq:<pulsarWalletID>" for hybrid Safe wallets).
	ref := wl.WalletID + "|" + sw.ID
	if w.Scheme == SchemeHybrid {
		pqRes, err := s.mpc.keygenScheme(ctx, w.Org, "", SchemePulsar)
		if err != nil {
			return "", fmt.Errorf("wallets: safe hybrid pulsar keygen: %w", err)
		}
		ref = joinHybridRef(ref, pqRes.WalletID)
		w.PQPublicKey = pqRes.PQPublicKey
		w.PQProtected = true
	}
	w.KeyRef = ref
	return sw.ContractAddress, nil
}

// Sign produces an OWNER-approval signature: the Safe's MPC EOA owner signs the
// 32-byte digest via the :9800 threshold API. The signature recovers to the owner
// EOA (a Safe has no key), keeping /v1/wallet/:id/sign uniform across custodies.
// The richer EIP-712 Safe-transaction flow is ProposeTx (safeProposer).
func (s safeCustody) Sign(ctx context.Context, w *Wallet, digest []byte) ([]byte, error) {
	sig, _, err := s.SignWithPQ(ctx, w, digest)
	return sig, err
}

func (s safeCustody) SignWithPQ(ctx context.Context, w *Wallet, digest []byte) ([]byte, []byte, error) {
	if !s.mpc.configured() {
		return nil, nil, ErrMPCNotConfigured
	}
	if len(digest) != 32 {
		return nil, nil, fmt.Errorf("wallets: digest must be 32 bytes, got %d", len(digest))
	}
	baseRef, pqID := splitHybridRef(w.KeyRef)
	walletID, _ := splitSafeRef(baseRef)
	evmSig, err := s.mpc.sign(ctx, w.Org, walletID, evmChainID(w.Chain), digest)
	if err != nil {
		return nil, nil, err
	}
	if w.Scheme == SchemeHybrid && pqID != "" {
		_, pqSig, err := s.mpc.signScheme(ctx, w.Org, pqID, SchemePulsar, 0, digest)
		if err != nil {
			return nil, nil, err
		}
		return evmSig, pqSig, nil
	}
	return evmSig, nil, nil
}

// Rotate is a no-op: the Safe address is counterfactual (CREATE2 over the fixed
// owner set) and the owner's threshold shares are ring-managed, so both are
// invariant. Returns w.Address unchanged.
func (s safeCustody) Rotate(ctx context.Context, w *Wallet) (string, error) {
	if !s.mpc.configured() || !s.safe.configured() {
		return "", ErrMPCNotConfigured
	}
	return w.Address, nil
}

// ProposeTx proposes (and MPC-signs the EIP-712 hash of) a Safe transaction on the
// ring, satisfying the safeProposer capability. swID is the second KeyRef handle.
func (s safeCustody) ProposeTx(ctx context.Context, w *Wallet, tx SafeTx) (*SafeTxResult, error) {
	if !s.safe.configured() {
		return nil, ErrMPCNotConfigured
	}
	baseRef, _ := splitHybridRef(w.KeyRef)
	_, swID := splitSafeRef(baseRef)
	if swID == "" {
		return nil, fmt.Errorf("wallets: wallet %s has no safe smart-wallet id", w.ID)
	}
	if tx.ChainID == 0 {
		tx.ChainID = int64(evmChainID(safeChain(w.Chain)))
	}
	return s.safe.proposeSafeTx(ctx, w.Org, swID, tx)
}

// safeProposer is the OPTIONAL capability a custody backend exposes when it can
// propose (and MPC-sign) a Safe transaction. Only safeCustody implements it; the
// /v1/wallet/:id/transactions handler type-asserts for it and 400s otherwise. This is
// the "values, not places" client: the HTTP layer asks the backend whether it can
// propose, it does not switch on the Kind.
type safeProposer interface {
	ProposeTx(ctx context.Context, w *Wallet, tx SafeTx) (*SafeTxResult, error)
}

// splitSafeRef splits a KindSafe KeyRef "<mpcWalletID>|<smartWalletID>" into its
// two ring handles. A ref without the separator is treated as the MPC wallet id
// with no Safe id (Sign still works; ProposeTx fails closed).
func splitSafeRef(ref string) (mpcWalletID, smartWalletID string) {
	if before, after, ok := strings.Cut(ref, "|"); ok {
		return before, after
	}
	return ref, ""
}

// safeChain resolves the numeric EVM chain-id STRING the ring binds a Safe to
// (deploy label + EIP-712 domain). A chain-agnostic wallet defaults to the Hanzo
// L1 (36963); a wallet's Chain ("eip155:<n>" or bare decimal) overrides it.
func safeChain(chain string) string {
	if n := evmChainID(chain); n > 0 {
		return strconv.Itoa(n)
	}
	return strconv.Itoa(defaultSafeChainID)
}
