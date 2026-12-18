package wallet

// mpcclient.go is the thin typed client to the DEPLOYED luxfi/mpc ring's
// INTERNAL threshold API (github.com/luxfi/mpc cmd/mpcd/main.go):
//
//   - Native Post-Quantum ZAP (`zap+pq://<host>:9801`, preferred) and ZAP
//     (`zap://<host>:9801`) speaking the exact ZAP wire contract of
//     luxfi/mpc/pkg/api/zap_server.go (OpMPCKeygen=0x0060, OpMPCSign=0x0061,
//     OpMPCStatus=0x0062, status@0, JSON payload@8, objectSize=16). When
//     HANZO_ZAP_TLS_CERT/KEY/CA (or HANZO_PQ_TLS_DIR) are configured, `zap+pq://`
//     dials Pure-PQ TLS 1.3 mTLS (MLKEM1024/X25519MLKEM768 + ML-DSA-65 client
//     cert, matching live mpc-node :9801). When TLS env is unset, `zap+pq://`
//     falls back to ZAP-PQ-v1 (ML-KEM-1024 + ML-DSA-65, ProfileStrictPQ).
//   - HTTP fallback (`http(s)://<host>:9800`) when configured.
//
// cloud speaks the ring's real protocol WITHOUT importing github.com/luxfi/mpc
// (which would drag chi/Postgres/HSM/webauthn into the hot binary).
//
// SURFACE. The internal API is the raw t-of-n threshold primitive; org_id is the
// tenant scope on every call:
//
//	POST /keygen {org_id, wallet_id?, curve?, protocol?}
//	   → {wallet_id, result_type, ecdsa_pub_key, eddsa_pub_key, pulsar_pub_key, evm_address, pq_address, sol_address, ...}
//	POST /sign   {org_id, wallet_id, network, protocol?, curve?, chain_id, payload_hash, idempotency_key}
//	   → {session_id, signature, status}   (200 + {status:"rejected",error} on refusal)
//	GET  /keys   → [key ...]
//
// AUTH. Every mutating HTTP route (and plaintext ZAP) requires the static
// bearer key (MPC_INTERNAL_API_KEY, sourced from KMS). `zap+pq://` additionally
// authenticates and encrypts the transport with ZAP-PQ-v1 (ML-KEM-1024 + ML-DSA-65).
//
// A nil client, no nodes, or missing credentials ⇒ fails CLOSED
// (ErrMPCNotConfigured); a signature is NEVER fabricated.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"lux.network/zap"
	"lux.network/zap/handshake"
)

const (
	// mpcHTTPTimeout bounds each cluster call. Keygen can take up to ~60s
	// (distributed CGGMP21 / Pulsar rounds), so the ceiling is generous.
	mpcHTTPTimeout = 90 * time.Second

	// Canonical luxfi/mpc ZAP opcodes (pkg/api/zap_server.go).
	opMPCKeygen uint16 = 0x0060
	opMPCSign   uint16 = 0x0061
	opMPCStatus uint16 = 0x0062

	// Pure-PQ mTLS env vars matching live mpc-node (:9801) and fleet convention.
	envMPCZAPTLSCert       = "HANZO_ZAP_TLS_CERT"
	envMPCZAPTLSKey        = "HANZO_ZAP_TLS_KEY"
	envMPCZAPTLSCA         = "HANZO_ZAP_TLS_CA"
	envMPCZAPTLSServerName = "HANZO_ZAP_TLS_SERVER_NAME"
	envMPCPQTLSDir         = "HANZO_PQ_TLS_DIR"
	meshInternalSNI        = "hanzo-pq-zap.internal"

	// Canonical luxfi/mpc ZAP object layout (status byte @0, JSON bytes @8, size 16).
	zapFieldStatus  = 0
	zapFieldPayload = 8
	zapObjectSize   = 16

	// Default ZAP port when a zap:// or zap+pq:// endpoint omits one.
	defaultMPCZAPPort = "9801"
)

// Canonical cloud→mpc internal-API routes.
const (
	pathKeygen = "/keygen"
	pathSign   = "/sign"
	pathKeys   = "/keys"
)

// mpcClient is a failover client over one or more mpc node endpoints.
// `zap+pq://` endpoints are always tried first, followed by `zap://`, then
// `http(s)://` fallback. A nil client or unconfigured transport fails closed.
type mpcClient struct {
	nodes  []string // ordered endpoints: zap+pq:// first, then zap://, then http(s)://
	key    []byte   // MPC_INTERNAL_API_KEY bearer token (from KMS)
	http   *http.Client
	nodeID string

	pqMu      sync.Mutex
	pqIdent   *handshake.Identity                                    // lazily generated ML-DSA-65 client identity for ZAP-PQ-v1 fallback
	pqPeerPin *handshake.Identity                                    // optional pinned responder identity (ZAP-PQ-v1 tests/strict pinning)
	pqTLS     *tls.Config                                            // optional explicit Pure-PQ TLS 1.3 mTLS config (tests/override)
	ztDial    func(ctx context.Context, service string) (net.Conn, error) // optional override for hanzozt DialContext in tests
	reqSeq    atomic.Uint32
}

func newMPCClient(nodes []string, key []byte) *mpcClient {
	nodeID := "hanzo-cloud-wallet"
	if pod := strings.TrimSpace(os.Getenv("CLOUD_POD_NAME")); pod != "" {
		nodeID = "hanzo-cloud-wallet-" + pod
	}
	return &mpcClient{
		nodes:  orderMPCNodes(nodes),
		key:    key,
		http:   &http.Client{Timeout: mpcHTTPTimeout},
		nodeID: nodeID,
	}
}

// orderMPCNodes sorts endpoints so native Hanzo Zero Trust (`zt://mpc`,
// `zap+pq://mpc.zt`, bare `mpc`) comes first, followed by direct `zap+pq://`,
// plain `zap://`, and `http(s)://` fallback, preserving relative order inside
// each transport tier.
func orderMPCNodes(nodes []string) []string {
	var ztZAP, pqZAP, plainZAP, httpNodes []string
	for _, raw := range nodes {
		n := strings.TrimSpace(raw)
		if n == "" {
			continue
		}
		switch {
		case isZTZAPEndpoint(n):
			ztZAP = append(ztZAP, n)
		case isPQZAPEndpoint(n):
			pqZAP = append(pqZAP, n)
		case isPlainZAPEndpoint(n):
			plainZAP = append(plainZAP, n)
		default:
			httpNodes = append(httpNodes, n)
		}
	}
	out := make([]string, 0, len(ztZAP)+len(pqZAP)+len(plainZAP)+len(httpNodes))
	out = append(out, ztZAP...)
	out = append(out, pqZAP...)
	out = append(out, plainZAP...)
	out = append(out, httpNodes...)
	return out
}

// ztMPCServiceName resolves a Hanzo Zero Trust logical service name from an MPC
// endpoint: "zt://mpc", "zap+pq+zt://mpc", "zap+pq://mpc.zt", "mpc.zt", or a
// bare logical service label like "mpc".
func ztMPCServiceName(ep string) (string, bool) {
	if svc, ok := cloudzt.ServiceName(ep); ok {
		return svc, true
	}
	if svc, ok := cloudzt.ParseLogicalService(ep); ok {
		return svc, true
	}
	return "", false
}

func isZTZAPEndpoint(ep string) bool {
	_, ok := ztMPCServiceName(ep)
	return ok
}

func isPQZAPEndpoint(ep string) bool {
	if isZTZAPEndpoint(ep) {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(ep))
	return strings.HasPrefix(lower, "zap+pq://") || strings.HasPrefix(lower, "zap+tls://")
}

func isPlainZAPEndpoint(ep string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(ep)), "zap://")
}

func isZAPEndpoint(ep string) bool {
	return isPQZAPEndpoint(ep) || isPlainZAPEndpoint(ep)
}

func zapDialAddr(ep string) string {
	s := strings.TrimSpace(ep)
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "zap+pq://"):
		s = s[len("zap+pq://"):]
	case strings.HasPrefix(lower, "zap+tls://"):
		s = s[len("zap+tls://"):]
	case strings.HasPrefix(lower, "zap://"):
		s = s[len("zap://"):]
	}
	s = strings.TrimRight(s, "/")
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	if _, _, err := net.SplitHostPort(s); err != nil {
		return net.JoinHostPort(s, defaultMPCZAPPort)
	}
	return s
}

// configured reports whether at least one usable transport is wired.
// Plaintext HTTP and plain `zap://` require the KMS bearer key; `zap+pq://`
// authenticates via ZAP-PQ-v1 (ML-KEM-1024 + ML-DSA-65) and also carries the
// bearer key when present.
func (m *mpcClient) configured() bool {
	if m == nil || len(m.nodes) == 0 {
		return false
	}
	if len(m.key) > 0 {
		return true
	}
	for _, n := range m.nodes {
		if isPQZAPEndpoint(n) {
			return true
		}
	}
	return false
}

// ── typed operations (the ring's internal threshold contract) ────────────────

// keygenResult holds the ring's keygen outputs for one wallet scheme.
type keygenResult struct {
	WalletID    string
	Address     string
	PQPublicKey string
}

// keygen → classical EVM secp256k1 keygen (backward-compatible helper).
func (m *mpcClient) keygen(ctx context.Context, org, walletID string) (string, string, error) {
	res, err := m.keygenScheme(ctx, org, walletID, SchemeSecp256k1)
	if err != nil {
		return "", "", err
	}
	return res.WalletID, res.Address, nil
}

// keygenScheme provisions threshold key material on the ring for the requested
// Scheme:
//   - pulsar    → protocol="pulsar", curve="pulsar-m-65" (FIPS 204 ML-DSA-65)
//   - frost     → curve="frost" (Ed25519)
//   - secp256k1 → classical EVM CGGMP21
//   - hybrid    → paired secp256k1 EVM key + pulsar ML-DSA-65 PQ key
func (m *mpcClient) keygenScheme(ctx context.Context, org, walletID string, scheme Scheme) (*keygenResult, error) {
	if scheme == "" {
		scheme = SchemeSecp256k1
	}
	if scheme == SchemeHybrid {
		evmRes, err := m.keygenSingle(ctx, org, walletID, SchemeSecp256k1)
		if err != nil {
			return nil, fmt.Errorf("mpc hybrid evm keygen: %w", err)
		}
		pqWalletID := ""
		if walletID != "" {
			pqWalletID = walletID + "-pq"
		}
		pqRes, err := m.keygenSingle(ctx, org, pqWalletID, SchemePulsar)
		if err != nil {
			return nil, fmt.Errorf("mpc hybrid pulsar keygen: %w", err)
		}
		return &keygenResult{
			WalletID:    joinHybridRef(evmRes.WalletID, pqRes.WalletID),
			Address:     evmRes.Address,
			PQPublicKey: pqRes.PQPublicKey,
		}, nil
	}
	return m.keygenSingle(ctx, org, walletID, scheme)
}

func (m *mpcClient) keygenSingle(ctx context.Context, org, walletID string, scheme Scheme) (*keygenResult, error) {
	body := map[string]any{"org_id": org}
	if walletID != "" {
		body["wallet_id"] = walletID
	}
	switch scheme {
	case SchemePulsar:
		body["protocol"] = "pulsar"
		body["curve"] = "pulsar-m-65"
	case SchemeFrost:
		body["curve"] = "frost"
	case SchemeSecp256k1:
		// Omit curve/protocol so legacy stubs and default CGGMP21 rings behave identically.
	default:
		return nil, fmt.Errorf("%w: %q", ErrInvalidScheme, scheme)
	}

	var resp keygenResp
	if err := m.doOp(ctx, opMPCKeygen, http.MethodPost, pathKeygen, body, &resp); err != nil {
		return nil, err
	}
	if resp.ResultType != "" && !strings.EqualFold(resp.ResultType, "success") {
		return nil, fmt.Errorf("mpc: keygen %s: %s", resp.ResultType, resp.Error)
	}
	if resp.WalletID == "" {
		return nil, fmt.Errorf("mpc: keygen returned no wallet id")
	}

	switch scheme {
	case SchemePulsar:
		pqPub := strings.TrimSpace(resp.PulsarPubKey)
		if pqPub == "" {
			pqPub = strings.TrimSpace(resp.PQPublicKey)
		}
		if pqPub == "" {
			return nil, fmt.Errorf("mpc: pulsar keygen returned no ML-DSA-65 public key")
		}
		addr := strings.TrimSpace(resp.PQAddress)
		if addr == "" {
			addr = strings.TrimSpace(resp.EVMAddress)
		}
		if addr == "" {
			if raw, err := hex.DecodeString(trim0x(pqPub)); err == nil && len(raw) > 0 {
				addr = pqAddress("pulsar", raw)
			}
		}
		if addr == "" {
			return nil, fmt.Errorf("mpc: pulsar keygen returned no address")
		}
		return &keygenResult{
			WalletID:    resp.WalletID,
			Address:     addr,
			PQPublicKey: trim0x(pqPub),
		}, nil

	case SchemeFrost:
		addr := strings.TrimSpace(resp.SolAddress)
		if addr == "" {
			addr = strings.TrimSpace(resp.TonAddress)
		}
		if addr == "" {
			addr = strings.TrimSpace(resp.EDDSAPubKey)
		}
		if addr == "" {
			return nil, fmt.Errorf("mpc: frost keygen returned no Ed25519 address or public key")
		}
		return &keygenResult{
			WalletID: resp.WalletID,
			Address:  addr,
		}, nil

	default:
		if resp.EVMAddress == "" {
			return nil, fmt.Errorf("mpc: keygen returned no wallet id/address")
		}
		return &keygenResult{
			WalletID: resp.WalletID,
			Address:  resp.EVMAddress,
		}, nil
	}
}

// sign → classical EVM secp256k1 sign (backward-compatible helper).
func (m *mpcClient) sign(ctx context.Context, org, walletID string, chainID int, digest []byte) ([]byte, error) {
	sig, _, err := m.signScheme(ctx, org, walletID, SchemeSecp256k1, chainID, digest)
	return sig, err
}

// signScheme signs digest through the ring according to the wallet's Scheme.
//   - pulsar    → network="pulsar", protocol="pulsar" (returns ML-DSA-65 sig as both sig and pqSig)
//   - frost     → network="sol", curve="frost" (Ed25519)
//   - secp256k1 → network="evm"
//   - hybrid    → signs EVM digest with classical handle AND Pulsar ML-DSA-65 with PQ handle
func (m *mpcClient) signScheme(ctx context.Context, org, keyRef string, scheme Scheme, chainID int, digest []byte) (sig, pqSig []byte, err error) {
	if keyRef == "" {
		return nil, nil, fmt.Errorf("mpc: sign requires a wallet id")
	}
	if len(digest) != 32 {
		return nil, nil, fmt.Errorf("mpc: sign requires a 32-byte digest, got %d", len(digest))
	}
	if scheme == "" {
		scheme = SchemeSecp256k1
	}

	if scheme == SchemeHybrid {
		evmID, pqID := splitHybridRef(keyRef)
		if evmID == "" || pqID == "" {
			return nil, nil, fmt.Errorf("mpc: hybrid wallet missing classical or PQ key handle")
		}
		evmSig, err := m.signSingle(ctx, org, evmID, SchemeSecp256k1, chainID, digest)
		if err != nil {
			return nil, nil, fmt.Errorf("mpc hybrid evm sign: %w", err)
		}
		pqS, err := m.signSingle(ctx, org, pqID, SchemePulsar, 0, digest)
		if err != nil {
			return nil, nil, fmt.Errorf("mpc hybrid pulsar sign: %w", err)
		}
		return evmSig, pqS, nil
	}

	s, err := m.signSingle(ctx, org, keyRef, scheme, chainID, digest)
	if err != nil {
		return nil, nil, err
	}
	if scheme == SchemePulsar {
		return s, s, nil
	}
	return s, nil, nil
}

func (m *mpcClient) signSingle(ctx context.Context, org, walletID string, scheme Scheme, chainID int, digest []byte) ([]byte, error) {
	hexHash := hex.EncodeToString(digest)
	body := map[string]any{
		"org_id":          org,
		"wallet_id":       walletID,
		"chain_id":        chainID,
		"payload_hash":    hexHash,
		"idempotency_key": idempotencyKey(org, walletID, string(scheme)+":"+hexHash),
	}
	switch scheme {
	case SchemePulsar:
		body["network"] = "pulsar"
		body["protocol"] = "pulsar"
	case SchemeFrost:
		body["network"] = "sol"
		body["curve"] = "frost"
	case SchemeSecp256k1:
		body["network"] = "evm"
		// Preserve exact idempotency key derivation for existing secp256k1 callers.
		body["idempotency_key"] = idempotencyKey(org, walletID, hexHash)
	default:
		return nil, fmt.Errorf("%w: %q", ErrInvalidScheme, scheme)
	}

	var resp signResp
	if err := m.doOp(ctx, opMPCSign, http.MethodPost, pathSign, body, &resp); err != nil {
		return nil, err
	}
	// The ring returns 200 with status "rejected" + error on a sign refusal
	// (timeout / protocol error) — surface it rather than decode an empty sig.
	if resp.Status != "" && !strings.EqualFold(resp.Status, "success") && !strings.EqualFold(resp.Status, "signed") {
		return nil, fmt.Errorf("mpc: sign %s: %s", resp.Status, resp.Error)
	}
	return decodeSig(resp.Signature)
}

// keygenResp / signResp mirror the ring's internal-API JSON (classical + PQ).
type keygenResp struct {
	WalletID     string `json:"wallet_id"`
	ResultType   string `json:"result_type"`
	Protocol     string `json:"protocol"`
	PQThreshold  bool   `json:"pq_threshold"`
	EVMAddress   string `json:"evm_address"`
	PQAddress    string `json:"pq_address"`
	SolAddress   string `json:"sol_address"`
	TonAddress   string `json:"ton_address"`
	ECDSAPubKey  string `json:"ecdsa_pub_key"`
	EDDSAPubKey  string `json:"eddsa_pub_key"`
	PulsarPubKey string `json:"pulsar_pub_key"`
	PQPublicKey  string `json:"pq_public_key"`
	Error        string `json:"error"`
}

type signResp struct {
	SessionID string `json:"session_id"`
	Signature string `json:"signature"`
	Status    string `json:"status"`
	Error     string `json:"error"`
}

// idempotencyKey is a deterministic, org-scoped key for one (wallet, digest)
// sign — identical retries collapse to one threshold round (the ring caches on
// this key). Distinct digests never collide.
func idempotencyKey(org, walletID, hexHash string) string {
	h := sha256.Sum256([]byte(org + "|" + walletID + "|" + hexHash))
	return hex.EncodeToString(h[:])
}

// decodeSig parses a hex (optionally 0x-prefixed) signature into bytes.
func decodeSig(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("mpc: empty signature in response")
	}
	b, err := hex.DecodeString(trim0x(s))
	if err != nil {
		return nil, fmt.Errorf("mpc: signature not hex: %w", err)
	}
	return b, nil
}

// ── transport (ZAP-PQ preferred, ZAP plain, HTTP fallback) ───────────────────

// do keeps the HTTP helper contract for direct callers and credential-scrub tests.
func (m *mpcClient) do(ctx context.Context, method, path string, reqBody, out any) error {
	return m.doOp(ctx, 0, method, path, reqBody, out)
}

// doOp dispatches over ordered nodes: `zap+pq://` first, then `zap://`, then
// `http(s)://` fallback. Failover advances to the next node on transport or
// upstream errors.
func (m *mpcClient) doOp(ctx context.Context, zapOpcode uint16, method, path string, reqBody, out any) error {
	if !m.configured() {
		return ErrMPCNotConfigured
	}
	var payload []byte
	if reqBody != nil {
		var err error
		if payload, err = json.Marshal(reqBody); err != nil {
			return fmt.Errorf("mpc: marshal request: %w", err)
		}
	}
	var lastErr error
	for _, node := range m.nodes {
		if isZAPEndpoint(node) {
			if zapOpcode == 0 {
				continue
			}
			if !isPQZAPEndpoint(node) && len(m.key) == 0 {
				lastErr = ErrMPCNotConfigured
				continue
			}
			err := m.callZAP(ctx, node, zapOpcode, payload, out)
			if err != nil {
				lastErr = err
				continue
			}
			return nil
		}
		if len(m.key) == 0 {
			lastErr = ErrMPCNotConfigured
			continue
		}
		if err := m.callHTTP(ctx, node, method, path, payload, out); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if lastErr == nil {
		return ErrMPCNotConfigured
	}
	return fmt.Errorf("mpc request failed: %w", lastErr)
}

func (m *mpcClient) callHTTP(ctx context.Context, node, method, path string, payload []byte, out any) error {
	u := strings.TrimRight(node, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(m.key))
	resp, err := m.http.Do(req)
	if err != nil {
		return err
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Relayed to the caller by custodyHTTPError; scrubbed at the producer for
		// the reason safeClient states.
		return fmt.Errorf("mpc %s %s: status %d: %s", method, path, resp.StatusCode, cloud.ScrubText(strings.TrimSpace(string(respBody))))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("mpc %s %s: decode response: %w", method, path, err)
	}
	return nil
}

// status queries the MPC ring's live cluster status over ZAP (OpMPCStatus=0x0062).
func (m *mpcClient) status(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	if err := m.doOp(ctx, opMPCStatus, http.MethodGet, "/status", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// callZAP executes one correlated ZAP RPC against a `zap+pq://` or `zap://`
// luxfi/mpc endpoint (:9801). When `zap+pq://` is selected and Pure-PQ mTLS
// certificates are configured (HANZO_ZAP_TLS_CERT/KEY/CA, HANZO_PQ_TLS_DIR, or
// m.pqTLS), the TCP socket is upgraded to Pure-PQ TLS 1.3 mTLS
// (MLKEM1024/X25519MLKEM768 + ML-DSA-65 client certificate) matching live
// mpc-node :9801. Only when no TLS config is present does it fall back to
// ZAP-PQ-v1 AEAD (WrapPQ).
func (m *mpcClient) dialZT(ctx context.Context, service string) (net.Conn, error) {
	if m.ztDial != nil {
		return m.ztDial(ctx, service)
	}
	return cloudzt.DialContext(ctx, service)
}

func (m *mpcClient) callZAP(ctx context.Context, endpoint string, opcode uint16, jsonPayload []byte, out any) error {
	var (
		rawConn  net.Conn
		err      error
		addr     string
		dialHost string
	)
	if svc, ok := ztMPCServiceName(endpoint); ok {
		addr = "zt://" + svc
		dialHost = svc + cloudzt.Suffix
		dialCtx := ctx
		var cancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			dialCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
		}
		rawConn, err = m.dialZT(dialCtx, svc)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			return fmt.Errorf("mpc zt dial %s: %w", svc, err)
		}
	} else {
		addr = zapDialAddr(endpoint)
		dialHost, _, _ = net.SplitHostPort(addr)
		var dialer net.Dialer
		if deadline, ok := ctx.Deadline(); ok {
			dialer.Deadline = deadline
		} else {
			dialer.Timeout = 10 * time.Second
		}
		rawConn, err = dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("mpc zap dial %s: %w", addr, err)
		}
	}
	conn := rawConn
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(mpcHTTPTimeout))
	}

	if isPQZAPEndpoint(endpoint) {
		tlsCfg, err := m.resolvePQTLS(dialHost)
		if err != nil {
			_ = rawConn.Close()
			return fmt.Errorf("mpc zap+pq tls config: %w", err)
		}
		if tlsCfg != nil {
			tlsConn := tls.Client(rawConn, tlsCfg)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = rawConn.Close()
				return fmt.Errorf("mpc zap+pq tls handshake %s: %w", addr, err)
			}
			st := tlsConn.ConnectionState()
			if st.Version != tls.VersionTLS13 || (st.CurveID != tls.MLKEM1024 && st.CurveID != tls.X25519MLKEM768) {
				_ = tlsConn.Close()
				return fmt.Errorf("mpc zap+pq tls %s: non-PQ session version=0x%04x curve=%v", addr, st.Version, st.CurveID)
			}
			conn = tlsConn
		} else {
			id, err := m.localPQIdentity()
			if err != nil {
				_ = rawConn.Close()
				return fmt.Errorf("mpc zap+pq identity: %w", err)
			}
			init := &handshake.Initiator{
				Local:    id,
				Expected: m.pqPeerPin,
				Profile:  handshake.ProfileStrictPQ,
			}
			sess, err := init.Run(rawConn)
			if err != nil {
				_ = rawConn.Close()
				return fmt.Errorf("mpc zap+pq handshake %s: %w", addr, err)
			}
			conn = zap.WrapPQ(rawConn, sess)
		}
	}
	defer func() { _ = conn.Close() }()

	// Standard lux.network/zap NodeID handshake. Include a monotonic sequence
	// suffix so concurrent calls and multi-replica cloud pods never collide on
	// zap.Node's duplicate-peerID map.
	reqID := m.reqSeq.Add(1)
	peerID := fmt.Sprintf("%s-%d", m.nodeID, reqID)
	if err := writeZAPFrame(conn, zap.EncodeNodeIDHandshake(peerID)); err != nil {
		return fmt.Errorf("mpc zap handshake write: %w", err)
	}
	hsResp, err := readZAPFrame(conn)
	if err != nil {
		return fmt.Errorf("mpc zap handshake read: %w", err)
	}
	if _, ok := zap.DecodeNodeIDHandshake(hsResp); !ok {
		return fmt.Errorf("mpc zap invalid peer handshake from %s", addr)
	}

	// Build request message matching luxfi/mpc/pkg/api/zap_server.go:
	// opcode rides in the upper 8 bits of Flags (Node dispatches msg.Flags() >> 8).
	b := zap.NewBuilder(zap.HeaderSize + zapObjectSize + len(jsonPayload))
	ob := b.StartObject(zapObjectSize)
	ob.SetUint8(zapFieldStatus, 0)
	if len(jsonPayload) > 0 {
		ob.SetBytes(zapFieldPayload, jsonPayload)
	}
	ob.FinishAsRoot()
	reqBytes := b.FinishWithFlags(opcode << 8)

	if err := writeZAPFrame(conn, zap.WrapCorrelated(reqID, zap.ReqFlagReq, reqBytes)); err != nil {
		return fmt.Errorf("mpc zap send op 0x%04x: %w", opcode, err)
	}

	respFrame, err := readZAPFrame(conn)
	if err != nil {
		return fmt.Errorf("mpc zap recv op 0x%04x: %w", opcode, err)
	}
	gotID, flag, body, ok := zap.UnwrapCorrelated(respFrame)
	if !ok || flag != zap.ReqFlagResp || gotID != reqID {
		return fmt.Errorf("mpc zap unexpected response correlation (ok=%v flag=%d id=%d want=%d)", ok, flag, gotID, reqID)
	}
	reply, err := zap.Parse(body)
	if err != nil {
		return fmt.Errorf("mpc zap parse reply: %w", err)
	}
	status := reply.Root().Uint8(zapFieldStatus)
	replyBytes := reply.Root().Bytes(zapFieldPayload)
	if status != 0 {
		return fmt.Errorf("mpc zap op 0x%04x: status %d: %s", opcode, status, cloud.ScrubText(strings.TrimSpace(string(replyBytes))))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(replyBytes, out); err != nil {
		return fmt.Errorf("mpc zap op 0x%04x: decode response: %w", opcode, err)
	}
	return nil
}

func (m *mpcClient) resolvePQTLS(dialHost string) (*tls.Config, error) {
	if m.pqTLS != nil {
		cfg := m.pqTLS.Clone()
		if cfg.ServerName == "" && dialHost != "" {
			cfg.ServerName = dialHost
		}
		return cfg, nil
	}
	return loadMPCZAPClientTLS(dialHost)
}

// loadMPCZAPClientTLS builds a Pure-PQ TLS 1.3 mTLS client *tls.Config from
// HANZO_ZAP_TLS_CERT, HANZO_ZAP_TLS_KEY, and HANZO_ZAP_TLS_CA (falling back to
// HANZO_PQ_TLS_DIR/{tls.crt,tls.key,ca.crt}). Returns (nil, nil) only when all
// env vars are unset; partial configuration fails closed.
func loadMPCZAPClientTLS(dialHost string) (*tls.Config, error) {
	certFile := strings.TrimSpace(os.Getenv(envMPCZAPTLSCert))
	keyFile := strings.TrimSpace(os.Getenv(envMPCZAPTLSKey))
	caFile := strings.TrimSpace(os.Getenv(envMPCZAPTLSCA))

	if dir := strings.TrimSpace(os.Getenv(envMPCPQTLSDir)); dir != "" {
		if certFile == "" {
			certFile = filepath.Join(dir, "tls.crt")
		}
		if keyFile == "" {
			keyFile = filepath.Join(dir, "tls.key")
		}
		if caFile == "" {
			caFile = filepath.Join(dir, "ca.crt")
		}
	}

	if certFile == "" && keyFile == "" && caFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, fmt.Errorf(
			"partial PQ mTLS config (%s=%t %s=%t %s=%t): all three are required",
			envMPCZAPTLSCert, certFile != "",
			envMPCZAPTLSKey, keyFile != "",
			envMPCZAPTLSCA, caFile != "",
		)
	}

	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load PQ mTLS keypair (%s, %s): %w", certFile, keyFile, err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read PQ mTLS CA %s: %w", caFile, err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no certificates parsed from PQ mTLS CA %s", caFile)
	}

	serverName := strings.TrimSpace(os.Getenv(envMPCZAPTLSServerName))
	if serverName == "" {
		serverName = resolveMPCZAPServerName(dialHost, cert)
	}

	return &tls.Config{
		Certificates:           []tls.Certificate{cert},
		RootCAs:                caPool,
		ServerName:             serverName,
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
		CurvePreferences:       []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.Version != tls.VersionTLS13 {
				return fmt.Errorf("mpc pq-mtls: negotiated TLS version 0x%04x, want TLS 1.3", cs.Version)
			}
			if cs.CurveID != tls.MLKEM1024 && cs.CurveID != tls.X25519MLKEM768 {
				return fmt.Errorf("mpc pq-mtls: negotiated non-PQ curve %v, want MLKEM1024 or X25519MLKEM768", cs.CurveID)
			}
			return nil
		},
	}, nil
}

// resolveMPCZAPServerName selects the TLS SNI/verification hostname. Cross-
// namespace cluster services (e.g. mpc-api-svc.hanzo-mpc.svc.cluster.local) and
// Hanzo Zero Trust logical services (e.g. mpc.zt / mpc) sharing the internal
// hanzo-pq-zap.internal ML-DSA-65 mesh cert verify against hanzo-pq-zap.internal
// when our mesh cert carries that CN and dialHost is not covered by *.hanzo.svc*.
func resolveMPCZAPServerName(dialHost string, cert tls.Certificate) string {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(dialHost), "."))
	if h == "" {
		return ""
	}
	isCrossNamespaceSvc := (strings.HasSuffix(h, ".svc.cluster.local") || strings.HasSuffix(h, ".svc")) &&
		!strings.HasSuffix(h, ".hanzo.svc.cluster.local") &&
		!strings.HasSuffix(h, ".hanzo.svc")
	isMeshLogical := cloudzt.IsHost(h) || !strings.Contains(h, ".")
	if (isCrossNamespaceSvc || isMeshLogical) && len(cert.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(cert.Certificate[0]); err == nil && leaf.Subject.CommonName == meshInternalSNI {
			return meshInternalSNI
		}
	}
	return dialHost
}

func (m *mpcClient) localPQIdentity() (*handshake.Identity, error) {
	m.pqMu.Lock()
	defer m.pqMu.Unlock()
	if m.pqIdent != nil {
		return m.pqIdent, nil
	}
	id, err := handshake.GenerateIdentity()
	if err != nil {
		return nil, err
	}
	m.pqIdent = id
	return id, nil
}

func writeZAPFrame(w io.Writer, data []byte) error {
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(data)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	_, err := w.Write(data)
	return err
}

func readZAPFrame(r io.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(lenBuf[:])
	if n > 16*1024*1024 {
		return nil, fmt.Errorf("zap frame too large: %d bytes", n)
	}
	buf := make([]byte, n)
	if n == 0 {
		return buf, nil
	}
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// trim0x strips a leading 0x/0X.
func trim0x(s string) string {
	if len(s) >= 2 && (s[:2] == "0x" || s[:2] == "0X") {
		return s[2:]
	}
	return s
}
