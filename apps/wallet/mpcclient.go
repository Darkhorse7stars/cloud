package wallet

// mpcclient.go is the thin typed client to the DEPLOYED luxfi/mpc ring's
// INTERNAL threshold API (github.com/luxfi/mpc cmd/mpcd/main.go):
//
//   - Native Post-Quantum ZAP (`zap+pq://<host>:9801`, preferred) and ZAP
//     (`zap://<host>:9801`) speaking the exact ZAP wire contract of
//     luxfi/mpc/pkg/api/zap_server.go (OpMPCKeygen=0x0060, OpMPCSign=0x0061,
//     status@0, JSON payload@8, objectSize=16), encrypted under ZAP-PQ-v1
//     (ML-KEM-1024 + ML-DSA-65, ProfileStrictPQ) when `zap+pq://` is configured.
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
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk"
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
	pqIdent   *handshake.Identity // lazily generated ML-DSA-65 client identity for zap+pq://
	pqPeerPin *handshake.Identity // optional pinned responder identity (tests/strict pinning)
	reqSeq    atomic.Uint32
}

func newMPCClient(nodes []string, key []byte) *mpcClient {
	return &mpcClient{
		nodes:  orderMPCNodes(nodes),
		key:    key,
		http:   &http.Client{Timeout: mpcHTTPTimeout},
		nodeID: "hanzo-cloud-wallet",
	}
}

// orderMPCNodes sorts endpoints so native `zap+pq://` nodes are preferred ahead
// of plain `zap://` and `http(s)://` fallback, preserving relative order inside
// each transport tier.
func orderMPCNodes(nodes []string) []string {
	var pqZAP, plainZAP, httpNodes []string
	for _, raw := range nodes {
		n := strings.TrimSpace(raw)
		if n == "" {
			continue
		}
		switch {
		case isPQZAPEndpoint(n):
			pqZAP = append(pqZAP, n)
		case isPlainZAPEndpoint(n):
			plainZAP = append(plainZAP, n)
		default:
			httpNodes = append(httpNodes, n)
		}
	}
	out := make([]string, 0, len(pqZAP)+len(plainZAP)+len(httpNodes))
	out = append(out, pqZAP...)
	out = append(out, plainZAP...)
	out = append(out, httpNodes...)
	return out
}

func isPQZAPEndpoint(ep string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(ep)), "zap+pq://")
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

// callZAP executes one correlated ZAP RPC against a `zap+pq://` or `zap://`
// luxfi/mpc endpoint (:9801). When `zap+pq://` is selected, the TCP socket is
// wrapped in ZAP-PQ-v1 AEAD (ML-KEM-1024 + ML-DSA-65, ProfileStrictPQ) before
// any ZAP frame is exchanged.
func (m *mpcClient) callZAP(ctx context.Context, endpoint string, opcode uint16, jsonPayload []byte, out any) error {
	addr := zapDialAddr(endpoint)
	var dialer net.Dialer
	if deadline, ok := ctx.Deadline(); ok {
		dialer.Deadline = deadline
	} else {
		dialer.Timeout = 10 * time.Second
	}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("mpc zap dial %s: %w", addr, err)
	}
	conn := rawConn
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(mpcHTTPTimeout))
	}

	if isPQZAPEndpoint(endpoint) {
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
	defer func() { _ = conn.Close() }()

	// Standard lux.network/zap NodeID handshake.
	if err := writeZAPFrame(conn, zap.EncodeNodeIDHandshake(m.nodeID)); err != nil {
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

	reqID := m.reqSeq.Add(1)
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
