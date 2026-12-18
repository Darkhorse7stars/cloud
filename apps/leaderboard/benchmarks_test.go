package leaderboard

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"lux.network/crypto/mldsa"
)

const testOfficialBinarySHA = "d8b9d12d4499b73ecc3fc646c62735520385fa27f2de2ba0acdd4bc1f743aeac" // hanzod-linux-arm64/v0.6.6

func installFakeDeviceOwner(t *testing.T, owners map[string]struct {
	org, subject, pubKey string
}) {
	t.Helper()
	prev := lookupDeviceOwner
	lookupDeviceOwner = func(_ context.Context, org, subject, deviceID string) (bool, string, error) {
		rec, ok := owners[deviceID]
		if !ok || rec.org != org || rec.subject != subject {
			return false, "", nil
		}
		return true, rec.pubKey, nil
	}
	t.Cleanup(func() { lookupDeviceOwner = prev })
}

func makeDeviceKeypair(t *testing.T) (ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	return priv, base64.RawURLEncoding.EncodeToString(pub)
}

func signBench(priv ed25519.PrivateKey, ch BenchmarkChallengeOut, deviceID, binSHA, outSHA string, totalTokens int64, tps, ttft float64) string {
	msg := benchmarkSigningMessage(ch.ChallengeID, ch.Nonce, deviceID, ch.WorkID, binSHA, outSHA, totalTokens, tps, ttft)
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, msg))
}

func TestVerifiedBenchmarkChallengeAndPoAISplit(t *testing.T) {
	app := mountApp(t)
	now := time.Unix(1_800_000_000, 0)
	prevNow := nowFn
	nowFn = func() time.Time { return now }
	t.Cleanup(func() { nowFn = prevNow })

	priv, pubB64 := makeDeviceKeypair(t)
	headers := principalHeaders("acme", "jason")
	deviceID := "dev_0123456789abcdef0123456789abcdef"
	installFakeDeviceOwner(t, map[string]struct{ org, subject, pubKey string }{
		deviceID: {org: "acme", subject: headers["X-User-Id"], pubKey: pubB64},
	})
	seedUserOptin(t, "acme/jason", "acme", "jason-thor", true)

	// 1. Default open-research allocation must be 20% (DAO default).
	code, body := doGet(t, app, "/v1/leaderboard/allocation", headers)
	if code != 200 {
		t.Fatalf("GET /allocation want 200, got %d: %s", code, body)
	}
	var alloc ResearchAllocationView
	if err := json.Unmarshal(body, &alloc); err != nil {
		t.Fatalf("decode alloc: %v", err)
	}
	if alloc.ResearchAllocationPct != 20 || alloc.ContributorPct != 80 || alloc.DAODefaultPct != 20 || alloc.Source != "dao_default" {
		t.Fatalf("unexpected default allocation: %+v", alloc)
	}

	// 2. Request a real useful open-network work challenge.
	code, body = doJSON(t, app, "POST", "/v1/leaderboard/benchmarks/challenge", headers, map[string]any{
		"work_kind": "eval",
		"model":     "zen7-coder",
		"quant":     "nvfp4",
	})
	if code != 200 {
		t.Fatalf("POST /benchmarks/challenge want 200, got %d: %s", code, body)
	}
	var ch BenchmarkChallengeOut
	if err := json.Unmarshal(body, &ch); err != nil {
		t.Fatalf("decode challenge: %v", err)
	}
	if ch.ChallengeID == "" || ch.WorkID == "" || ch.WorkKind != "eval" || ch.Nonce == "" || ch.Payload == "" || ch.MinTokens < 64 {
		t.Fatalf("invalid useful-work challenge: %+v", ch)
	}

	// Simulate real execution taking 3 seconds for 256 tokens (~85.3 tok/s).
	now = now.Add(3 * time.Second)
	sample := "Tiled GEMM FP4/FP8 swizzling checklist: align 128B cache lines, XOR bank indices on shared memory loads, use cp.async double buffering."
	sum := sha256.Sum256([]byte(sample))
	outSHA := hex.EncodeToString(sum[:])
	sig := signBench(priv, ch, deviceID, testOfficialBinarySHA, outSHA, 256, 85.3, 42.5)

	subReq := BenchmarkSubmitIn{
		ChallengeID:      ch.ChallengeID,
		Nonce:            ch.Nonce,
		DeviceID:         deviceID,
		Signature:        sig,
		BinarySHA256:     testOfficialBinarySHA,
		BinaryVersion:    "hanzod/0.6.6",
		OutputSHA256:     outSHA,
		OutputSample:     sample,
		GPUVendor:        "nvidia",
		GPUName:          "NVIDIA IGX Thor",
		GPUArch:          "sm_121",
		GPUCount:         1,
		VRAMMB:           131072,
		DriverVersion:    "580.42",
		RuntimeBackend:   "cuda",
		CPUArch:          "arm64",
		RAMGB:            128,
		OS:               "linux",
		Model:            "zen7-coder",
		Quant:            "nvfp4",
		EngineVersion:    "hanzo-engine/1.7.112",
		ContextLen:       4096,
		PrefillTokPerSec: 1840.5,
		DecodeTokPerSec:  85.3,
		TTFTMs:           42.5,
		TotalTokens:      256,
		VRAMPeakMB:       34816,
	}

	// 3. Submit signed benchmark -> 200, verified=true, trust_tier=signed_binary, 20% research split.
	code, body = doJSON(t, app, "POST", "/v1/leaderboard/benchmarks", headers, subReq)
	if code != 200 {
		t.Fatalf("POST /benchmarks want 200, got %d: %s", code, body)
	}
	var out BenchmarkSubmitOut
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode submit out: %v", err)
	}
	if !out.Submission.Verified || out.Submission.TrustTier != TrustTierSignedBinary {
		t.Fatalf("expected verified signed_binary, got verified=%v tier=%s", out.Submission.Verified, out.Submission.TrustTier)
	}
	if out.Submission.DisplayName != "jason-thor" || out.Rank != 1 {
		t.Fatalf("unexpected display/rank: %+v rank=%d", out.Submission.DisplayName, out.Rank)
	}
	if out.Receipt.GrossMicroUSD <= 0 || out.Receipt.ResearchAllocationPct != 20 {
		t.Fatalf("expected positive PoAI receipt with 20%% split: %+v", out.Receipt)
	}
	if out.Receipt.ResearchMicroUSD+out.Receipt.ContributorMicroUSD != out.Receipt.GrossMicroUSD {
		t.Fatalf("PoAI split does not conserve microUSD: %+v", out.Receipt)
	}
	if out.Receipt.ResearchMicroUSD != (out.Receipt.GrossMicroUSD*20)/100 {
		t.Fatalf("expected 20%% open-research split, got %+v", out.Receipt)
	}

	// 4. Replay of the same challenge MUST fail with 409 Conflict.
	code, body = doJSON(t, app, "POST", "/v1/leaderboard/benchmarks", headers, subReq)
	if code != 409 {
		t.Fatalf("replayed challenge want 409, got %d: %s", code, body)
	}

	// 5. Public leaderboard & shareable card work without auth and show verified entry.
	code, body = doGet(t, app, "/v1/leaderboard/benchmarks", nil)
	if code != 200 {
		t.Fatalf("GET /benchmarks want 200, got %d: %s", code, body)
	}
	var board BenchmarkBoardOut
	if err := json.Unmarshal(body, &board); err != nil {
		t.Fatalf("decode board: %v", err)
	}
	if len(board.Entries) != 1 || board.Entries[0].ID != out.Submission.ID || board.Entries[0].Rank != 1 {
		t.Fatalf("unexpected board: %+v", board)
	}

	code, body = doGet(t, app, "/v1/leaderboard/benchmarks/"+out.Submission.ID, nil)
	if code != 200 {
		t.Fatalf("GET /benchmarks/:id want 200, got %d: %s", code, body)
	}
	var card BenchmarkCardOut
	if err := json.Unmarshal(body, &card); err != nil {
		t.Fatalf("decode card: %v", err)
	}
	if card.Entry.GPUArch != "sm_121" || card.Receipt == nil || card.Receipt.ResearchAllocationPct != 20 {
		t.Fatalf("unexpected card: %+v", card)
	}

	// 6. Hardware optimization summary aggregates verified telemetry cleanly.
	code, body = doGet(t, app, "/v1/leaderboard/benchmarks/summary", nil)
	if code != 200 {
		t.Fatalf("GET /benchmarks/summary want 200, got %d: %s", code, body)
	}
	var sumOut BenchmarkSummaryOut
	if err := json.Unmarshal(body, &sumOut); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if len(sumOut.Cohorts) != 1 || sumOut.Cohorts[0].GPUArch != "sm_121" || sumOut.Cohorts[0].SampleCount != 1 || sumOut.Cohorts[0].P50DecodeTokS != 85.3 {
		t.Fatalf("unexpected hardware summary: %+v", sumOut)
	}

	// 7. Caller payouts endpoint shows settled PoAI receipts & totals.
	code, body = doGet(t, app, "/v1/leaderboard/payouts", headers)
	if code != 200 {
		t.Fatalf("GET /payouts want 200, got %d: %s", code, body)
	}
	var payouts PayoutsOut
	if err := json.Unmarshal(body, &payouts); err != nil {
		t.Fatalf("decode payouts: %v", err)
	}
	if len(payouts.Receipts) != 1 || payouts.TotalResearchMicroUSD != out.Receipt.ResearchMicroUSD || payouts.TotalContributorMicroUSD != out.Receipt.ContributorMicroUSD {
		t.Fatalf("unexpected payouts: %+v", payouts)
	}
}

func TestBenchmarkAntiTamperRejections(t *testing.T) {
	app := mountApp(t)
	now := time.Unix(1_800_000_000, 0)
	prevNow := nowFn
	nowFn = func() time.Time { return now }
	t.Cleanup(func() { nowFn = prevNow })

	priv, pubB64 := makeDeviceKeypair(t)
	otherPriv, _ := makeDeviceKeypair(t)
	headers := principalHeaders("acme", "alice")
	otherHeaders := principalHeaders("acme", "mallory")
	deviceID := "dev_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	installFakeDeviceOwner(t, map[string]struct{ org, subject, pubKey string }{
		deviceID: {org: "acme", subject: headers["X-User-Id"], pubKey: pubB64},
	})

	newChallenge := func() BenchmarkChallengeOut {
		code, body := doJSON(t, app, "POST", "/v1/leaderboard/benchmarks/challenge", headers, map[string]any{"work_kind": "inference"})
		if code != 200 {
			t.Fatalf("challenge want 200, got %d: %s", code, body)
		}
		var ch BenchmarkChallengeOut
		_ = json.Unmarshal(body, &ch)
		return ch
	}

	sample := "GQA KV cache memory = 2 * n_layers * n_kv_heads * head_dim * seq_len * bytes_per_elem."
	sum := sha256.Sum256([]byte(sample))
	outSHA := hex.EncodeToString(sum[:])

	// (a) Wall-clock tamper: 0s elapsed claiming 1000 tokens at 100 tok/s (needs >= 8.5s) -> 400.
	ch1 := newChallenge()
	sig1 := signBench(priv, ch1, deviceID, testOfficialBinarySHA, outSHA, 1000, 100.0, 20.0)
	code, body := doJSON(t, app, "POST", "/v1/leaderboard/benchmarks", headers, BenchmarkSubmitIn{
		ChallengeID: ch1.ChallengeID, Nonce: ch1.Nonce, DeviceID: deviceID, Signature: sig1,
		BinarySHA256: testOfficialBinarySHA, BinaryVersion: "hanzod/0.6.6", OutputSHA256: outSHA,
		GPUVendor: "nvidia", GPUName: "GB10", GPUArch: "sm_121", RuntimeBackend: "cuda",
		DecodeTokPerSec: 100.0, TTFTMs: 20.0, TotalTokens: 1000,
	})
	if code != 400 {
		t.Fatalf("wall-clock violation want 400, got %d: %s", code, body)
	}

	// (b) Forged Ed25519 signature (wrong private key) -> 403.
	now = now.Add(5 * time.Second)
	ch2 := newChallenge()
	now = now.Add(5 * time.Second)
	forgedSig := signBench(otherPriv, ch2, deviceID, testOfficialBinarySHA, outSHA, 128, 80.0, 30.0)
	code, body = doJSON(t, app, "POST", "/v1/leaderboard/benchmarks", headers, BenchmarkSubmitIn{
		ChallengeID: ch2.ChallengeID, Nonce: ch2.Nonce, DeviceID: deviceID, Signature: forgedSig,
		BinarySHA256: testOfficialBinarySHA, BinaryVersion: "hanzod/0.6.6", OutputSHA256: outSHA,
		GPUVendor: "nvidia", GPUName: "GB10", GPUArch: "sm_121", RuntimeBackend: "cuda",
		DecodeTokPerSec: 80.0, TTFTMs: 30.0, TotalTokens: 128,
	})
	if code != 403 {
		t.Fatalf("forged signature want 403, got %d: %s", code, body)
	}

	// (c) Cross-user device spoofing -> 403.
	code, body = doJSON(t, app, "POST", "/v1/leaderboard/benchmarks", otherHeaders, BenchmarkSubmitIn{
		ChallengeID: ch2.ChallengeID, Nonce: ch2.Nonce, DeviceID: deviceID, Signature: forgedSig,
		BinarySHA256: testOfficialBinarySHA, BinaryVersion: "hanzod/0.6.6", OutputSHA256: outSHA,
		GPUVendor: "nvidia", GPUName: "GB10", GPUArch: "sm_121", RuntimeBackend: "cuda",
		DecodeTokPerSec: 80.0, TTFTMs: 30.0, TotalTokens: 128,
	})
	if code != 403 {
		t.Fatalf("cross-user device spoofing want 403, got %d: %s", code, body)
	}

	// (d) Unknown/custom dev binary SHA -> accepted only as self_reported (verified=false), excluded from default Verified Leaderboard & 0 PoAI payout.
	ch3 := newChallenge()
	now = now.Add(4 * time.Second)
	customSHA := "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	sig3 := signBench(priv, ch3, deviceID, customSHA, outSHA, 128, 90.0, 25.0)
	code, body = doJSON(t, app, "POST", "/v1/leaderboard/benchmarks", headers, BenchmarkSubmitIn{
		ChallengeID: ch3.ChallengeID, Nonce: ch3.Nonce, DeviceID: deviceID, Signature: sig3,
		BinarySHA256: customSHA, BinaryVersion: "hanzod/dev-local", OutputSHA256: outSHA,
		GPUVendor: "nvidia", GPUName: "GB10", GPUArch: "sm_121", RuntimeBackend: "cuda",
		DecodeTokPerSec: 90.0, TTFTMs: 25.0, TotalTokens: 128,
	})
	if code != 200 {
		t.Fatalf("custom binary submit want 200 self_reported, got %d: %s", code, body)
	}
	var selfOut BenchmarkSubmitOut
	_ = json.Unmarshal(body, &selfOut)
	if selfOut.Submission.Verified || selfOut.Submission.TrustTier != TrustTierSelfReported || selfOut.Receipt.GrossMicroUSD != 0 {
		t.Fatalf("custom binary must be unverified self_reported with 0 payout, got %+v", selfOut)
	}
	// Default verified leaderboard must exclude it!
	code, body = doGet(t, app, "/v1/leaderboard/benchmarks", nil)
	var board BenchmarkBoardOut
	_ = json.Unmarshal(body, &board)
	if len(board.Entries) != 0 {
		t.Fatalf("verified leaderboard must exclude custom/unverified binary, got %d entries", len(board.Entries))
	}

	// (e) Expired challenge -> 400.
	ch4 := newChallenge()
	now = now.Add(65 * time.Second)
	sig4 := signBench(priv, ch4, deviceID, testOfficialBinarySHA, outSHA, 128, 80.0, 25.0)
	code, body = doJSON(t, app, "POST", "/v1/leaderboard/benchmarks", headers, BenchmarkSubmitIn{
		ChallengeID: ch4.ChallengeID, Nonce: ch4.Nonce, DeviceID: deviceID, Signature: sig4,
		BinarySHA256: testOfficialBinarySHA, BinaryVersion: "hanzod/0.6.6", OutputSHA256: outSHA,
		GPUVendor: "nvidia", GPUName: "GB10", GPUArch: "sm_121", RuntimeBackend: "cuda",
		DecodeTokPerSec: 80.0, TTFTMs: 25.0, TotalTokens: 128,
	})
	if code != 400 {
		t.Fatalf("expired challenge want 400, got %d: %s", code, body)
	}
}

func TestResearchAllocationUserAndDAOConfig(t *testing.T) {
	app := mountApp(t)
	userH := principalHeaders("acme", "bob")
	superH := withHeader(principalHeaders("admin", "root"), "X-User-IsAdmin", "true")

	// Non-admin cannot change DAO default -> 403.
	if code, _ := doJSON(t, app, "PUT", "/v1/admin/leaderboard/allocation/dao", userH, DAOAllocationUpdate{DAODefaultPct: 25}); code != 403 {
		t.Fatalf("non-admin DAO update want 403, got %d", code)
	}
	// SuperAdmin/DAO updates default to 25%.
	if code, body := doJSON(t, app, "PUT", "/v1/admin/leaderboard/allocation/dao", superH, DAOAllocationUpdate{DAODefaultPct: 25}); code != 200 {
		t.Fatalf("admin DAO update want 200, got %d: %s", code, body)
	}
	// User without override inherits new DAO default 25%.
	code, body := doGet(t, app, "/v1/leaderboard/allocation", userH)
	if code != 200 {
		t.Fatalf("GET allocation want 200, got %d", code)
	}
	var a ResearchAllocationView
	_ = json.Unmarshal(body, &a)
	if a.ResearchAllocationPct != 25 || a.ContributorPct != 75 || a.Source != "dao_default" {
		t.Fatalf("expected inherited 25%% DAO default, got %+v", a)
	}
	// User overrides to 35%.
	code, body = doJSON(t, app, "PUT", "/v1/leaderboard/allocation", userH, ResearchAllocationUpdate{ResearchAllocationPct: 35})
	if code != 200 {
		t.Fatalf("PUT user allocation want 200, got %d: %s", code, body)
	}
	_ = json.Unmarshal(body, &a)
	if a.ResearchAllocationPct != 35 || a.ContributorPct != 65 || a.DAODefaultPct != 25 || a.Source != "user_override" {
		t.Fatalf("expected user override 35%%, got %+v", a)
	}
}

func TestPQMLDSABenchmarkVerificationAndRejectP256(t *testing.T) {
	app := mountApp(t)
	now := time.Unix(1_800_100_000, 0)
	prevNow := nowFn
	nowFn = func() time.Time { return now }
	t.Cleanup(func() { nowFn = prevNow })

	_, edPubB64 := makeDeviceKeypair(t)
	headers := principalHeaders("acme", "pq-miner")
	deviceID := "dev_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	installFakeDeviceOwner(t, map[string]struct{ org, subject, pubKey string }{
		deviceID: {org: "acme", subject: headers["X-User-Id"], pubKey: edPubB64},
	})

	sample := "ML-DSA-65 post-quantum verified useful work payload for Blackwell sm_121 tensor kernel evaluation."
	sum := sha256.Sum256([]byte(sample))
	outSHA := hex.EncodeToString(sum[:])

	for _, tc := range []struct {
		alg  string
		mode mldsa.Mode
	}{
		{alg: SigAlgMLDSA65, mode: mldsa.MLDSA65},
		{alg: SigAlgMLDSA87, mode: mldsa.MLDSA87},
	} {
		priv, err := mldsa.GenerateKey(rand.Reader, tc.mode)
		if err != nil {
			t.Fatalf("mldsa %s keygen: %v", tc.alg, err)
		}
		pub := priv.Public().(*mldsa.PublicKey)
		pubB64 := base64.RawURLEncoding.EncodeToString(pub.Bytes())

		code, body := doJSON(t, app, "POST", "/v1/leaderboard/benchmarks/challenge", headers, map[string]any{"work_kind": "eval"})
		if code != 200 {
			t.Fatalf("challenge want 200, got %d: %s", code, body)
		}
		var ch BenchmarkChallengeOut
		_ = json.Unmarshal(body, &ch)

		now = now.Add(3 * time.Second)
		msg := benchmarkSigningMessage(ch.ChallengeID, ch.Nonce, deviceID, ch.WorkID, testOfficialBinarySHA, outSHA, 256, 120.0, 28.0)
		sigBytes, err := priv.Sign(rand.Reader, msg, nil)
		if err != nil {
			t.Fatalf("mldsa %s sign: %v", tc.alg, err)
		}
		sigB64 := base64.RawURLEncoding.EncodeToString(sigBytes)

		code, body = doJSON(t, app, "POST", "/v1/leaderboard/benchmarks", headers, BenchmarkSubmitIn{
			ChallengeID: ch.ChallengeID, Nonce: ch.Nonce, DeviceID: deviceID,
			SigAlg: tc.alg, PQPublicKey: pubB64, Signature: sigB64,
			BinarySHA256: testOfficialBinarySHA, BinaryVersion: "hanzod/0.6.8",
			OutputSHA256: outSHA, OutputSample: sample,
			GPUVendor: "nvidia", GPUName: "NVIDIA IGX Thor", GPUArch: "sm_121",
			RuntimeBackend: "cuda", CPUArch: "arm64", OS: "linux",
			Model: "zen7-coder", Quant: "nvfp4", EngineVersion: "hanzo-engine/1.7.112",
			DecodeTokPerSec: 120.0, PrefillTokPerSec: 2100.0, TTFTMs: 28.0, TotalTokens: 256,
		})
		if code != 200 {
			t.Fatalf("PQ %s submit want 200, got %d: %s", tc.alg, code, body)
		}
		var out BenchmarkSubmitOut
		_ = json.Unmarshal(body, &out)
		if !out.Submission.Verified || !out.Submission.PQSigned || out.Submission.SigAlg != tc.alg || !out.Receipt.PQSigned || out.Receipt.SigAlg != tc.alg {
			t.Fatalf("expected verified PQ receipt for %s, got sub=%+v rcpt=%+v", tc.alg, out.Submission, out.Receipt)
		}
	}

	// Legacy P-256 / ECDSA must be rejected with 400.
	code, body := doJSON(t, app, "POST", "/v1/leaderboard/benchmarks/challenge", headers, map[string]any{"work_kind": "inference"})
	if code != 200 {
		t.Fatalf("challenge want 200, got %d", code)
	}
	var ch BenchmarkChallengeOut
	_ = json.Unmarshal(body, &ch)
	now = now.Add(4 * time.Second)
	for _, bannedAlg := range []string{"p-256", "ecdsa", "secp256k1", "rsa"} {
		code, _ := doJSON(t, app, "POST", "/v1/leaderboard/benchmarks", headers, BenchmarkSubmitIn{
			ChallengeID: ch.ChallengeID, Nonce: ch.Nonce, DeviceID: deviceID,
			SigAlg: bannedAlg, Signature: "AAAA",
			BinarySHA256: testOfficialBinarySHA, OutputSHA256: outSHA,
			GPUVendor: "nvidia", GPUName: "GB10", GPUArch: "sm_121", RuntimeBackend: "cuda",
			DecodeTokPerSec: 80.0, TTFTMs: 25.0, TotalTokens: 128,
		})
		if code != 400 {
			t.Fatalf("banned sig_alg %q want 400, got %d", bannedAlg, code)
		}
	}
}
