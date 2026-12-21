package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	eventpeer "hanzo.ai/cloud/client/event"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/memproof"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// emitEvent is the peer call for AI observability provenance events; tests may
// swap it to assert exact emitted memory recall provenance without a live peer.
var emitEvent = eventpeer.EventCapture

// registerMemoryRoutes mounts the Pure-PQ memory integrity, DAG, recall receipt,
// session injection ledger, compiled knowledge lifecycle, and MIF 1.0 routes.
func registerMemoryRoutes(app cloud.Router, s *cloud.Service[state]) {
	o := ops{s: s}
	g := app.Group("/v1/memory")

	// Signed recall search + receipt verification.
	g.Post("/search", o.memorySearch)
	g.Post("/receipts/verify", o.verifyRecallReceipt)
	g.Get("/receipts", o.listRecallReceipts)
	g.Get("/receipts/:id", o.getRecallReceipt)

	// Per-memory Pure-PQ ML-DSA-65 signed audit chain.
	g.Get("/audit/:id", o.getAuditChain)
	g.Post("/audit/:id/verify", o.verifyAuditChain)

	// Content-addressed anti-poisoning commit DAG (log, diff, checkout, revert).
	g.Post("/commits", o.createCommit, zip.WithStatus(http.StatusCreated))
	g.Get("/commits/:id/log", o.commitLog)
	g.Get("/commits/:id/diff", o.commitDiff)
	g.Get("/commits/:id/checkout/:hash", o.checkoutCommit)
	g.Post("/commits/:id/revert", o.revertCommit, zip.WithStatus(http.StatusCreated))

	// Session memory injection forensic ledger.
	g.Post("/injections", o.recordInjection, zip.WithStatus(http.StatusCreated))
	g.Get("/injections", o.listInjections)

	// Compiled knowledge lifecycle + verbatim-span quote gate + derived backlinks.
	g.Post("/compiled", o.createCompiled, zip.WithStatus(http.StatusCreated))
	g.Get("/compiled", o.listCompiled)
	g.Get("/compiled/:id", o.getCompiled)
	g.Put("/compiled/:id", o.updateCompiled)
	g.Post("/compiled/:id/verify", o.verifyCompiled)
	g.Post("/compiled/:id/publish", o.publishCompiled)
	g.Get("/compiled/:id/backlinks", o.compiledBacklinks)

	// MIF 1.0 JSON-LD interop (NCZ MNEMOS & zoo.network memory banks).
	g.Get("/mif/export", o.exportMIF)
	g.Post("/mif/import", o.importMIF, zip.WithStatus(http.StatusCreated))
}

func (o ops) memStore(ctx context.Context) (string, *store, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", nil, err
	}
	if idx == nil {
		return "", nil, zip.Errorf(http.StatusServiceUnavailable, "knowledge store not mounted")
	}
	st, err := idx.storeFor(org)
	if err != nil {
		return "", nil, err
	}
	return org, st, nil
}

func actorID(ctx context.Context) string {
	if s := subject(ctx); s != "" {
		return s
	}
	if c, ok := cloud.Request(ctx); ok {
		if e := strings.TrimSpace(c.UserEmail()); e != "" {
			return e
		}
	}
	return strings.TrimSpace(cloud.Who(ctx).User)
}

// ── Commits & Audit Chain ─────────────────────────────────────────────────────

type createCommitIn struct {
	// MemoryID uniquely identifies the memory within the caller's org. Generated if empty on create.
	MemoryID string `json:"memory_id,omitempty"`
	// ChangeType classifies the commit: create, update, delete, revert, or compile. Defaults to create/update.
	ChangeType memproof.ChangeType `json:"change_type,omitempty"`
	// Title is the short display label for this memory revision.
	Title string `json:"title,omitempty"`
	// Content is the immutable memory body hashed into commit_hash.
	Content string `json:"content"`
	// Metadata is optional JSON metadata serialized into commit_hash.
	Metadata string `json:"metadata,omitempty"`
	// AuditRequired enforces fail-closed transactional rollback if ML-DSA-65 audit signing fails. Defaults to true.
	AuditRequired *bool `json:"audit_required,omitempty"`
}

type commitWithAuditOut struct {
	// Commit is the immutable content-addressed memory commit created.
	Commit memproof.MemoryCommit `json:"commit"`
	// AuditEntry is the Pure-PQ ML-DSA-65 signed audit chain link recorded atomically with Commit.
	AuditEntry *memproof.AuditEntry `json:"audit_entry,omitempty"`
}

// CreateMemoryCommit appends an immutable content-addressed commit to a memory's
// DAG and atomically chains a FIPS 204 ML-DSA-65 signed audit entry. When
// audit_required is true (the default), any signing or audit write failure rolls
// back the entire transaction so no unaudited mutation can ever land.
func (o ops) createCommit(ctx context.Context, in *createCommitIn) (*commitWithAuditOut, error) {
	org, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	memID := strings.TrimSpace(in.MemoryID)
	if memID == "" {
		memID = mint.ID("mem")
	}
	ct := in.ChangeType
	if ct == "" {
		if _, exists, err := st.latestCommit(ctx, memID); err == nil && exists {
			ct = memproof.ChangeUpdate
		} else {
			ct = memproof.ChangeCreate
		}
	}
	if !ct.Valid() {
		return nil, zip.ErrBadRequest("invalid change_type: must be create, update, delete, revert, or compile")
	}
	auditReq := true
	if in.AuditRequired != nil {
		auditReq = *in.AuditRequired
	}
	signer, sErr := orgSigner(org)
	if sErr != nil && auditReq {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "memory audit signer unavailable (audit_required=true): %v", sErr)
	}
	commit, entry, err := st.writeCommit(ctx, commitWrite{
		MemoryID:      memID,
		ChangeType:    ct,
		Title:         in.Title,
		Content:       in.Content,
		Metadata:      in.Metadata,
		Actor:         actorID(ctx),
		AuditRequired: auditReq,
	}, signer)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
	return &commitWithAuditOut{Commit: commit, AuditEntry: entry}, nil
}

type commitLogIn struct {
	// ID is the memory_id from the URL path.
	ID string `json:"id" path:"id"`
	// Limit bounds the number of commits returned, newest first (default 50, max 200).
	Limit int `json:"limit,omitempty"`
}

type commitLogOut struct {
	// MemoryID identifies the memory whose commit history was queried.
	MemoryID string `json:"memory_id"`
	// Commits holds the immutable commits in reverse chronological order (newest first).
	Commits []memproof.MemoryCommit `json:"commits"`
	// Total is the number of commits returned.
	Total int `json:"total"`
}

// GetMemoryCommitLog returns the immutable content-addressed version history
// (newest first) for one memory.
func (o ops) commitLog(ctx context.Context, in *commitLogIn) (*commitLogOut, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	commits, err := st.commitLog(ctx, strings.TrimSpace(in.ID), in.Limit)
	if err != nil {
		return nil, err
	}
	return &commitLogOut{MemoryID: strings.TrimSpace(in.ID), Commits: commits, Total: len(commits)}, nil
}

type commitDiffIn struct {
	// ID is the memory_id from the URL path.
	ID string `json:"id" path:"id"`
	// From is the base commit_hash (defaults to parent of To when omitted).
	From string `json:"from,omitempty"`
	// To is the target commit_hash (defaults to HEAD when omitted).
	To string `json:"to,omitempty"`
}

// DiffMemoryCommits computes a deterministic line-level and metadata diff between
// two immutable commits of a memory.
func (o ops) commitDiff(ctx context.Context, in *commitDiffIn) (*memproof.CommitDiff, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	memID := strings.TrimSpace(in.ID)
	var toCommit memproof.MemoryCommit
	var ok bool
	if toHash := strings.TrimSpace(in.To); toHash != "" {
		toCommit, ok, err = st.getCommit(ctx, memID, toHash)
	} else {
		toCommit, ok, err = st.latestCommit(ctx, memID)
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zip.ErrNotFound("target commit not found")
	}
	fromHash := strings.TrimSpace(in.From)
	if fromHash == "" {
		fromHash = toCommit.ParentHash
	}
	var fromCommit memproof.MemoryCommit
	if fromHash != "" {
		fromCommit, ok, err = st.getCommit(ctx, memID, fromHash)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, zip.ErrNotFound("base commit not found")
		}
	}
	diff := memproof.DiffCommits(fromCommit, toCommit)
	return &diff, nil
}

type checkoutCommitIn struct {
	// ID is the memory_id from the URL path.
	ID string `json:"id" path:"id"`
	// Hash is the immutable commit_hash to check out from the URL path.
	Hash string `json:"hash" path:"hash"`
}

// CheckoutMemoryCommit returns the exact verified immutable snapshot of a memory
// at commit_hash, failing closed if the stored hash does not match its content.
func (o ops) checkoutCommit(ctx context.Context, in *checkoutCommitIn) (*memproof.MemoryCommit, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	c, ok, err := st.getCommit(ctx, strings.TrimSpace(in.ID), strings.TrimSpace(in.Hash))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zip.ErrNotFound("commit not found")
	}
	if err := memproof.VerifyCommitHash(c); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "commit integrity failure: %v", err)
	}
	return &c, nil
}

type revertCommitIn struct {
	// ID is the memory_id from the URL path.
	ID string `json:"id" path:"id"`
	// TargetCommitHash is the historical commit_hash whose state should be restored as a new revert commit.
	TargetCommitHash string `json:"target_commit_hash"`
	// AuditRequired enforces fail-closed rollback on audit signing failure (default true).
	AuditRequired *bool `json:"audit_required,omitempty"`
}

// RevertMemoryCommit restores a historical commit snapshot by appending a new
// immutable revert commit on top of HEAD (never rewriting history) and signing
// the revert into the per-memory ML-DSA-65 audit chain.
func (o ops) revertCommit(ctx context.Context, in *revertCommitIn) (*commitWithAuditOut, error) {
	org, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	target := strings.TrimSpace(in.TargetCommitHash)
	if target == "" {
		return nil, zip.ErrBadRequest("target_commit_hash is required")
	}
	auditReq := true
	if in.AuditRequired != nil {
		auditReq = *in.AuditRequired
	}
	signer, sErr := orgSigner(org)
	if sErr != nil && auditReq {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "memory audit signer unavailable: %v", sErr)
	}
	commit, entry, err := st.revertCommit(ctx, strings.TrimSpace(in.ID), target, actorID(ctx), signer, auditReq)
	if errors.Is(err, errCommitNotFound) {
		return nil, zip.ErrNotFound("target commit not found")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
	return &commitWithAuditOut{Commit: commit, AuditEntry: entry}, nil
}

type memoryIDPathIn struct {
	// ID is the memory_id from the URL path.
	ID string `json:"id" path:"id"`
}

type auditChainOut struct {
	// MemoryID identifies the memory whose signed audit chain was read.
	MemoryID string `json:"memory_id"`
	// Valid is true when every sequence, prev_entry_hash, entry_hash, and ML-DSA-65 signature verifies.
	Valid bool `json:"valid"`
	// Error explains the first verification failure when Valid is false.
	Error string `json:"error,omitempty"`
	// Entries holds the chronological per-memory signed audit chain entries.
	Entries []memproof.AuditEntry `json:"entries"`
	// Total is the number of audit entries in the chain.
	Total int `json:"total"`
}

// GetMemoryAuditChain returns the full per-memory hash-chained ML-DSA-65 audit
// trail alongside its cryptographic verification status.
func (o ops) getAuditChain(ctx context.Context, in *memoryIDPathIn) (*auditChainOut, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	memID := strings.TrimSpace(in.ID)
	entries, err := st.listAuditChain(ctx, memID)
	if err != nil {
		return nil, err
	}
	verifyErr := memproof.VerifyAuditChain(entries)
	out := &auditChainOut{
		MemoryID: memID,
		Valid:    verifyErr == nil,
		Entries:  entries,
		Total:    len(entries),
	}
	if verifyErr != nil {
		out.Error = verifyErr.Error()
	}
	return out, nil
}

type auditVerifyOut struct {
	// MemoryID identifies the audited memory.
	MemoryID string `json:"memory_id"`
	// Valid is true when every entry hash, chain link, and ML-DSA-65 signature passed verification.
	Valid bool `json:"valid"`
	// EntriesChecked is the total number of chain links verified.
	EntriesChecked int `json:"entries_checked"`
	// Error describes the exact integrity failure when Valid is false.
	Error string `json:"error,omitempty"`
}

// VerifyMemoryAuditChain cryptographically validates a memory's entire SHA-256
// hash chain and FIPS 204 ML-DSA-65 signatures from GenesisHash to HEAD.
func (o ops) verifyAuditChain(ctx context.Context, in *memoryIDPathIn) (*auditVerifyOut, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	memID := strings.TrimSpace(in.ID)
	entries, err := st.listAuditChain(ctx, memID)
	if err != nil {
		return nil, err
	}
	verr := memproof.VerifyAuditChain(entries)
	out := &auditVerifyOut{
		MemoryID:       memID,
		Valid:          verr == nil,
		EntriesChecked: len(entries),
	}
	if verr != nil {
		out.Error = verr.Error()
	}
	return out, nil
}

// ── Signed Recall Search, Receipts & O11y Provenance ──────────────────────────

type memorySearchIn struct {
	// Query is the search query text. Required.
	Query string `json:"query"`
	// Limit bounds the returned memory hits (default 10, max 50).
	Limit int `json:"limit,omitempty"`
	// SessionID optionally binds recalled commits to an agent session in session_memory_injections.
	SessionID string `json:"session_id,omitempty"`
	// TraceID optionally links the O11y provenance event to an active trace.
	TraceID string `json:"trace_id,omitempty"`
	// RunID optionally links the O11y provenance event to a Hanzo Science run.
	RunID string `json:"run_id,omitempty"`
}

type memorySearchHit struct {
	// MemoryID uniquely identifies the matched memory.
	MemoryID string `json:"memory_id"`
	// CommitHash is the exact immutable commit_hash returned.
	CommitHash string `json:"commit_hash"`
	// Version is the commit revision number.
	Version int64 `json:"version"`
	// Title is the memory title at this commit.
	Title string `json:"title,omitempty"`
	// Content is the memory content at this commit.
	Content string `json:"content"`
	// Rank is the 1-based retrieval rank.
	Rank int `json:"rank"`
	// Score is the relevance score for this query.
	Score float64 `json:"score"`
}

type memorySearchOut struct {
	// Hits holds the ranked memories matching Query.
	Hits []memorySearchHit `json:"hits"`
	// RecallReceipt is the FIPS 204 ML-DSA-65 signed receipt proving exact query, hit order, and commit hashes.
	RecallReceipt memproof.RecallReceipt `json:"recall_receipt"`
}

// SearchMemories searches the caller org's immutable memory commits and returns
// a FIPS 204 ML-DSA-65 Signed Recall Receipt. When session_id is supplied, every
// recalled commit is recorded in session_memory_injections, and a verified
// provenance span event is emitted to Hanzo O11y.
func (o ops) memorySearch(ctx context.Context, in *memorySearchIn) (*memorySearchOut, error) {
	org, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	q := strings.TrimSpace(in.Query)
	if q == "" {
		return nil, zip.ErrBadRequest("query is required")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	commits, err := st.allLatestCommits(ctx)
	if err != nil {
		return nil, err
	}
	tokens := queryTokens(q)
	type scored struct {
		c     memproof.MemoryCommit
		score float64
	}
	var matches []scored
	for _, c := range commits {
		if c.ChangeType == memproof.ChangeDelete {
			continue
		}
		hay := strings.ToLower(c.Title + " " + c.Content)
		matched := 0
		for _, tok := range tokens {
			if strings.Contains(hay, tok) {
				matched++
			}
		}
		if matched > 0 {
			matches = append(matches, scored{c: c, score: float64(matched) / float64(len(tokens))})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].c.MemoryID < matches[j].c.MemoryID
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}

	hits := make([]memorySearchHit, len(matches))
	rHits := make([]memproof.RecallHit, len(matches))
	for i, m := range matches {
		rank := i + 1
		hits[i] = memorySearchHit{
			MemoryID:   m.c.MemoryID,
			CommitHash: m.c.CommitHash,
			Version:    m.c.Version,
			Title:      m.c.Title,
			Content:    m.c.Content,
			Rank:       rank,
			Score:      m.score,
		}
		rHits[i] = memproof.RecallHit{
			MemoryID:   m.c.MemoryID,
			CommitHash: m.c.CommitHash,
			Rank:       rank,
			Score:      m.score,
		}
	}

	receipt, err := o.signAndRecordRecall(ctx, org, st, q, strings.TrimSpace(in.SessionID), strings.TrimSpace(in.TraceID), strings.TrimSpace(in.RunID), rHits)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "sign recall receipt: %v", err)
	}
	return &memorySearchOut{Hits: hits, RecallReceipt: receipt}, nil
}

func (o ops) signAndRecordRecall(ctx context.Context, org string, st *store, query, sessionID, traceID, runID string, rHits []memproof.RecallHit) (memproof.RecallReceipt, error) {
	signer, err := orgSigner(org)
	if err != nil {
		return memproof.RecallReceipt{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	receipt := memproof.RecallReceipt{
		ReceiptID: mint.ID("mrcpt"),
		Tenant:    org,
		SessionID: sessionID,
		QueryHash: memproof.HashQuery(query),
		Hits:      rHits,
		Timestamp: now,
	}
	if err := memproof.SignRecallReceipt(signer, &receipt); err != nil {
		return memproof.RecallReceipt{}, err
	}
	if err := st.saveRecallReceipt(ctx, receipt); err != nil {
		return memproof.RecallReceipt{}, err
	}
	if sessionID != "" {
		for _, h := range rHits {
			_, _ = st.recordInjection(ctx, SessionInjection{
				SessionID:      sessionID,
				MemoryID:       h.MemoryID,
				CommitHash:     h.CommitHash,
				ReceiptID:      receipt.ReceiptID,
				RelevanceScore: h.Score,
				InjectedAt:     now,
			})
		}
	}
	emitRecallProvenance(org, actorID(ctx), traceID, runID, receipt)
	return receipt, nil
}

func emitRecallProvenance(org, actor, traceID, runID string, r memproof.RecallReceipt) {
	rawReceipt, _ := json.Marshal(r)
	attrs := []client.Signal{
		{Name: "gen_ai.system", Value: "hanzo.memory"},
		{Name: "gen_ai.hanzo.memory.receipt_id", Value: r.ReceiptID},
		{Name: "gen_ai.hanzo.memory.receipt_digest", Value: r.Digest},
		{Name: "gen_ai.hanzo.memory.query_hash", Value: r.QueryHash},
		{Name: "gen_ai.hanzo.memory.commits", Value: strings.Join(memproof.CommitOrder(r), ",")},
		{Name: "gen_ai.hanzo.memory.signature_alg", Value: r.SignatureAlg},
		{Name: "gen_ai.hanzo.memory.receipt_json", Value: string(rawReceipt)},
	}
	if r.SessionID != "" {
		attrs = append(attrs, client.Signal{Name: "session.id", Value: r.SessionID})
	}
	if traceID != "" {
		attrs = append(attrs, client.Signal{Name: "trace.id", Value: traceID})
	}
	if runID != "" {
		attrs = append(attrs, client.Signal{Name: "science.run_id", Value: runID})
	}
	fn := emitEvent
	if fn == nil {
		return
	}
	in := &client.EventIn{
		Name:       "memory_recall",
		Product:    "knowledge",
		Subject:    actor,
		At:         r.Timestamp,
		Attributes: attrs,
		ID:         r.ReceiptID,
	}
	go func() {
		defer func() { _ = recover() }()
		ectx, cancel := context.WithTimeout(cloud.For(context.Background(), org), 3*time.Second)
		defer cancel()
		_, _ = fn(ectx, in)
	}()
}

func queryTokens(q string) []string {
	fields := strings.Fields(strings.ToLower(q))
	seen := make(map[string]bool, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.Trim(f, ".,;:!?\"'()[]{}")
		if f != "" && !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

func contentDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type verifyRecallReceiptIn struct {
	// Receipt is the signed recall receipt to verify. Optional if ReceiptID is supplied.
	Receipt *memproof.RecallReceipt `json:"receipt,omitempty"`
	// ReceiptID looks up a stored recall receipt by ID when Receipt is omitted.
	ReceiptID string `json:"receipt_id,omitempty"`
	// ExpectedPublicKey optionally pins the expected base64 ML-DSA-65 signer public key.
	ExpectedPublicKey string `json:"expected_public_key,omitempty"`
}

type verifyRecallReceiptOut struct {
	// Valid is true when canonical digest and FIPS 204 ML-DSA-65 signature both verify.
	Valid bool `json:"valid"`
	// ReceiptID is the verified receipt's identifier.
	ReceiptID string `json:"receipt_id,omitempty"`
	// Digest is the recomputed canonical SHA-256 recall digest.
	Digest string `json:"digest,omitempty"`
	// Algorithm is the verified signature algorithm ("ML-DSA-65").
	Algorithm string `json:"algorithm,omitempty"`
	// KeyID is the signer's mldsa65 fingerprint.
	KeyID string `json:"key_id,omitempty"`
	// CommitOrder lists the exact ordered memory_id@commit_hash sequence proven by the receipt.
	CommitOrder []string `json:"commit_order,omitempty"`
	// Error describes why verification failed when Valid is false.
	Error string `json:"error,omitempty"`
}

// VerifyRecallReceipt cryptographically verifies a Pure-PQ ML-DSA-65 Signed
// Recall Receipt (canonical digest over query_hash, ordered hits, timestamp,
// tenant, and session_id plus ML-DSA-65 signature).
func (o ops) verifyRecallReceipt(ctx context.Context, in *verifyRecallReceiptIn) (*verifyRecallReceiptOut, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	var rcpt memproof.RecallReceipt
	if in.Receipt != nil {
		rcpt = *in.Receipt
	} else if rid := strings.TrimSpace(in.ReceiptID); rid != "" {
		got, found, err := st.getRecallReceipt(ctx, rid)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, zip.ErrNotFound("recall receipt not found")
		}
		rcpt = got
	} else {
		return nil, zip.ErrBadRequest("receipt or receipt_id is required")
	}

	verr := memproof.VerifyRecallReceipt(rcpt, in.ExpectedPublicKey)
	out := &verifyRecallReceiptOut{
		Valid:       verr == nil,
		ReceiptID:   rcpt.ReceiptID,
		Digest:      rcpt.Digest,
		Algorithm:   rcpt.SignatureAlg,
		KeyID:       rcpt.KeyID,
		CommitOrder: memproof.CommitOrder(rcpt),
	}
	if verr != nil {
		out.Error = verr.Error()
	}
	return out, nil
}

type listReceiptsIn struct {
	// SessionID filters recall receipts to one agent session.
	SessionID string `json:"session_id,omitempty"`
	// Limit bounds the number of receipts returned (default 50, max 200).
	Limit int `json:"limit,omitempty"`
}

type listReceiptsOut struct {
	// Receipts holds the matching signed recall receipts, newest first.
	Receipts []memproof.RecallReceipt `json:"receipts"`
	// Total is the number of receipts returned.
	Total int `json:"total"`
}

// ListRecallReceipts lists stored Signed Recall Receipts for the caller's org.
func (o ops) listRecallReceipts(ctx context.Context, in *listReceiptsIn) (*listReceiptsOut, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	list, err := st.listRecallReceipts(ctx, strings.TrimSpace(in.SessionID), in.Limit)
	if err != nil {
		return nil, err
	}
	return &listReceiptsOut{Receipts: list, Total: len(list)}, nil
}

type receiptIDIn struct {
	// ID is the receipt_id from the URL path.
	ID string `json:"id" path:"id"`
}

// GetRecallReceipt fetches one stored Signed Recall Receipt by ID.
func (o ops) getRecallReceipt(ctx context.Context, in *receiptIDIn) (*memproof.RecallReceipt, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	r, found, err := st.getRecallReceipt(ctx, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("recall receipt not found")
	}
	return &r, nil
}

// ── Session Memory Injection Ledger ───────────────────────────────────────────

type recordInjectionIn struct {
	// SessionID identifies the agent session that received the memory context. Required.
	SessionID string `json:"session_id"`
	// MemoryID identifies the injected memory. Required.
	MemoryID string `json:"memory_id"`
	// CommitHash pins the exact immutable commit_hash injected. Required.
	CommitHash string `json:"commit_hash"`
	// ReceiptID optionally links to the Signed Recall Receipt that returned this commit.
	ReceiptID string `json:"receipt_id,omitempty"`
	// RelevanceScore is the retrieval relevance score at injection time.
	RelevanceScore float64 `json:"relevance_score,omitempty"`
}

// RecordSessionInjection logs one memory commit injected into an agent session
// so poisoned or stale memories can always be traced back to affected sessions.
func (o ops) recordInjection(ctx context.Context, in *recordInjectionIn) (*SessionInjection, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.SessionID) == "" || strings.TrimSpace(in.MemoryID) == "" || strings.TrimSpace(in.CommitHash) == "" {
		return nil, zip.ErrBadRequest("session_id, memory_id, and commit_hash are required")
	}
	saved, err := st.recordInjection(ctx, SessionInjection{
		SessionID:      strings.TrimSpace(in.SessionID),
		MemoryID:       strings.TrimSpace(in.MemoryID),
		CommitHash:     strings.TrimSpace(in.CommitHash),
		ReceiptID:      strings.TrimSpace(in.ReceiptID),
		RelevanceScore: in.RelevanceScore,
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

type listInjectionsIn struct {
	// SessionID filters injections to one agent session.
	SessionID string `json:"session_id,omitempty"`
	// MemoryID filters injections to one memory (blast-radius forensics).
	MemoryID string `json:"memory_id,omitempty"`
	// CommitHash filters injections to one exact commit_hash (poisoned-commit forensics).
	CommitHash string `json:"commit_hash,omitempty"`
	// ReceiptID filters injections to one Signed Recall Receipt.
	ReceiptID string `json:"receipt_id,omitempty"`
	// Limit bounds the number of rows returned (default 100, max 500).
	Limit int `json:"limit,omitempty"`
}

type listInjectionsOut struct {
	// Injections holds matching session injection ledger entries, newest first.
	Injections []SessionInjection `json:"injections"`
	// AffectedSessions lists the deduplicated session IDs that saw the matched commits.
	AffectedSessions []string `json:"affected_sessions"`
	// Total is the number of injection records returned.
	Total int `json:"total"`
}

// ListSessionInjections queries session_memory_injections by session_id,
// memory_id, commit_hash, or receipt_id for poisoned-memory blast-radius forensics.
func (o ops) listInjections(ctx context.Context, in *listInjectionsIn) (*listInjectionsOut, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := st.listInjections(ctx, injectionFilter{
		SessionID:  strings.TrimSpace(in.SessionID),
		MemoryID:   strings.TrimSpace(in.MemoryID),
		CommitHash: strings.TrimSpace(in.CommitHash),
		ReceiptID:  strings.TrimSpace(in.ReceiptID),
		Limit:      in.Limit,
	})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	sessions := make([]string, 0)
	for _, r := range rows {
		if !seen[r.SessionID] {
			seen[r.SessionID] = true
			sessions = append(sessions, r.SessionID)
		}
	}
	sort.Strings(sessions)
	return &listInjectionsOut{Injections: rows, AffectedSessions: sessions, Total: len(rows)}, nil
}
