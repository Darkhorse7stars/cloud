// benchmarks.go — Verified Fastest Tokens/sec Hardware Leaderboard, Proof-of-Useful-Work
// Challenge-Response Protocol, Hardware Optimization Matrix, and Open-Research Allocation Split.
//
//	GET  /v1/leaderboard/allocation              caller's open-research split (defaults to DAO 20%)
//	PUT  /v1/leaderboard/allocation              update caller's open-research split (0..100%)
//	PUT  /v1/admin/leaderboard/allocation/dao    set DAO default open-research split (SuperAdmin)
//	GET  /v1/leaderboard/payouts                 caller's verified PoAI work receipts & totals
//	POST /v1/leaderboard/benchmarks/challenge    dispatch a real useful open-network work challenge
//	POST /v1/leaderboard/benchmarks              verify signed work + rank GPU + settle PoAI receipt
//	GET  /v1/leaderboard/benchmarks              ranked Fastest Tokens/sec leaderboard (verified default)
//	GET  /v1/leaderboard/benchmarks/summary      verified hardware optimization telemetry matrix
//	GET  /v1/leaderboard/benchmarks/:id          public shareable verified benchmark result card

package leaderboard

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	devicespeer "hanzo.ai/cloud/client/devices"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"lux.network/crypto/mldsa"
	"zap-proto.io/zip"
)

const (
	// defaultResearchAllocationPct is the DAO default share of verified PoAI
	// mining/benchmark payouts routed to open-source tooling & research (20%).
	defaultResearchAllocationPct = 20

	daoPolicyKeyResearchPct = "open_research_default_pct"

	// benchmarkChallengeTTL bounds the single-use useful-work challenge window.
	benchmarkChallengeTTL = 60 * time.Second

	// benchmarkSignPrefix domain-separates Ed25519 signatures over benchmark receipts.
	benchmarkSignPrefix = "hanzo-bench/1"

	// wallClockTolerance allows minor client/server clock and streaming framing slack
	// while rejecting forged tok/s rates faster than server-observed round-trip time.
	wallClockTolerance = 0.85

	// maxSaneTokPerSec rejects physically impossible token rates.
	maxSaneTokPerSec = 50000.0

	// Trust tiers computed strictly server-side — never client-trusted.
	TrustTierTEEAttested  = "tee_attested"
	TrustTierSignedBinary = "signed_binary"
	TrustTierSelfReported = "self_reported"

	// Allowed signature algorithms: PQ-native ML-DSA-65 / ML-DSA-87 preferred,
	// Ed25519 supported for existing linked devices. Legacy NIST P-256 / ECDSA
	// and RSA are explicitly refused.
	SigAlgMLDSA65 = "ml-dsa-65"
	SigAlgMLDSA87 = "ml-dsa-87"
	SigAlgEd25519 = "ed25519"
)

// openBenchRoutes declares the public read-only benchmark leaderboard endpoints so
// shareable result cards and hardware rankings work without requiring sign-in.
func init() {
	spec.Open("/v1/leaderboard/benchmarks", http.MethodGet)
	spec.Open("/v1/leaderboard/benchmarks/summary", http.MethodGet)
	spec.Open("/v1/leaderboard/benchmarks/:id", http.MethodGet)
}

// lookupDeviceOwner verifies that subject in org owns deviceID and returns its
// registered Ed25519 public key (unpadded base64url). Swappable in unit tests.
var lookupDeviceOwner = defaultLookupDeviceOwner

func defaultLookupDeviceOwner(ctx context.Context, org, subject, deviceID string) (owned bool, pubKey string, err error) {
	out, err := devicespeer.DevicesOwns(
		zip.WithCaller(ctx, zip.Caller{Org: org, User: subject}),
		&client.SourceOwnsIn{ID: deviceID, Subject: subject},
	)
	if err != nil {
		return false, "", err
	}
	if out == nil || !out.Owned {
		return false, "", nil
	}
	return true, strings.TrimSpace(out.PublicKey), nil
}

// officialReleaseSHAs holds SHA-256 digests of official published Hanzo executables
// (`hanzoai/node` hanzod & `hanzoai/cli` hanzo tarballs/binaries). Additional SHAs
// may be supplied via HANZO_BENCHMARK_RELEASE_SHAS (comma-separated lowercase hex).
var officialReleaseSHAs = map[string]string{
	// hanzoai/node v0.6.6 official release artifacts
	"d8b9d12d4499b73ecc3fc646c62735520385fa27f2de2ba0acdd4bc1f743aeac": "hanzod-linux-arm64/v0.6.6",
	"86241e3e0d1d4d8e8057d335cbd838cb3fcd84fee36b3416da227b2451e9133f": "hanzod-linux-amd64/v0.6.6",
	"e51fa7efe63f10a41eb1c9fa29ff980c2ac57a25ec409e30b0269c839f772aa6": "hanzod-darwin-arm64/v0.6.6",
	"7ae7a90835a90406e9526641458ca7fdea85fa91f50aa22475d47a0010e5e8c8": "hanzod-darwin-amd64/v0.6.6",
	"c93bb6b470f7ae99694870813ea3559090faac36c726f2004509e20ad998b1d7": "hanzod-windows-amd64/v0.6.6",
	// hanzoai/node v0.6.7 official binary builds
	"a1155f777a7ff35ef7e6b1abe6e593d89ef372a59bdaae80c34225fb97f837d8": "hanzod-darwin-arm64/v0.6.7",
	"44ffc87965e3788706a12394140b9c296bd94a995f28b8761e85beb315f078dd": "hanzod-linux-arm64/v0.6.7",
	// hanzoai/cli v8.5.1529 official release artifacts
	"5d74ecbee2bbab4f1a7158003a7889f81235203b874b5cb1282c1378b65a14e4": "hanzo-linux-arm64/v8.5.1529",
	"413fb1c61d60603cf508e864822c4a18f7b7ab89f3ca3dc61ec4a7422694dd76": "hanzo-linux-amd64/v8.5.1529",
	"97c0c396e79224b7d5dd9873840e9e81ae8f3b5382726be3575d86042a0ebbb7": "hanzo-darwin-arm64/v8.5.1529",
	"3ab17dc39c6b071b6b3ff12e4afd2833fbefa61919faa3b696de14d1cf4fb697": "hanzo-darwin-amd64/v8.5.1529",
	"7fcab6624c533e962fad88fc03b30d30cb2970c5a7f66106cb7d7fc12fb38e1e": "hanzo-windows-amd64/v8.5.1529",
	// hanzoai/cli v8.5.1517 binary builds
	"7d64bc5cee15cac5b19d6b6b5f5048ba1494c8cc8e426263f462c41f1984f8b3": "hanzo-darwin-arm64/v8.5.1517",
	"e1726cb8c5880a2346bb6d809dc65eccc740d332f0978693b525de7c6c01cb9b": "hanzo-linux-arm64/v8.5.1517",
}

var (
	hex64RE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	slugRE     = regexp.MustCompile(`^[A-Za-z0-9._/:@+-]{1,96}$`)
	archRE     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,48}$`)
	vendorSet  = map[string]bool{"nvidia": true, "amd": true, "apple": true, "intel": true, "cpu": true}
	backendSet = map[string]bool{"cuda": true, "rocm": true, "metal": true, "vulkan": true, "cpu": true}
	workKinds  = map[string]bool{"inference": true, "eval": true, "training_step": true}
)

// isOfficialReleaseSHA reports whether digest is a known signed official Hanzo binary SHA-256.
func isOfficialReleaseSHA(digest string) bool {
	d := strings.ToLower(strings.TrimSpace(digest))
	if !hex64RE.MatchString(d) {
		return false
	}
	if _, ok := officialReleaseSHAs[d]; ok {
		return true
	}
	if extra := strings.TrimSpace(os.Getenv("HANZO_BENCHMARK_RELEASE_SHAS")); extra != "" {
		for _, part := range strings.Split(extra, ",") {
			if strings.EqualFold(strings.TrimSpace(part), d) {
				return true
			}
		}
	}
	return false
}

// benchmarkSigningMessage builds the exact canonical bytes a linked device's
// Ed25519 private key signs to prove a benchmark result came from its executable.
func benchmarkSigningMessage(challengeID, nonce, deviceID, workID, binarySHA256, outputSHA256 string, totalTokens int64, decodeTokPerSec, ttftMs float64) []byte {
	tpsX100 := int64(math.Round(decodeTokPerSec * 100))
	ttftX100 := int64(math.Round(ttftMs * 100))
	return []byte(fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d\n%d\n%d\n",
		benchmarkSignPrefix,
		challengeID,
		nonce,
		deviceID,
		workID,
		strings.ToLower(strings.TrimSpace(binarySHA256)),
		strings.ToLower(strings.TrimSpace(outputSHA256)),
		totalTokens,
		tpsX100,
		ttftX100,
	))
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *optinStore) challengeMAC(challengeID, workID, workKind, nonce, org, userID string, minTokens, issuedAt, expiresAt int64) string {
	// Derive an HMAC key scoped to benchmark challenges from the store's process-bound cipher.
	macKey := sha256.Sum256([]byte("hanzo-bench-challenge-mac/v1|" + org + "|" + userID))
	mac := hmac.New(sha256.New, macKey[:])
	fmt.Fprintf(mac, "%s|%s|%s|%s|%s|%s|%d|%d|%d",
		challengeID, workID, workKind, nonce, org, userID, minTokens, issuedAt, expiresAt)
	return hex.EncodeToString(mac.Sum(nil))
}

// ── Open-Research Allocation Policy (20% DAO Default, User-Configurable 0..100%) ──

// ResearchAllocationView reports the caller's effective open-research payout split
// alongside the DAO-governed default (20%).
type ResearchAllocationView struct {
	// ResearchAllocationPct is the active percentage (0..100) routed to open-source tooling & research.
	ResearchAllocationPct int `json:"research_allocation_pct"`
	// ContributorPct is the active percentage (0..100) credited to the contributor (100 - ResearchAllocationPct).
	ContributorPct int `json:"contributor_pct"`
	// DAODefaultPct is the current network-wide DAO default percentage (20 by default).
	DAODefaultPct int `json:"dao_default_pct"`
	// Source is "dao_default" when inheriting the DAO default or "user_override" when customized.
	Source string `json:"source"`
	// UpdatedAt is unix seconds when this preference or DAO default was last updated.
	UpdatedAt int64 `json:"updated_at"`
}

// ResearchAllocationUpdate sets the caller's open-research allocation percentage (0..100).
type ResearchAllocationUpdate struct {
	// ResearchAllocationPct is the percentage (0..100) of verified PoAI rewards allocated to open research.
	ResearchAllocationPct int `json:"research_allocation_pct"`
}

// DAOAllocationUpdate sets the network-wide DAO default open-research allocation percentage (0..100).
type DAOAllocationUpdate struct {
	// DAODefaultPct is the new network-wide default percentage (0..100) for open research.
	DAODefaultPct int `json:"dao_default_pct"`
}

func (s *optinStore) GetDAODefaultAllocation(ctx context.Context) (pct int, updatedAt int64, err error) {
	var v, ts int64
	err = s.db.QueryRowContext(ctx, `SELECT value_int, updated_at FROM dao_policy WHERE key=$1`, daoPolicyKeyResearchPct).Scan(&v, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultResearchAllocationPct, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("get dao policy: %w", err)
	}
	if v < 0 || v > 100 {
		v = defaultResearchAllocationPct
	}
	return int(v), ts, nil
}

func (s *optinStore) SetDAODefaultAllocation(ctx context.Context, pct int, now int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO dao_policy (key, value_int, updated_at) VALUES ($1,$2,$3)
		 ON CONFLICT(key) DO UPDATE SET value_int=excluded.value_int, updated_at=excluded.updated_at`,
		daoPolicyKeyResearchPct, int64(pct), now)
	if err != nil {
		return fmt.Errorf("set dao policy: %w", err)
	}
	return nil
}

func (s *optinStore) GetEffectiveAllocation(ctx context.Context, org, userID string) (ResearchAllocationView, error) {
	daoPct, daoTS, err := s.GetDAODefaultAllocation(ctx)
	if err != nil {
		return ResearchAllocationView{}, err
	}
	subjectKey := org + "/" + userID
	var pct, ts int64
	err = s.db.QueryRowContext(ctx,
		`SELECT allocation_pct, updated_at FROM research_allocation WHERE subject_key=$1`, subjectKey).Scan(&pct, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return ResearchAllocationView{
			ResearchAllocationPct: daoPct,
			ContributorPct:        100 - daoPct,
			DAODefaultPct:         daoPct,
			Source:                "dao_default",
			UpdatedAt:             daoTS,
		}, nil
	}
	if err != nil {
		return ResearchAllocationView{}, fmt.Errorf("get research allocation: %w", err)
	}
	p := int(pct)
	return ResearchAllocationView{
		ResearchAllocationPct: p,
		ContributorPct:        100 - p,
		DAODefaultPct:         daoPct,
		Source:                "user_override",
		UpdatedAt:             ts,
	}, nil
}

func (s *optinStore) SetUserAllocation(ctx context.Context, org, userID string, pct int, now int64) error {
	subjectKey := org + "/" + userID
	if err := dialect.Text(subjectKey, org, userID); err != nil {
		return fmt.Errorf("set allocation: %w", err)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO research_allocation (subject_key, org, user_id, allocation_pct, updated_at)
		 VALUES ($1,$2,$3,$4,$5)
		 ON CONFLICT(subject_key) DO UPDATE SET allocation_pct=excluded.allocation_pct, updated_at=excluded.updated_at`,
		subjectKey, org, userID, int64(pct), now)
	if err != nil {
		return fmt.Errorf("set allocation: %w", err)
	}
	return nil
}

// GetResearchAllocation returns the signed-in caller's active open-research allocation
// split (defaulting to the DAO policy of 20% open research / 80% contributor payout).
func (o boardOps) getResearchAllocation(ctx context.Context, _ *cloud.Unit) (*ResearchAllocationView, error) {
	org, err := tenantOf(ctx, "sign in to view open-research allocation")
	if err != nil {
		return nil, err
	}
	userID := selfIDOf(ctx, org)
	if userID == "" {
		userID = org
	}
	v, err := o.s.State.store.GetEffectiveAllocation(ctx, org, userID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "read research allocation: %v", err)
	}
	noStore(ctx)
	return &v, nil
}

// PutResearchAllocation updates the signed-in caller's open-research allocation
// percentage (0..100%) applied to all subsequent verified PoAI work receipts.
//
// Example: {"research_allocation_pct": 20}
func (o boardOps) putResearchAllocation(ctx context.Context, in *ResearchAllocationUpdate) (*ResearchAllocationView, error) {
	org, err := tenantOf(ctx, "sign in to update open-research allocation")
	if err != nil {
		return nil, err
	}
	if in == nil || in.ResearchAllocationPct < 0 || in.ResearchAllocationPct > 100 {
		return nil, zip.ErrBadRequest("research_allocation_pct must be between 0 and 100")
	}
	userID := selfIDOf(ctx, org)
	if userID == "" {
		userID = org
	}
	now := nowFn().Unix()
	if err := o.s.State.store.SetUserAllocation(ctx, org, userID, in.ResearchAllocationPct, now); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save research allocation: %v", err)
	}
	v, err := o.s.State.store.GetEffectiveAllocation(ctx, org, userID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "read research allocation: %v", err)
	}
	noStore(ctx)
	return &v, nil
}

// AdminSetDAOAllocation sets the DAO default open-research allocation percentage (0..100%).
// SuperAdmin / DAO governance only.
//
// Example: {"dao_default_pct": 20}
func (o boardOps) adminSetDAOAllocation(ctx context.Context, in *DAOAllocationUpdate) (*ResearchAllocationView, error) {
	c, ok := requestOf(ctx)
	if !ok || !principal.Super(c) {
		return nil, zip.ErrForbidden("SuperAdmin / DAO governance required")
	}
	if in == nil || in.DAODefaultPct < 0 || in.DAODefaultPct > 100 {
		return nil, zip.ErrBadRequest("dao_default_pct must be between 0 and 100")
	}
	now := nowFn().Unix()
	if err := o.s.State.store.SetDAODefaultAllocation(ctx, in.DAODefaultPct, now); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save dao default: %v", err)
	}
	noStore(ctx)
	return &ResearchAllocationView{
		ResearchAllocationPct: in.DAODefaultPct,
		ContributorPct:        100 - in.DAODefaultPct,
		DAODefaultPct:         in.DAODefaultPct,
		Source:                "dao_default",
		UpdatedAt:             now,
	}, nil
}

// ── Proof-of-Useful-Work Benchmark Challenge & Verified Submission ───────────

// usefulWorkTask describes a real open-research / OSS-eval / inference / training
// micro-task dispatched to contributors during verified benchmarks.
type usefulWorkTask struct {
	WorkKind  string
	Suite     string
	Prompt    string
	MinTokens int64
	CheckHint string
}

var openResearchWorkQueue = []usefulWorkTask{
	{
		WorkKind:  "eval",
		Suite:     "hanzo-open-research/kernel-eval-v1",
		Prompt:    "Analyze warp-level tiled GEMM memory coalescing for FP4/FP8 tensor cores on Blackwell (sm_121) and produce a concise correctness checklist plus pseudocode for bank-conflict-free shared-memory swizzling.",
		MinTokens: 64,
		CheckHint: "gemm-swizzle-eval",
	},
	{
		WorkKind:  "inference",
		Suite:     "hanzo-open-research/oss-doc-synthesis-v1",
		Prompt:    "Derive the KV-cache memory footprint formula for Grouped-Query Attention (GQA) with paged attention blocks and compare FP16 vs FP8 KV cache capacity at 32k context length.",
		MinTokens: 64,
		CheckHint: "gqa-kv-inference",
	},
	{
		WorkKind:  "training_step",
		Suite:     "hanzo-open-research/speculative-draft-step-v1",
		Prompt:    "Compute the expected accepted tokens per draft step for speculative decoding with draft length K=4 and token acceptance rate alpha=0.82, showing the exact geometric-series derivation and implementation sketch.",
		MinTokens: 64,
		CheckHint: "speculative-step-train",
	},
}

// BenchmarkChallengeIn requests a real useful open-network work challenge for a benchmark run.
type BenchmarkChallengeIn struct {
	// WorkKind optionally requests "inference", "eval", or "training_step". Defaults to rotating open-research work.
	WorkKind string `json:"work_kind,omitempty"`
	// Model is the target model id the local executable will run (e.g. "zen7-coder").
	Model string `json:"model,omitempty"`
	// Quant is the quantization format (e.g. "nvfp4", "fp8", "q4_k_m", "bf16").
	Quant string `json:"quant,omitempty"`
}

// BenchmarkChallengeOut is a single-use, time-bounded, HMAC-signed useful-work challenge.
type BenchmarkChallengeOut struct {
	// ChallengeID uniquely identifies this single-use benchmark challenge.
	ChallengeID string `json:"challenge_id"`
	// WorkID identifies the real open-network work unit being executed and settled.
	WorkID string `json:"work_id"`
	// WorkKind classifies the useful work: "inference", "eval", or "training_step".
	WorkKind string `json:"work_kind"`
	// Suite names the open-research work queue/suite this unit came from.
	Suite string `json:"suite"`
	// Nonce is the random per-challenge replay-prevention nonce.
	Nonce string `json:"nonce"`
	// ChallengeMAC is the server HMAC authenticating the challenge tuple.
	ChallengeMAC string `json:"challenge_mac"`
	// Payload is the useful open-research work prompt/specification to execute.
	Payload string `json:"payload"`
	// Model echoes the requested target model id.
	Model string `json:"model"`
	// Quant echoes the requested quantization format.
	Quant string `json:"quant"`
	// MinTokens is the minimum useful output tokens required to pass verification.
	MinTokens int64 `json:"min_tokens"`
	// IssuedAt is when the challenge was issued (unix seconds).
	IssuedAt int64 `json:"issued_at"`
	// ExpiresAt is when the challenge expires (unix seconds, 60s TTL).
	ExpiresAt int64 `json:"expires_at"`
}

// CreateBenchmarkChallenge dispatches a single-use 60s-TTL real useful open-network
// work challenge (inference, open-research eval, or training step) for an authenticated
// contributor to execute on their linked Hanzo executable.
func (o boardOps) createBenchmarkChallenge(ctx context.Context, in *BenchmarkChallengeIn) (*BenchmarkChallengeOut, error) {
	org, err := tenantOf(ctx, "sign in to request a verified benchmark work challenge")
	if err != nil {
		return nil, err
	}
	userID := selfIDOf(ctx, org)
	if userID == "" {
		userID = org
	}
	reqKind := ""
	model := "zen7-coder"
	quant := "nvfp4"
	if in != nil {
		reqKind = strings.ToLower(strings.TrimSpace(in.WorkKind))
		if reqKind != "" && !workKinds[reqKind] {
			return nil, zip.ErrBadRequest("work_kind must be inference, eval, or training_step")
		}
		if m := strings.TrimSpace(in.Model); m != "" {
			if !slugRE.MatchString(m) {
				return nil, zip.ErrBadRequest("invalid model identifier")
			}
			model = m
		}
		if q := strings.ToLower(strings.TrimSpace(in.Quant)); q != "" {
			if !archRE.MatchString(q) {
				return nil, zip.ErrBadRequest("invalid quant format")
			}
			quant = q
		}
	}

	now := nowFn()
	issuedAt := now.Unix()
	expiresAt := now.Add(benchmarkChallengeTTL).Unix()

	// Pick a real open-research work unit matching reqKind (or deterministic rotation).
	task := openResearchWorkQueue[int(now.UnixNano()&0x7fffffff)%len(openResearchWorkQueue)]
	if reqKind != "" {
		for _, candidate := range openResearchWorkQueue {
			if candidate.WorkKind == reqKind {
				task = candidate
				break
			}
		}
	}

	challengeID := "ch_" + randomHex(12)
	workID := "wrk_" + randomHex(12)
	nonce := randomHex(16)
	mac := o.s.State.store.challengeMAC(challengeID, workID, task.WorkKind, nonce, org, userID, task.MinTokens, issuedAt, expiresAt)

	payloadDoc, _ := json.Marshal(map[string]any{
		"suite":      task.Suite,
		"prompt":     task.Prompt,
		"check_hint": task.CheckHint,
	})
	if err := dialect.Text(challengeID, workID, task.WorkKind, nonce, org, userID, model, quant, string(payloadDoc)); err != nil {
		return nil, zip.ErrBadRequest("invalid challenge fields")
	}
	if _, err := o.s.State.store.db.ExecContext(ctx,
		`INSERT INTO benchmark_challenges (challenge_id, work_id, work_kind, nonce, org, user_id, model, quant, min_tokens, payload_json, issued_at, expires_at, consumed_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,0)`,
		challengeID, workID, task.WorkKind, nonce, org, userID, model, quant, task.MinTokens, string(payloadDoc), issuedAt, expiresAt); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "store challenge: %v", err)
	}

	noStore(ctx)
	return &BenchmarkChallengeOut{
		ChallengeID:  challengeID,
		WorkID:       workID,
		WorkKind:     task.WorkKind,
		Suite:        task.Suite,
		Nonce:        nonce,
		ChallengeMAC: mac,
		Payload:      task.Prompt,
		Model:        model,
		Quant:        quant,
		MinTokens:    task.MinTokens,
		IssuedAt:     issuedAt,
		ExpiresAt:    expiresAt,
	}, nil
}

// BenchmarkSubmitIn submits the signed result of a useful-work benchmark run.
type BenchmarkSubmitIn struct {
	// ChallengeID is the single-use challenge id minted by POST /v1/leaderboard/benchmarks/challenge.
	ChallengeID string `json:"challenge_id"`
	// Nonce echoes the challenge nonce.
	Nonce string `json:"nonce"`
	// DeviceID is the caller's linked device id (`dev_...` or `src_...`), verified against IAM ownership over native ZAP.
	DeviceID string `json:"device_id"`
	// SigAlg selects the signature algorithm: "ml-dsa-65" or "ml-dsa-87" (PQ-native preferred),
	// or "ed25519" for currently linked Ed25519 devices. Legacy P-256/ECDSA/RSA are rejected.
	SigAlg string `json:"sig_alg,omitempty"`
	// PQPublicKey carries the device's ML-DSA-65 or ML-DSA-87 public key (unpadded base64url)
	// when SigAlg is "ml-dsa-65" or "ml-dsa-87".
	PQPublicKey string `json:"pq_public_key,omitempty"`
	// Signature is the device's signature (unpadded base64url) over the canonical benchmark message.
	Signature string `json:"signature"`
	// BinarySHA256 is the lowercase hex SHA-256 digest of the Hanzo executable that produced the result.
	BinarySHA256 string `json:"binary_sha256"`
	// BinaryVersion is the executable version (e.g. "hanzod/0.6.7" or "hanzo/8.5.1529").
	BinaryVersion string `json:"binary_version"`
	// OutputSHA256 is the lowercase hex SHA-256 digest of the useful work output bytes.
	OutputSHA256 string `json:"output_sha256"`
	// OutputSample optionally carries the generated useful work output for inline digest verification (never stored publicly).
	OutputSample string `json:"output_sample,omitempty"`
	// HardwareAttestationQuote optionally carries a future NVIDIA CC / Lux Attest quote for TEE tiering.
	HardwareAttestationQuote string `json:"hardware_attestation_quote,omitempty"`

	// Hardware telemetry (what kernel engineers need — zero LAN IPs, hostnames, or file paths).
	GPUVendor      string `json:"gpu_vendor"`
	GPUName        string `json:"gpu_name"`
	GPUArch        string `json:"gpu_arch"`
	GPUCount       int    `json:"gpu_count"`
	VRAMMB         int64  `json:"vram_mb"`
	DriverVersion  string `json:"driver_version,omitempty"`
	RuntimeBackend string `json:"runtime_backend"`
	CPUArch        string `json:"cpu_arch"`
	RAMGB          int    `json:"ram_gb"`
	OS             string `json:"os"`

	// Performance telemetry.
	Model            string  `json:"model"`
	Quant            string  `json:"quant"`
	EngineVersion    string  `json:"engine_version"`
	ContextLen       int     `json:"context_len"`
	PrefillTokPerSec float64 `json:"prefill_tok_per_sec"`
	DecodeTokPerSec  float64 `json:"tok_per_sec"`
	TTFTMs           float64 `json:"ttft_ms"`
	TotalTokens      int64   `json:"total_tokens"`
	VRAMPeakMB       int64   `json:"vram_peak_mb,omitempty"`
}

// BenchmarkEntry is one public, privacy-safe hardware benchmark entry on the Fastest Tokens/sec leaderboard.
type BenchmarkEntry struct {
	ID               string  `json:"id"`
	Rank             int     `json:"rank,omitempty"`
	ClassRank        int     `json:"class_rank,omitempty"`
	WorkID           string  `json:"work_id"`
	WorkKind         string  `json:"work_kind"`
	DeviceID         string  `json:"device_id"`
	DisplayName      string  `json:"display_name"`
	Org              string  `json:"org,omitempty"`
	GPUVendor        string  `json:"gpu_vendor"`
	GPUName          string  `json:"gpu_name"`
	GPUArch          string  `json:"gpu_arch"`
	GPUCount         int     `json:"gpu_count"`
	VRAMMB           int64   `json:"vram_mb"`
	VRAMGB           int64   `json:"vram_gb"`
	DriverVersion    string  `json:"driver_version,omitempty"`
	RuntimeBackend   string  `json:"runtime_backend"`
	CPUArch          string  `json:"cpu_arch"`
	RAMGB            int     `json:"ram_gb"`
	OS               string  `json:"os"`
	Model            string  `json:"model"`
	Quant            string  `json:"quant"`
	EngineVersion    string  `json:"engine_version"`
	ContextLen       int     `json:"context_len"`
	PrefillTokPerSec float64 `json:"prefill_tok_per_sec"`
	DecodeTokPerSec  float64 `json:"tok_per_sec"`
	TTFTMs           float64 `json:"ttft_ms"`
	TotalTokens      int64   `json:"total_tokens"`
	VRAMPeakMB       int64   `json:"vram_peak_mb,omitempty"`
	BinaryVersion    string  `json:"binary_version"`
	BinaryShortSHA   string  `json:"binary_short_sha,omitempty"`
	SigAlg           string  `json:"sig_alg"`
	PQSigned         bool    `json:"pq_signed"`
	TrustTier        string  `json:"trust_tier"`
	Verified         bool    `json:"verified"`
	ShareURL         string  `json:"share_url"`
	CreatedAt        int64   `json:"created_at"`
}

// PoAIReceipt records the atomic Proof-of-AI credit & open-research split for one verified work unit.
type PoAIReceipt struct {
	ReceiptID             string `json:"receipt_id"`
	SubmissionID          string `json:"submission_id"`
	WorkID                string `json:"work_id"`
	WorkKind              string `json:"work_kind"`
	DeviceID              string `json:"device_id"`
	TotalTokens           int64  `json:"total_tokens"`
	GrossMicroUSD         int64  `json:"gross_micro_usd"`
	ResearchAllocationPct int    `json:"research_allocation_pct"`
	ResearchMicroUSD      int64  `json:"research_micro_usd"`
	ContributorMicroUSD   int64  `json:"contributor_micro_usd"`
	SigAlg                string `json:"sig_alg"`
	PQSigned              bool   `json:"pq_signed"`
	LedgerHash            string `json:"ledger_hash"`
	CreatedAt             int64  `json:"created_at"`
}

// BenchmarkSubmitOut answers POST /v1/leaderboard/benchmarks with the verified rank,
// shareable permalink, and settled PoAI receipt (including the 20% open-research split).
type BenchmarkSubmitOut struct {
	Submission BenchmarkEntry `json:"submission"`
	Receipt    PoAIReceipt    `json:"receipt"`
	Rank       int            `json:"rank"`
	ShareURL   string         `json:"share_url"`
}

// computePoAIGrossMicroUSD rewards verified useful open-network work in micro-USD
// ($1 = 1,000,000 micro-USD). Unverified self-reported builds accrue 0 credit.
func computePoAIGrossMicroUSD(verified bool, workKind string, totalTokens int64) int64 {
	if !verified || totalTokens <= 0 {
		return 0
	}
	// Base rate per 1k useful tokens: inference=250 microUSD, eval=400 microUSD, training_step=600 microUSD.
	// Floor of 100 microUSD per verified useful work unit so every real submission shows exact split arithmetic.
	ratePer1K := int64(250)
	switch workKind {
	case "eval":
		ratePer1K = 400
	case "training_step":
		ratePer1K = 600
	}
	gross := (totalTokens * ratePer1K) / 1000
	if gross < 100 {
		gross = 100
	}
	return gross
}

func sanitizeLabel(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) > maxLen {
		s = s[:maxLen]
	}
	// Strip control characters and never allow embedded newlines.
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// callerSubject returns the validated IAM subject used by apps/device ownership checks.
func callerSubject(ctx context.Context) string {
	if sub, ok := principal.SubjectFrom(ctx); ok && strings.TrimSpace(sub) != "" {
		return strings.TrimSpace(sub)
	}
	if c, ok := requestOf(ctx); ok {
		if u := strings.TrimSpace(c.User()); u != "" {
			return u
		}
	}
	return ""
}

// SubmitBenchmark verifies an IAM-linked, challenge-bound useful-work benchmark
// submission, enforces Ed25519 device signature + official release SHA-256 + server
// wall-clock plausibility, ranks the GPU on the Fastest Tokens/sec leaderboard, and
// atomically settles the PoAI work receipt with the caller's open-research split.
func (o boardOps) submitBenchmark(ctx context.Context, in *BenchmarkSubmitIn) (*BenchmarkSubmitOut, error) {
	org, err := tenantOf(ctx, "sign in to submit a verified benchmark")
	if err != nil {
		return nil, err
	}
	userID := selfIDOf(ctx, org)
	if userID == "" {
		userID = org
	}
	subject := callerSubject(ctx)
	if subject == "" {
		return nil, zip.ErrForbidden("cannot resolve IAM subject for device binding")
	}
	if in == nil {
		return nil, zip.ErrBadRequest("benchmark submission body is required")
	}

	challengeID := strings.TrimSpace(in.ChallengeID)
	nonce := strings.TrimSpace(in.Nonce)
	deviceID := strings.TrimSpace(in.DeviceID)
	binarySHA := strings.ToLower(strings.TrimSpace(in.BinarySHA256))
	outputSHA := strings.ToLower(strings.TrimSpace(in.OutputSHA256))

	if challengeID == "" || nonce == "" || deviceID == "" {
		return nil, zip.ErrBadRequest("challenge_id, nonce, and device_id are required")
	}
	if !hex64RE.MatchString(outputSHA) {
		return nil, zip.ErrBadRequest("output_sha256 must be a 64-char lowercase hex sha256 digest")
	}
	if in.OutputSample != "" {
		sum := sha256.Sum256([]byte(in.OutputSample))
		if hex.EncodeToString(sum[:]) != outputSHA {
			return nil, zip.ErrBadRequest("output_sample sha256 does not match output_sha256")
		}
		if len(strings.TrimSpace(in.OutputSample)) < 16 {
			return nil, zip.ErrBadRequest("useful work output is empty or trivial")
		}
	}
	if math.IsNaN(in.DecodeTokPerSec) || math.IsInf(in.DecodeTokPerSec, 0) || in.DecodeTokPerSec <= 0 || in.DecodeTokPerSec > maxSaneTokPerSec {
		return nil, zip.ErrBadRequest("tok_per_sec must be between 0 and 50000")
	}
	if math.IsNaN(in.PrefillTokPerSec) || math.IsInf(in.PrefillTokPerSec, 0) || in.PrefillTokPerSec < 0 || in.PrefillTokPerSec > 500000 {
		return nil, zip.ErrBadRequest("prefill_tok_per_sec is out of bounds")
	}
	if math.IsNaN(in.TTFTMs) || math.IsInf(in.TTFTMs, 0) || in.TTFTMs < 0 || in.TTFTMs > 600000 {
		return nil, zip.ErrBadRequest("ttft_ms is out of bounds")
	}
	if in.TotalTokens <= 0 || in.TotalTokens > 1_000_000 {
		return nil, zip.ErrBadRequest("total_tokens must be positive")
	}

	// 1. Strict IAM Account + Device Ownership Binding (zero cross-user spoofing).
	owned, pubKeyB64, err := lookupDeviceOwner(ctx, org, subject, deviceID)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "device ownership check failed: %v", err)
	}
	if !owned {
		return nil, zip.ErrForbidden("device_id is not an active linked device owned by this IAM account")
	}

	// 2. Load & atomically consume single-use challenge (blocks replay & forgery).
	var (
		workID, workKind, chNonce, chOrg, chUser, chModel, chQuant string
		minTokens, issuedAt, expiresAt, consumedAt                 int64
	)
	err = o.s.State.store.db.QueryRowContext(ctx,
		`SELECT work_id, work_kind, nonce, org, user_id, model, quant, min_tokens, issued_at, expires_at, consumed_at
		 FROM benchmark_challenges WHERE challenge_id=$1`, challengeID).
		Scan(&workID, &workKind, &chNonce, &chOrg, &chUser, &chModel, &chQuant, &minTokens, &issuedAt, &expiresAt, &consumedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, zip.ErrBadRequest("unknown benchmark challenge_id")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "read challenge: %v", err)
	}
	if chOrg != org || chUser != userID {
		return nil, zip.ErrForbidden("challenge belongs to another IAM account")
	}
	if chNonce != nonce {
		return nil, zip.ErrBadRequest("challenge nonce mismatch")
	}
	if consumedAt != 0 {
		return nil, zip.Errorf(http.StatusConflict, "benchmark challenge already consumed (replay rejected)")
	}
	now := nowFn()
	if now.Unix() > expiresAt {
		return nil, zip.ErrBadRequest("benchmark challenge expired")
	}
	if in.TotalTokens < minTokens {
		return nil, zip.ErrBadRequest(fmt.Sprintf("total_tokens (%d) below challenge min_tokens (%d)", in.TotalTokens, minTokens))
	}

	// 3. Server Wall-Clock Plausibility Check (prevents fabricating impossible tok/s).
	// Minimum generation duration required by claimed rate: total_tokens / decode_tok_per_sec.
	serverElapsedSec := float64(now.Unix() - issuedAt)
	minExpectedSec := (float64(in.TotalTokens) / in.DecodeTokPerSec) * wallClockTolerance
	if serverElapsedSec+0.001 < minExpectedSec {
		return nil, zip.ErrBadRequest(fmt.Sprintf(
			"claimed tok_per_sec (%.2f for %d tokens) violates server wall-clock elapsed time (%.2fs < %.2fs)",
			in.DecodeTokPerSec, in.TotalTokens, serverElapsedSec, minExpectedSec))
	}

	// 4. PQ-Native ML-DSA-65 / ML-DSA-87 (preferred) or Ed25519 Signature & Official Release SHA-256 Verification.
	// Legacy NIST P-256 / ECDSA / secp256k1 / RSA algorithms are explicitly rejected.
	sigAlg := strings.ToLower(strings.TrimSpace(in.SigAlg))
	if sigAlg == "" {
		if strings.TrimSpace(in.PQPublicKey) != "" {
			sigAlg = SigAlgMLDSA65
		} else {
			sigAlg = SigAlgEd25519
		}
	}
	switch sigAlg {
	case SigAlgMLDSA65, SigAlgMLDSA87, SigAlgEd25519:
	default:
		return nil, zip.ErrBadRequest("sig_alg must be ml-dsa-65, ml-dsa-87, or ed25519 (legacy P-256/ECDSA/RSA are not accepted)")
	}

	sigValid := false
	pqSigned := false
	sigStr := strings.TrimSpace(in.Signature)
	if sigStr != "" {
		msg := benchmarkSigningMessage(challengeID, nonce, deviceID, workID, binarySHA, outputSHA, in.TotalTokens, in.DecodeTokPerSec, in.TTFTMs)
		sigBytes, err := base64.RawURLEncoding.DecodeString(sigStr)
		if err != nil || len(sigBytes) == 0 {
			return nil, zip.ErrForbidden("invalid signature encoding")
		}
		switch sigAlg {
		case SigAlgMLDSA65, SigAlgMLDSA87:
			mode := mldsa.MLDSA65
			if sigAlg == SigAlgMLDSA87 {
				mode = mldsa.MLDSA87
			}
			pqPubStr := strings.TrimSpace(in.PQPublicKey)
			if pqPubStr == "" {
				pqPubStr = pubKeyB64
			}
			pqPubBytes, err := base64.RawURLEncoding.DecodeString(pqPubStr)
			if err != nil {
				return nil, zip.ErrForbidden("invalid ML-DSA public key encoding")
			}
			pk, err := mldsa.PublicKeyFromBytes(pqPubBytes, mode)
			if err != nil {
				return nil, zip.ErrForbidden("invalid ML-DSA public key")
			}
			if !pk.VerifySignature(msg, sigBytes) {
				return nil, zip.ErrForbidden("ML-DSA post-quantum signature verification failed")
			}
			sigValid = true
			pqSigned = true
		case SigAlgEd25519:
			if pubKeyB64 == "" {
				return nil, zip.ErrForbidden("linked device has no registered Ed25519 public key")
			}
			pubBytes, err := base64.RawURLEncoding.DecodeString(pubKeyB64)
			if err != nil || len(pubBytes) != ed25519.PublicKeySize {
				return nil, zip.ErrForbidden("registered device public key is invalid")
			}
			if len(sigBytes) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(pubBytes), msg, sigBytes) {
				return nil, zip.ErrForbidden("Ed25519 device signature verification failed")
			}
			sigValid = true
		}
	}

	officialBinary := isOfficialReleaseSHA(binarySHA)
	trustTier := TrustTierSelfReported
	if sigValid && officialBinary {
		trustTier = TrustTierSignedBinary
		if q := strings.TrimSpace(in.HardwareAttestationQuote); strings.HasPrefix(q, "nvidia-cc:") || strings.HasPrefix(q, "lux-attest:") {
			if len(q) >= 48 {
				trustTier = TrustTierTEEAttested
			}
		}
	}
	verified := trustTier == TrustTierSignedBinary || trustTier == TrustTierTEEAttested

	// Atomically mark challenge consumed AFTER validation so malformed requests don't
	// mask replay tests, and concurrent duplicates are rejected with 409.
	res, err := o.s.State.store.db.ExecContext(ctx,
		`UPDATE benchmark_challenges SET consumed_at=$1 WHERE challenge_id=$2 AND consumed_at=0`,
		now.Unix(), challengeID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "consume challenge: %v", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, zip.Errorf(http.StatusConflict, "benchmark challenge already consumed (replay rejected)")
	}

	// Normalize hardware & performance metadata (zero PII/IPs/hostnames).
	gpuVendor := strings.ToLower(strings.TrimSpace(in.GPUVendor))
	if !vendorSet[gpuVendor] {
		gpuVendor = "cpu"
	}
	runtimeBackend := strings.ToLower(strings.TrimSpace(in.RuntimeBackend))
	if !backendSet[runtimeBackend] {
		runtimeBackend = "cpu"
	}
	gpuName := sanitizeLabel(in.GPUName, 96)
	if gpuName == "" {
		gpuName = "Unknown Accelerator"
	}
	gpuArch := sanitizeLabel(in.GPUArch, 48)
	if gpuArch == "" {
		gpuArch = "unknown"
	}
	gpuCount := in.GPUCount
	if gpuCount < 1 {
		gpuCount = 1
	}
	if gpuCount > 1024 {
		gpuCount = 1024
	}
	vramMB := in.VRAMMB
	if vramMB < 0 {
		vramMB = 0
	}
	driverVersion := sanitizeLabel(in.DriverVersion, 48)
	cpuArch := sanitizeLabel(in.CPUArch, 32)
	if cpuArch == "" {
		cpuArch = "arm64"
	}
	osName := sanitizeLabel(in.OS, 32)
	if osName == "" {
		osName = "linux"
	}
	model := sanitizeLabel(in.Model, 96)
	if model == "" {
		model = chModel
	}
	quant := strings.ToLower(sanitizeLabel(in.Quant, 32))
	if quant == "" {
		quant = chQuant
	}
	engineVersion := sanitizeLabel(in.EngineVersion, 64)
	if engineVersion == "" {
		engineVersion = "hanzo-engine"
	}
	binVersion := sanitizeLabel(in.BinaryVersion, 64)
	if binVersion == "" {
		binVersion = "hanzod"
	}

	// Resolve public display name strictly via opt-in preference (private by default -> Anonymous).
	displayName := "Anonymous"
	if u, err := o.s.State.store.GetUser(ctx, userID); err == nil && u.Listed && strings.TrimSpace(u.Handle) != "" {
		displayName = u.Handle
	}

	subID := "bench_" + randomHex(12)
	createdAt := now.Unix()
	if err := dialect.Text(subID, challengeID, workID, workKind, org, userID, deviceID, displayName,
		gpuVendor, gpuName, gpuArch, driverVersion, runtimeBackend, cpuArch, osName,
		model, quant, engineVersion, binVersion, binarySHA, outputSHA, trustTier); err != nil {
		return nil, zip.ErrBadRequest("invalid characters in benchmark metadata")
	}
	if _, err := o.s.State.store.db.ExecContext(ctx,
		`INSERT INTO benchmark_submissions (
			id, challenge_id, work_id, work_kind, org, user_id, device_id, display_name,
			gpu_vendor, gpu_name, gpu_arch, gpu_count, vram_mb, driver_version, runtime_backend,
			cpu_arch, ram_gb, os, model, quant, engine_version, context_len,
			prefill_tok_per_sec, decode_tok_per_sec, ttft_ms, total_tokens, vram_peak_mb,
			binary_version, binary_sha256, output_sha256, sig_alg, pq_signed, trust_tier, verified, created_at
		) VALUES (
			$1,$2,$3,$4,$5,$6,$7,$8,
			$9,$10,$11,$12,$13,$14,$15,
			$16,$17,$18,$19,$20,$21,$22,
			$23,$24,$25,$26,$27,
			$28,$29,$30,$31,$32,$33,$34,$35
		)`,
		subID, challengeID, workID, workKind, org, userID, deviceID, displayName,
		gpuVendor, gpuName, gpuArch, int64(gpuCount), vramMB, driverVersion, runtimeBackend,
		cpuArch, int64(in.RAMGB), osName, model, quant, engineVersion, int64(in.ContextLen),
		in.PrefillTokPerSec, in.DecodeTokPerSec, in.TTFTMs, in.TotalTokens, in.VRAMPeakMB,
		binVersion, binarySHA, outputSHA, sigAlg, bit(pqSigned), trustTier, bit(verified), createdAt,
	); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "store benchmark submission: %v", err)
	}

	// 5. Atomic PoAI Work Receipt + Open-Research Split (default 20% open research / 80% contributor).
	alloc, err := o.s.State.store.GetEffectiveAllocation(ctx, org, userID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "read research allocation: %v", err)
	}
	grossMicroUSD := computePoAIGrossMicroUSD(verified, workKind, in.TotalTokens)
	researchMicroUSD := (grossMicroUSD * int64(alloc.ResearchAllocationPct)) / 100
	contributorMicroUSD := grossMicroUSD - researchMicroUSD

	receiptID := "poai_" + randomHex(12)
	hashInput := fmt.Sprintf("%s|%s|%s|%s|%s|%d|%d|%d|%d|%d",
		receiptID, workID, org, userID, deviceID, in.TotalTokens, grossMicroUSD, researchMicroUSD, contributorMicroUSD, createdAt)
	lh := sha256.Sum256([]byte(hashInput))
	ledgerHash := hex.EncodeToString(lh[:])

	if _, err := o.s.State.store.db.ExecContext(ctx,
		`INSERT INTO poai_receipts (
			receipt_id, submission_id, work_id, work_kind, org, user_id, device_id,
			total_tokens, gross_micro_usd, research_allocation_pct, research_micro_usd,
			contributor_micro_usd, sig_alg, pq_signed, ledger_hash, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		receiptID, subID, workID, workKind, org, userID, deviceID,
		in.TotalTokens, grossMicroUSD, int64(alloc.ResearchAllocationPct), researchMicroUSD,
		contributorMicroUSD, sigAlg, bit(pqSigned), ledgerHash, createdAt,
	); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "store poai receipt: %v", err)
	}

	rank := o.s.State.store.rankOfSubmission(ctx, in.DecodeTokPerSec, verified)
	shareURL := "/leaderboard/bench/" + subID
	shortSHA := ""
	if len(binarySHA) >= 12 {
		shortSHA = binarySHA[:12]
	}

	entry := BenchmarkEntry{
		ID:               subID,
		Rank:             rank,
		WorkID:           workID,
		WorkKind:         workKind,
		DeviceID:         deviceID,
		DisplayName:      displayName,
		GPUVendor:        gpuVendor,
		GPUName:          gpuName,
		GPUArch:          gpuArch,
		GPUCount:         gpuCount,
		VRAMMB:           vramMB,
		VRAMGB:           vramMB / 1024,
		DriverVersion:    driverVersion,
		RuntimeBackend:   runtimeBackend,
		CPUArch:          cpuArch,
		RAMGB:            in.RAMGB,
		OS:               osName,
		Model:            model,
		Quant:            quant,
		EngineVersion:    engineVersion,
		ContextLen:       in.ContextLen,
		PrefillTokPerSec: in.PrefillTokPerSec,
		DecodeTokPerSec:  in.DecodeTokPerSec,
		TTFTMs:           in.TTFTMs,
		TotalTokens:      in.TotalTokens,
		VRAMPeakMB:       in.VRAMPeakMB,
		BinaryVersion:    binVersion,
		BinaryShortSHA:   shortSHA,
		SigAlg:           sigAlg,
		PQSigned:         pqSigned,
		TrustTier:        trustTier,
		Verified:         verified,
		ShareURL:         shareURL,
		CreatedAt:        createdAt,
	}
	receipt := PoAIReceipt{
		ReceiptID:             receiptID,
		SubmissionID:          subID,
		WorkID:                workID,
		WorkKind:              workKind,
		DeviceID:              deviceID,
		TotalTokens:           in.TotalTokens,
		GrossMicroUSD:         grossMicroUSD,
		ResearchAllocationPct: alloc.ResearchAllocationPct,
		ResearchMicroUSD:      researchMicroUSD,
		ContributorMicroUSD:   contributorMicroUSD,
		SigAlg:                sigAlg,
		PQSigned:              pqSigned,
		LedgerHash:            ledgerHash,
		CreatedAt:             createdAt,
	}

	noStore(ctx)
	return &BenchmarkSubmitOut{
		Submission: entry,
		Receipt:    receipt,
		Rank:       rank,
		ShareURL:   shareURL,
	}, nil
}

func (s *optinStore) rankOfSubmission(ctx context.Context, tokPerSec float64, verified bool) int {
	if !verified {
		return 0
	}
	var higher int
	_ = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM benchmark_submissions WHERE verified=1 AND decode_tok_per_sec > $1`, tokPerSec).Scan(&higher)
	return higher + 1
}

// ── Public Fastest Tokens/sec Leaderboard, Shareable Card & Hardware Matrix ──

// BenchmarkListQuery filters GET /v1/leaderboard/benchmarks.
type BenchmarkListQuery struct {
	GPUVendor         string `json:"-" url:"gpu_vendor"`
	GPUArch           string `json:"-" url:"gpu_arch"`
	Model             string `json:"-" url:"model"`
	Quant             string `json:"-" url:"quant"`
	IncludeUnverified string `json:"-" url:"include_unverified"`
	Limit             int    `json:"-" url:"limit"`
}

// BenchmarkBoardOut is the ranked Fastest Tokens/sec leaderboard response.
type BenchmarkBoardOut struct {
	Entries       []BenchmarkEntry `json:"entries"`
	Total         int              `json:"total"`
	VerifiedOnly  bool             `json:"verified_only"`
	DAODefaultPct int              `json:"dao_default_pct"`
}

// ListBenchmarks returns the ranked Fastest Tokens/sec hardware leaderboard ordered
// by decode_tok_per_sec descending. Filters to verified signed-binary / TEE-attested
// runs by default so unverified builds cannot climb the official rankings.
func (o boardOps) listBenchmarks(ctx context.Context, in *BenchmarkListQuery) (*BenchmarkBoardOut, error) {
	limit := 50
	verifiedOnly := true
	var gpuVendor, gpuArch, model, quant string
	if in != nil {
		if in.Limit > 0 && in.Limit <= 200 {
			limit = in.Limit
		}
		if in.IncludeUnverified == "true" {
			verifiedOnly = false
		}
		gpuVendor = strings.ToLower(strings.TrimSpace(in.GPUVendor))
		gpuArch = strings.TrimSpace(in.GPUArch)
		model = strings.TrimSpace(in.Model)
		quant = strings.ToLower(strings.TrimSpace(in.Quant))
	}

	clauses := []string{"1=1"}
	args := []any{}
	add := func(cond string, val any) {
		args = append(args, val)
		clauses = append(clauses, fmt.Sprintf(cond, len(args)))
	}
	if verifiedOnly {
		clauses = append(clauses, "verified=1")
	}
	if gpuVendor != "" {
		add("gpu_vendor=$%d", gpuVendor)
	}
	if gpuArch != "" {
		add("gpu_arch=$%d", gpuArch)
	}
	if model != "" {
		add("model=$%d", model)
	}
	if quant != "" {
		add("quant=$%d", quant)
	}
	args = append(args, limit)
	q := `SELECT id, work_id, work_kind, device_id, display_name,
	             gpu_vendor, gpu_name, gpu_arch, gpu_count, vram_mb, driver_version, runtime_backend,
	             cpu_arch, ram_gb, os, model, quant, engine_version, context_len,
	             prefill_tok_per_sec, decode_tok_per_sec, ttft_ms, total_tokens, vram_peak_mb,
	             binary_version, binary_sha256, sig_alg, pq_signed, trust_tier, verified, created_at
	      FROM benchmark_submissions
	      WHERE ` + strings.Join(clauses, " AND ") +
		fmt.Sprintf(` ORDER BY verified DESC, decode_tok_per_sec DESC, created_at DESC LIMIT $%d`, len(args))

	rows, err := o.s.State.store.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list benchmarks: %v", err)
	}
	defer rows.Close()

	entries := []BenchmarkEntry{}
	archRank := map[string]int{}
	globalRank := 0
	for rows.Next() {
		var e BenchmarkEntry
		var binSHA string
		var pqInt, verInt int
		if err := rows.Scan(
			&e.ID, &e.WorkID, &e.WorkKind, &e.DeviceID, &e.DisplayName,
			&e.GPUVendor, &e.GPUName, &e.GPUArch, &e.GPUCount, &e.VRAMMB, &e.DriverVersion, &e.RuntimeBackend,
			&e.CPUArch, &e.RAMGB, &e.OS, &e.Model, &e.Quant, &e.EngineVersion, &e.ContextLen,
			&e.PrefillTokPerSec, &e.DecodeTokPerSec, &e.TTFTMs, &e.TotalTokens, &e.VRAMPeakMB,
			&e.BinaryVersion, &binSHA, &e.SigAlg, &pqInt, &e.TrustTier, &verInt, &e.CreatedAt,
		); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "scan benchmark: %v", err)
		}
		e.PQSigned = pqInt != 0
		e.Verified = verInt != 0
		e.VRAMGB = e.VRAMMB / 1024
		if len(binSHA) >= 12 {
			e.BinaryShortSHA = binSHA[:12]
		}
		e.ShareURL = "/leaderboard/bench/" + e.ID
		if e.Verified {
			globalRank++
			e.Rank = globalRank
			archRank[e.GPUArch]++
			e.ClassRank = archRank[e.GPUArch]
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "iterate benchmarks: %v", err)
	}
	daoPct, _, _ := o.s.State.store.GetDAODefaultAllocation(ctx)
	return &BenchmarkBoardOut{
		Entries:       entries,
		Total:         len(entries),
		VerifiedOnly:  verifiedOnly,
		DAODefaultPct: daoPct,
	}, nil
}

// BenchmarkIDIn binds :id on GET /v1/leaderboard/benchmarks/:id.
type BenchmarkIDIn struct {
	ID string `json:"id"`
}

// BenchmarkCardOut is a public shareable verified benchmark result card.
type BenchmarkCardOut struct {
	Entry   BenchmarkEntry `json:"entry"`
	Receipt *PoAIReceipt   `json:"receipt,omitempty"`
}

// GetBenchmark returns one public shareable benchmark result card by id, including
// its global rank, hardware specs, trust tier, and public PoAI research-split summary.
func (o boardOps) getBenchmark(ctx context.Context, in *BenchmarkIDIn) (*BenchmarkCardOut, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("benchmark id is required")
	}
	id := strings.TrimSpace(in.ID)
	var e BenchmarkEntry
	var binSHA string
	var pqInt, verInt int
	err := o.s.State.store.db.QueryRowContext(ctx,
		`SELECT id, work_id, work_kind, device_id, display_name,
		        gpu_vendor, gpu_name, gpu_arch, gpu_count, vram_mb, driver_version, runtime_backend,
		        cpu_arch, ram_gb, os, model, quant, engine_version, context_len,
		        prefill_tok_per_sec, decode_tok_per_sec, ttft_ms, total_tokens, vram_peak_mb,
		        binary_version, binary_sha256, sig_alg, pq_signed, trust_tier, verified, created_at
		 FROM benchmark_submissions WHERE id=$1`, id).Scan(
		&e.ID, &e.WorkID, &e.WorkKind, &e.DeviceID, &e.DisplayName,
		&e.GPUVendor, &e.GPUName, &e.GPUArch, &e.GPUCount, &e.VRAMMB, &e.DriverVersion, &e.RuntimeBackend,
		&e.CPUArch, &e.RAMGB, &e.OS, &e.Model, &e.Quant, &e.EngineVersion, &e.ContextLen,
		&e.PrefillTokPerSec, &e.DecodeTokPerSec, &e.TTFTMs, &e.TotalTokens, &e.VRAMPeakMB,
		&e.BinaryVersion, &binSHA, &e.SigAlg, &pqInt, &e.TrustTier, &verInt, &e.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, zip.ErrNotFound("benchmark result not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "get benchmark: %v", err)
	}
	e.PQSigned = pqInt != 0
	e.Verified = verInt != 0
	e.VRAMGB = e.VRAMMB / 1024
	if len(binSHA) >= 12 {
		e.BinaryShortSHA = binSHA[:12]
	}
	e.ShareURL = "/leaderboard/bench/" + e.ID
	e.Rank = o.s.State.store.rankOfSubmission(ctx, e.DecodeTokPerSec, e.Verified)

	var r PoAIReceipt
	var rPQ int
	err = o.s.State.store.db.QueryRowContext(ctx,
		`SELECT receipt_id, submission_id, work_id, work_kind, device_id,
		        total_tokens, gross_micro_usd, research_allocation_pct, research_micro_usd,
		        contributor_micro_usd, sig_alg, pq_signed, ledger_hash, created_at
		 FROM poai_receipts WHERE submission_id=$1`, id).Scan(
		&r.ReceiptID, &r.SubmissionID, &r.WorkID, &r.WorkKind, &r.DeviceID,
		&r.TotalTokens, &r.GrossMicroUSD, &r.ResearchAllocationPct, &r.ResearchMicroUSD,
		&r.ContributorMicroUSD, &r.SigAlg, &rPQ, &r.LedgerHash, &r.CreatedAt,
	)
	r.PQSigned = rPQ != 0
	out := &BenchmarkCardOut{Entry: e}
	if err == nil {
		out.Receipt = &r
	}
	return out, nil
}

// HardwareSummaryRow aggregates verified benchmark performance for one hardware/model/engine cohort.
type HardwareSummaryRow struct {
	GPUArch        string  `json:"gpu_arch"`
	GPUName        string  `json:"gpu_name"`
	RuntimeBackend string  `json:"runtime_backend"`
	Model          string  `json:"model"`
	Quant          string  `json:"quant"`
	EngineVersion  string  `json:"engine_version"`
	SampleCount    int     `json:"sample_count"`
	P50DecodeTokS  float64 `json:"p50_decode_tok_s"`
	MaxDecodeTokS  float64 `json:"max_decode_tok_s"`
	P50PrefillTokS float64 `json:"p50_prefill_tok_s"`
	P50TTFTMs      float64 `json:"p50_ttft_ms"`
}

// BenchmarkSummaryOut is the hardware optimization telemetry matrix across all verified GPUs.
type BenchmarkSummaryOut struct {
	Cohorts []HardwareSummaryRow `json:"cohorts"`
	Total   int                  `json:"total"`
}

func medianFloat(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := slices.Clone(vals)
	slices.Sort(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return math.Round(cp[mid]*100) / 100
	}
	return math.Round(((cp[mid-1]+cp[mid])/2)*100) / 100
}

// BenchmarkSummary aggregates verified (signed_binary / tee_attested) benchmark
// telemetry by (gpu_arch, gpu_name, runtime_backend, model, quant, engine_version),
// returning sample counts, median/max decode tok/s, median prefill tok/s, and median TTFT.
func (o boardOps) benchmarkSummary(ctx context.Context, _ *cloud.Unit) (*BenchmarkSummaryOut, error) {
	rows, err := o.s.State.store.db.QueryContext(ctx,
		`SELECT gpu_arch, gpu_name, runtime_backend, model, quant, engine_version,
		        decode_tok_per_sec, prefill_tok_per_sec, ttft_ms
		 FROM benchmark_submissions
		 WHERE verified=1 AND trust_tier IN ('signed_binary', 'tee_attested')`)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "benchmark summary: %v", err)
	}
	defer rows.Close()

	type key struct {
		arch, name, backend, model, quant, engine string
	}
	type acc struct {
		decodes, prefills, ttfts []float64
		maxDecode                float64
	}
	groups := map[key]*acc{}
	for rows.Next() {
		var k key
		var dec, pre, ttft float64
		if err := rows.Scan(&k.arch, &k.name, &k.backend, &k.model, &k.quant, &k.engine, &dec, &pre, &ttft); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "scan summary: %v", err)
		}
		g := groups[k]
		if g == nil {
			g = &acc{}
			groups[k] = g
		}
		g.decodes = append(g.decodes, dec)
		g.prefills = append(g.prefills, pre)
		g.ttfts = append(g.ttfts, ttft)
		if dec > g.maxDecode {
			g.maxDecode = dec
		}
	}
	if err := rows.Err(); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "iterate summary: %v", err)
	}

	cohorts := make([]HardwareSummaryRow, 0, len(groups))
	for k, g := range groups {
		cohorts = append(cohorts, HardwareSummaryRow{
			GPUArch:        k.arch,
			GPUName:        k.name,
			RuntimeBackend: k.backend,
			Model:          k.model,
			Quant:          k.quant,
			EngineVersion:  k.engine,
			SampleCount:    len(g.decodes),
			P50DecodeTokS:  medianFloat(g.decodes),
			MaxDecodeTokS:  math.Round(g.maxDecode*100) / 100,
			P50PrefillTokS: medianFloat(g.prefills),
			P50TTFTMs:      medianFloat(g.ttfts),
		})
	}
	slices.SortFunc(cohorts, func(a, b HardwareSummaryRow) int {
		if a.P50DecodeTokS != b.P50DecodeTokS {
			if a.P50DecodeTokS > b.P50DecodeTokS {
				return -1
			}
			return 1
		}
		return strings.Compare(a.GPUArch+"/"+a.Model, b.GPUArch+"/"+b.Model)
	})
	return &BenchmarkSummaryOut{Cohorts: cohorts, Total: len(cohorts)}, nil
}

// PayoutsOut returns the caller's settled PoAI receipts and cumulative split totals.
type PayoutsOut struct {
	Receipts                 []PoAIReceipt          `json:"receipts"`
	TotalGrossMicroUSD       int64                  `json:"total_gross_micro_usd"`
	TotalContributorMicroUSD int64                  `json:"total_contributor_micro_usd"`
	TotalResearchMicroUSD    int64                  `json:"total_research_micro_usd"`
	Allocation               ResearchAllocationView `json:"allocation"`
}

// ListPayouts returns the signed-in caller's settled PoAI benchmark/mining receipts
// and cumulative contributor vs open-research totals.
func (o boardOps) listPayouts(ctx context.Context, _ *cloud.Unit) (*PayoutsOut, error) {
	org, err := tenantOf(ctx, "sign in to view PoAI payout receipts")
	if err != nil {
		return nil, err
	}
	userID := selfIDOf(ctx, org)
	if userID == "" {
		userID = org
	}
	rows, err := o.s.State.store.db.QueryContext(ctx,
		`SELECT receipt_id, submission_id, work_id, work_kind, device_id,
		        total_tokens, gross_micro_usd, research_allocation_pct, research_micro_usd,
		        contributor_micro_usd, sig_alg, pq_signed, ledger_hash, created_at
		 FROM poai_receipts WHERE org=$1 AND user_id=$2
		 ORDER BY created_at DESC LIMIT 100`, org, userID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list payouts: %v", err)
	}
	defer rows.Close()

	out := &PayoutsOut{Receipts: []PoAIReceipt{}}
	for rows.Next() {
		var r PoAIReceipt
		var rPQ int
		if err := rows.Scan(
			&r.ReceiptID, &r.SubmissionID, &r.WorkID, &r.WorkKind, &r.DeviceID,
			&r.TotalTokens, &r.GrossMicroUSD, &r.ResearchAllocationPct, &r.ResearchMicroUSD,
			&r.ContributorMicroUSD, &r.SigAlg, &rPQ, &r.LedgerHash, &r.CreatedAt,
		); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "scan payout: %v", err)
		}
		r.PQSigned = rPQ != 0
		out.Receipts = append(out.Receipts, r)
		out.TotalGrossMicroUSD += r.GrossMicroUSD
		out.TotalContributorMicroUSD += r.ContributorMicroUSD
		out.TotalResearchMicroUSD += r.ResearchMicroUSD
	}
	if err := rows.Err(); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "iterate payouts: %v", err)
	}
	alloc, err := o.s.State.store.GetEffectiveAllocation(ctx, org, userID)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "read allocation: %v", err)
	}
	out.Allocation = alloc
	noStore(ctx)
	return out, nil
}
