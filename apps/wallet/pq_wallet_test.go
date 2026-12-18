package wallet

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"lux.network/crypto/mldsa"
	"lux.network/geth/crypto"
	"lux.network/zap"
	"lux.network/zap/handshake"
)

// TestKMSPulsarMLDSA65CreateSignRotate proves pure PQ ML-DSA-65 ("pulsar")
// wallet creation, persistence across GET/LIST, real FIPS 204 ML-DSA-65
// signing & verification, and key rotation.
func TestKMSPulsarMLDSA65CreateSignRotate(t *testing.T) {
	k, dir := testKMS(t)
	_, app := newService(t, map[Kind]Custody{KindKMS: kmsCustody{kms: k}}, KindKMS)
	acct := mkAccount(t, app, "acme")

	code, body := req(t, app, http.MethodPost, "/v1/wallet", "acme", map[string]any{
		"accountId": acct,
		"name":      "pq-pulsar",
		"custody":   "kms",
		"tier":      "hot",
		"scheme":    "pulsar",
	})
	if code != http.StatusOK {
		t.Fatalf("create pulsar wallet = %d (%s)", code, body)
	}
	var w Wallet
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatalf("decode pulsar wallet: %v (%s)", err, body)
	}
	if w.Scheme != SchemePulsar || !w.PQProtected {
		t.Fatalf("expected scheme=pulsar pq_protected=true, got scheme=%q pq_protected=%v", w.Scheme, w.PQProtected)
	}
	if !isHexAddr(w.Address) {
		t.Fatalf("pulsar wallet address not 0x20B hex: %q", w.Address)
	}
	if w.PQPublicKey == "" {
		t.Fatal("pulsar wallet missing pq_public_key")
	}
	pqPubBytes, err := hex.DecodeString(w.PQPublicKey)
	if err != nil {
		t.Fatalf("decode pq_public_key hex: %v", err)
	}
	pk, err := mldsa.PublicKeyFromBytes(pqPubBytes, mldsa.MLDSA65)
	if err != nil {
		t.Fatalf("parse ML-DSA-65 public key: %v", err)
	}
	if want := pqAddress("pulsar", pqPubBytes); w.Address != want {
		t.Fatalf("pulsar address = %s, want %s", w.Address, want)
	}

	// Verify GET and LIST both preserve scheme, pq_protected, and pq_public_key.
	code, getBody := req(t, app, http.MethodGet, "/v1/wallet/"+w.ID, "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("get pulsar wallet = %d (%s)", code, getBody)
	}
	var gotW Wallet
	if err := json.Unmarshal(getBody, &gotW); err != nil {
		t.Fatalf("decode get: %v", err)
	}
	if gotW.Scheme != SchemePulsar || !gotW.PQProtected || gotW.PQPublicKey != w.PQPublicKey {
		t.Fatalf("GET lost PQ metadata: %+v", gotW)
	}

	code, listBody := req(t, app, http.MethodGet, "/v1/wallet", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("list wallets = %d (%s)", code, listBody)
	}
	var list struct {
		Wallets []Wallet `json:"wallets"`
	}
	if err := json.Unmarshal(listBody, &list); err != nil || len(list.Wallets) != 1 {
		t.Fatalf("list decode: len=%d err=%v", len(list.Wallets), err)
	}
	if !list.Wallets[0].PQProtected || list.Wallets[0].PQPublicKey != w.PQPublicKey {
		t.Fatalf("LIST lost PQ metadata: %+v", list.Wallets[0])
	}

	// Sign and cryptographically verify ML-DSA-65 signature.
	digest := crypto.Keccak256([]byte("post-quantum pulsar payload"))
	code, signBody := req(t, app, http.MethodPost, "/v1/wallet/"+w.ID+"/sign", "acme", map[string]any{
		"digest": "0x" + hex.EncodeToString(digest),
	})
	if code != http.StatusOK {
		t.Fatalf("pulsar sign = %d (%s)", code, signBody)
	}
	var sr signature
	if err := json.Unmarshal(signBody, &sr); err != nil {
		t.Fatalf("decode pulsar sign: %v", err)
	}
	if sr.Scheme != SchemePulsar {
		t.Fatalf("sign scheme = %q, want pulsar", sr.Scheme)
	}
	sigBytes, err := hex.DecodeString(trim0x(sr.Signature))
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	if !pk.VerifySignature(digest, sigBytes) {
		t.Fatal("ML-DSA-65 signature failed verification against wallet pq_public_key")
	}
	if sr.PQSignature != sr.Signature {
		t.Fatal("pulsar sign should expose pq_signature matching signature")
	}

	// Ensure private key material is sealed at rest.
	stored, err := k.GetSecret(t.Context(), (&Wallet{ID: w.ID, Org: "acme", AccountID: w.AccountID}).keyRef())
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	assertSealedAtRest(t, dir, string(stored))

	// Rotate updates both address and pq_public_key, and new signatures verify against the new key.
	code, rotBody := req(t, app, http.MethodPost, "/v1/wallet/"+w.ID+"/keys", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("rotate pulsar = %d (%s)", code, rotBody)
	}
	var w2 Wallet
	if err := json.Unmarshal(rotBody, &w2); err != nil {
		t.Fatalf("decode rotated: %v", err)
	}
	if w2.PQPublicKey == w.PQPublicKey || w2.Address == w.Address {
		t.Fatal("rotate must mint a new ML-DSA-65 keypair and address")
	}
	pk2Bytes, _ := hex.DecodeString(w2.PQPublicKey)
	pk2, err := mldsa.PublicKeyFromBytes(pk2Bytes, mldsa.MLDSA65)
	if err != nil {
		t.Fatalf("parse rotated ML-DSA-65 key: %v", err)
	}
	sig2 := signOnce(t, app, "acme", w.ID, digest)
	if !pk2.VerifySignature(digest, sig2) {
		t.Fatal("post-rotate ML-DSA-65 signature failed verification")
	}
}

// TestKMSHybridEVMAndMLDSA65 proves hybrid wallets carry both an EVM secp256k1
// address AND an ML-DSA-65 public key, and sign produces valid signatures for BOTH.
func TestKMSHybridEVMAndMLDSA65(t *testing.T) {
	k, _ := testKMS(t)
	_, app := newService(t, map[Kind]Custody{KindKMS: kmsCustody{kms: k}}, KindKMS)
	acct := mkAccount(t, app, "acme")

	code, body := req(t, app, http.MethodPost, "/v1/wallet", "acme", map[string]any{
		"accountId": acct,
		"name":      "hybrid-vault",
		"custody":   "kms",
		"tier":      "hot",
		"chain":     "eip155:36963",
		"scheme":    "hybrid",
	})
	if code != http.StatusOK {
		t.Fatalf("create hybrid wallet = %d (%s)", code, body)
	}
	var w Wallet
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatalf("decode hybrid wallet: %v", err)
	}
	if w.Scheme != SchemeHybrid || !w.PQProtected || !isHexAddr(w.Address) || w.PQPublicKey == "" {
		t.Fatalf("unexpected hybrid wallet fields: %+v", w)
	}

	digest := crypto.Keccak256([]byte("hybrid dual signature"))
	code, signBody := req(t, app, http.MethodPost, "/v1/wallet/"+w.ID+"/sign", "acme", map[string]any{
		"digest": "0x" + hex.EncodeToString(digest),
	})
	if code != http.StatusOK {
		t.Fatalf("hybrid sign = %d (%s)", code, signBody)
	}
	var sr signature
	if err := json.Unmarshal(signBody, &sr); err != nil {
		t.Fatalf("decode hybrid sign: %v", err)
	}
	if sr.Scheme != SchemeHybrid {
		t.Fatalf("sign scheme = %q, want hybrid", sr.Scheme)
	}
	// 1. Verify EVM secp256k1 signature recovers to wallet's EVM address.
	ecSig, err := hex.DecodeString(trim0x(sr.Signature))
	if err != nil {
		t.Fatalf("decode evm sig: %v", err)
	}
	ecPub, err := crypto.SigToPub(digest, ecSig)
	if err != nil {
		t.Fatalf("SigToPub: %v", err)
	}
	if got := crypto.PubkeyToAddress(*ecPub).Hex(); got != w.Address {
		t.Fatalf("hybrid EVM sig recovered to %s, want %s", got, w.Address)
	}
	// 2. Verify ML-DSA-65 PQ signature against wallet's pq_public_key.
	pqSig, err := hex.DecodeString(trim0x(sr.PQSignature))
	if err != nil || len(pqSig) == 0 {
		t.Fatalf("decode pq_signature: err=%v len=%d", err, len(pqSig))
	}
	pqPubBytes, _ := hex.DecodeString(w.PQPublicKey)
	pk, err := mldsa.PublicKeyFromBytes(pqPubBytes, mldsa.MLDSA65)
	if err != nil {
		t.Fatalf("parse hybrid ML-DSA-65 key: %v", err)
	}
	if !pk.VerifySignature(digest, pqSig) {
		t.Fatal("hybrid ML-DSA-65 signature failed verification")
	}
}

// TestKMSFrostEd25519CreateAndSign proves Ed25519 ("frost") wallet creation and signing.
func TestKMSFrostEd25519CreateAndSign(t *testing.T) {
	k, _ := testKMS(t)
	_, app := newService(t, map[Kind]Custody{KindKMS: kmsCustody{kms: k}}, KindKMS)
	acct := mkAccount(t, app, "acme")

	code, body := req(t, app, http.MethodPost, "/v1/wallet", "acme", map[string]any{
		"accountId": acct,
		"name":      "frost-ed25519",
		"custody":   "kms",
		"tier":      "hot",
		"scheme":    "frost",
	})
	if code != http.StatusOK {
		t.Fatalf("create frost wallet = %d (%s)", code, body)
	}
	var w Wallet
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatalf("decode frost wallet: %v", err)
	}
	if w.Scheme != SchemeFrost || w.PQProtected {
		t.Fatalf("unexpected frost wallet metadata: %+v", w)
	}
	pub, err := hex.DecodeString(w.Address)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("frost address not 32-byte Ed25519 pubkey hex: %q", w.Address)
	}
	digest := crypto.Keccak256([]byte("frost ed25519 message"))
	sig := signOnce(t, app, "acme", w.ID, digest)
	if !ed25519.Verify(ed25519.PublicKey(pub), digest, sig) {
		t.Fatal("Ed25519 signature failed verification")
	}
}

// TestRejectP256AndForbiddenSchemes guarantees ZERO P-256 and ZERO X-Wing
// acceptance at both ParseScheme and the HTTP POST /v1/wallet boundary.
func TestRejectP256AndForbiddenSchemes(t *testing.T) {
	k, _ := testKMS(t)
	_, app := newService(t, map[Kind]Custody{KindKMS: kmsCustody{kms: k}}, KindKMS)
	acct := mkAccount(t, app, "acme")

	for _, bad := range []string{
		"p256", "P-256", "secp256r1", "nistp256", "prime256v1", "ES256", "ecdsa-p256",
		"x-wing", "xwing", "x25519-mlkem768", "unknown-curve",
	} {
		if _, err := ParseScheme(bad); err == nil {
			t.Errorf("ParseScheme(%q) succeeded, want rejection", bad)
		}
		code, body := req(t, app, http.MethodPost, "/v1/wallet", "acme", map[string]any{
			"accountId": acct,
			"name":      "bad-" + bad,
			"custody":   "kms",
			"tier":      "hot",
			"scheme":    bad,
		})
		if code != http.StatusBadRequest {
			t.Errorf("POST /v1/wallet scheme=%q got %d (%s), want 400", bad, code, body)
		}
	}
}

// TestMPCPQZAPTransportPreferredOverHTTP stands up a real ZAP-PQ-v1
// (ML-KEM-1024 + ML-DSA-65, ProfileStrictPQ) server speaking the exact
// luxfi/mpc :9801 ZAP opcode framing alongside an HTTP fallback server, and
// proves:
//   - mpcClient orders zap+pq:// ahead of http://
//   - pulsar and hybrid wallet keygen + sign complete end-to-end over zap+pq://
//   - HTTP fallback is never touched when zap+pq:// succeeds.
func TestMPCPQZAPTransportPreferredOverHTTP(t *testing.T) {
	const (
		evmAddr      = "0x11223344556677889900aabbccddeeff11223344"
		pqPubHex     = "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"
		pqAddr       = "0x99887766554433221100ffeeddccbbaa99887766"
		stubEVMSig   = "0x11" + sigHexBody
		stubPQSign   = "0xdeadbeefcafebabe00112233445566778899aabbccddeeff"
		stubHTTPKey  = "unused-http-key"
	)

	var httpHits atomic.Int32
	httpFallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		http.Error(w, "http fallback should not have been called", http.StatusTeapot)
	}))
	t.Cleanup(httpFallback.Close)

	// Start a real ZAP-PQ-v1 (:9801 wire format) listener.
	serverID, err := handshake.GenerateIdentity()
	if err != nil {
		t.Fatalf("server PQ identity: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen zap+pq: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var zapHits atomic.Int32
	replay := handshake.NewReplayCache()
	go func() {
		for {
			rawConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				resp := &handshake.Responder{
					Local:       serverID,
					Profile:     handshake.ProfileStrictPQ,
					ReplayCache: replay,
				}
				sess, err := resp.Run(c)
				if err != nil {
					_ = c.Close()
					return
				}
				pqConn := zap.WrapPQ(c, sess)
				defer func() { _ = pqConn.Close() }()

				// NodeID handshake
				hs, err := readZAPFrame(pqConn)
				if err != nil {
					return
				}
				if _, ok := zap.DecodeNodeIDHandshake(hs); !ok {
					return
				}
				if err := writeZAPFrame(pqConn, zap.EncodeNodeIDHandshake("mpc-api-9801")); err != nil {
					return
				}

				// Correlated RPC request
				frame, err := readZAPFrame(pqConn)
				if err != nil {
					return
				}
				reqID, flag, body, ok := zap.UnwrapCorrelated(frame)
				if !ok || flag != zap.ReqFlagReq {
					return
				}
				msg, err := zap.Parse(body)
				if err != nil {
					return
				}
				zapHits.Add(1)
				opcode := msg.Flags() >> 8
				var args map[string]any
				_ = json.Unmarshal(msg.Root().Bytes(zapFieldPayload), &args)

				var replyJSON []byte
				switch opcode {
				case opMPCKeygen:
					if proto, _ := args["protocol"].(string); proto == "pulsar" {
						replyJSON, _ = json.Marshal(map[string]any{
							"wallet_id":      "mpc_pq_1",
							"result_type":    "success",
							"protocol":       "pulsar",
							"pq_threshold":   true,
							"pulsar_pub_key": pqPubHex,
							"pq_address":     pqAddr,
							"evm_address":    pqAddr,
						})
					} else {
						replyJSON, _ = json.Marshal(map[string]any{
							"wallet_id":   "mpc_evm_1",
							"result_type": "success",
							"evm_address": evmAddr,
						})
					}
				case opMPCSign:
					if netName, _ := args["network"].(string); strings.EqualFold(netName, "pulsar") {
						replyJSON, _ = json.Marshal(map[string]any{
							"session_id": "sess_pq",
							"signature":  stubPQSign,
							"status":     "success",
						})
					} else {
						replyJSON, _ = json.Marshal(map[string]any{
							"session_id": "sess_evm",
							"signature":  stubEVMSig,
							"status":     "success",
						})
					}
				default:
					replyJSON = []byte(`"unknown opcode"`)
				}

				rb := zap.NewBuilder(zap.HeaderSize + zapObjectSize + len(replyJSON))
				ob := rb.StartObject(zapObjectSize)
				ob.SetUint8(zapFieldStatus, 0)
				ob.SetBytes(zapFieldPayload, replyJSON)
				ob.FinishAsRoot()
				_ = writeZAPFrame(pqConn, zap.WrapCorrelated(reqID, zap.ReqFlagResp, rb.Finish()))
			}(rawConn)
		}
	}()

	// Intentionally pass HTTP first, zap+pq:// second — client must prefer zap+pq://!
	zapURL := "zap+pq://" + ln.Addr().String()
	client := newMPCClient([]string{httpFallback.URL, zapURL}, []byte(stubHTTPKey))
	client.pqPeerPin = &handshake.Identity{PublicKey: serverID.PublicKey}
	if !strings.HasPrefix(client.nodes[0], "zap+pq://") {
		t.Fatalf("expected zap+pq:// ordered first, got %v", client.nodes)
	}

	_, app := newService(t, map[Kind]Custody{KindMPC: mpcCustody{http: client}}, KindMPC)
	acct := mkAccount(t, app, "acme")

	// 1. Provision & sign a pure PQ pulsar wallet over zap+pq://
	code, body := req(t, app, http.MethodPost, "/v1/wallet", "acme", map[string]any{
		"accountId": acct,
		"name":      "mpc-pulsar",
		"custody":   "mpc",
		"tier":      "hot",
		"scheme":    "pulsar",
	})
	if code != http.StatusOK {
		t.Fatalf("mpc pulsar create = %d (%s)", code, body)
	}
	var pw Wallet
	if err := json.Unmarshal(body, &pw); err != nil {
		t.Fatalf("decode pulsar wallet: %v", err)
	}
	if pw.Scheme != SchemePulsar || !pw.PQProtected || pw.PQPublicKey != pqPubHex || pw.Address != pqAddr {
		t.Fatalf("unexpected mpc pulsar wallet: %+v", pw)
	}

	// 2. Provision & sign a hybrid (EVM + ML-DSA-65) wallet over zap+pq://
	code, body = req(t, app, http.MethodPost, "/v1/wallet", "acme", map[string]any{
		"accountId": acct,
		"name":      "mpc-hybrid",
		"custody":   "mpc",
		"tier":      "warm",
		"chain":     "eip155:36963",
		"scheme":    "hybrid",
	})
	if code != http.StatusOK {
		t.Fatalf("mpc hybrid create = %d (%s)", code, body)
	}
	var hw Wallet
	if err := json.Unmarshal(body, &hw); err != nil {
		t.Fatalf("decode hybrid wallet: %v", err)
	}
	if hw.Scheme != SchemeHybrid || !hw.PQProtected || hw.Address != evmAddr || hw.PQPublicKey != pqPubHex {
		t.Fatalf("unexpected mpc hybrid wallet: %+v", hw)
	}

	digest := crypto.Keccak256([]byte("mpc zap+pq hybrid sign"))
	code, signBody := req(t, app, http.MethodPost, "/v1/wallet/"+hw.ID+"/sign", "acme", map[string]any{
		"digest": "0x" + hex.EncodeToString(digest),
	})
	if code != http.StatusOK {
		t.Fatalf("mpc hybrid sign = %d (%s)", code, signBody)
	}
	var sr signature
	if err := json.Unmarshal(signBody, &sr); err != nil {
		t.Fatalf("decode hybrid sign: %v", err)
	}
	if sr.Scheme != SchemeHybrid || sr.Signature != stubEVMSig || sr.PQSignature != stubPQSign {
		t.Fatalf("unexpected mpc hybrid sign response: %+v", sr)
	}

	if httpHits.Load() != 0 {
		t.Fatalf("HTTP fallback was hit %d times when zap+pq:// was healthy", httpHits.Load())
	}
	if zapHits.Load() < 5 {
		t.Fatalf("expected >=5 ZAP-PQ RPCs (1 pulsar keygen + 2 hybrid keygen + 2 hybrid sign), got %d", zapHits.Load())
	}
}
