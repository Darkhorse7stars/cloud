package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/memproof"
	"zap-proto.io/zip"
)

// ── Compiled Knowledge Lifecycle + Verbatim Quote Gate + Backlinks ────────────

type createCompiledIn struct {
	// ID is an optional client-specified compiled record identifier.
	ID string `json:"id,omitempty"`
	// Title is the heading for this compiled knowledge record. Required.
	Title string `json:"title"`
	// Body is the synthesized prose summary. Required.
	Body string `json:"body"`
	// Claims holds verbatim-grounded claims; every quote must be a byte-exact substring of its cited memory.
	Claims []memproof.CompiledClaim `json:"claims"`
	// Edges holds explicit outgoing links_to, cites, or supersedes edges.
	Edges []memproof.CompiledEdge `json:"edges,omitempty"`
	// SourceMemoryIDs restricts the allowed input source memory set (defaults to unique IDs in Claims).
	SourceMemoryIDs []string `json:"source_memory_ids,omitempty"`
}

// CreateCompiledKnowledge validates a compiled draft through the hard
// verbatim-span quote firewall (ValidateCompiledDrafts) and stores it in draft
// state with an optimistic content_hash lock and ML-DSA-65 audit entry.
func (o ops) createCompiled(ctx context.Context, in *createCompiledIn) (*memproof.CompiledRecord, error) {
	org, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Body) == "" {
		return nil, zip.ErrBadRequest("title and body are required")
	}
	inputIDs := in.SourceMemoryIDs
	if len(inputIDs) == 0 {
		inputIDs = memproof.UniqueSourceIDs(in.Claims)
	}
	sources, err := st.resolveSources(ctx, inputIDs)
	if err != nil {
		return nil, err
	}
	signer, err := orgSigner(org)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "memory signer unavailable: %v", err)
	}
	rec, err := st.createCompiled(ctx, memproof.CompiledRecord{
		ID:     strings.TrimSpace(in.ID),
		Title:  in.Title,
		Body:   in.Body,
		Claims: in.Claims,
		Edges:  in.Edges,
	}, sources, actorID(ctx), signer, true)
	if err != nil {
		if isQuoteValidationErr(err) {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "%v", err)
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
	return &rec, nil
}

type listCompiledIn struct {
	// Status optionally filters compiled records to draft, verified, or published.
	Status string `json:"status,omitempty"`
}

type listCompiledOut struct {
	// Records holds the matching compiled knowledge records.
	Records []memproof.CompiledRecord `json:"records"`
	// Total is the number of records returned.
	Total int `json:"total"`
}

// ListCompiledKnowledge lists compiled knowledge records for the caller's org.
func (o ops) listCompiled(ctx context.Context, in *listCompiledIn) (*listCompiledOut, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	status := strings.TrimSpace(in.Status)
	if status != "" && !memproof.CompiledStatus(status).Valid() {
		return nil, zip.ErrBadRequest("invalid status: must be draft, verified, or published")
	}
	list, err := st.listCompiled(ctx, status)
	if err != nil {
		return nil, err
	}
	return &listCompiledOut{Records: list, Total: len(list)}, nil
}

type compiledIDIn struct {
	// ID is the compiled record identifier from the URL path.
	ID string `json:"id" path:"id"`
}

type compiledDetailOut struct {
	// Record is the compiled knowledge record.
	Record memproof.CompiledRecord `json:"record"`
	// Backlinks holds incoming links_to, cites, and supersedes edges derived dynamically at query time.
	Backlinks []memproof.Backlink `json:"backlinks"`
}

// GetCompiledKnowledge returns one compiled knowledge record alongside its
// query-time derived backlinks.
func (o ops) getCompiled(ctx context.Context, in *compiledIDIn) (*compiledDetailOut, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	rec, found, err := st.getCompiled(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("compiled record not found")
	}
	all, err := st.listCompiled(ctx, "")
	if err != nil {
		return nil, err
	}
	bl := memproof.DeriveBacklinks(id, all)
	if bl == nil {
		bl = []memproof.Backlink{}
	}
	return &compiledDetailOut{Record: rec, Backlinks: bl}, nil
}

type updateCompiledIn struct {
	// ID is the compiled record identifier from the URL path.
	ID string `json:"id" path:"id"`
	// ExpectedContentHash is the optimistic concurrency lock token matching the current content_hash. Required.
	ExpectedContentHash string `json:"expected_content_hash"`
	// Title is the updated heading. Required.
	Title string `json:"title"`
	// Body is the updated summary prose. Required.
	Body string `json:"body"`
	// Claims holds the updated verbatim-grounded claims.
	Claims []memproof.CompiledClaim `json:"claims"`
	// Edges holds the updated outgoing semantic edges.
	Edges []memproof.CompiledEdge `json:"edges,omitempty"`
	// SourceMemoryIDs restricts allowed source memories (defaults to unique IDs in Claims).
	SourceMemoryIDs []string `json:"source_memory_ids,omitempty"`
}

// UpdateCompiledKnowledge applies a manual edit guarded by an optimistic
// content_hash lock (409 on stale hash), re-runs the verbatim-span quote gate,
// and demotes verified or published records back to draft.
func (o ops) updateCompiled(ctx context.Context, in *updateCompiledIn) (*memproof.CompiledRecord, error) {
	org, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ExpectedContentHash) == "" {
		return nil, zip.ErrBadRequest("expected_content_hash is required for optimistic locking")
	}
	inputIDs := in.SourceMemoryIDs
	if len(inputIDs) == 0 {
		inputIDs = memproof.UniqueSourceIDs(in.Claims)
	}
	sources, err := st.resolveSources(ctx, inputIDs)
	if err != nil {
		return nil, err
	}
	signer, err := orgSigner(org)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "memory signer unavailable: %v", err)
	}
	rec, err := st.updateCompiled(ctx, strings.TrimSpace(in.ID), in.ExpectedContentHash,
		in.Title, in.Body, in.Claims, in.Edges, sources, actorID(ctx), signer, true)
	if err != nil {
		return nil, mapCompiledErr(err)
	}
	return &rec, nil
}

type transitionCompiledIn struct {
	// ID is the compiled record identifier from the URL path.
	ID string `json:"id" path:"id"`
	// ExpectedContentHash is the optimistic concurrency lock token matching the current content_hash. Required.
	ExpectedContentHash string `json:"expected_content_hash"`
}

// VerifyCompiledKnowledge promotes a compiled record from draft to verified
// after verifying its optimistic content_hash lock and re-running the verbatim
// quote firewall against current source commits.
func (o ops) verifyCompiled(ctx context.Context, in *transitionCompiledIn) (*memproof.CompiledRecord, error) {
	return o.doTransitionCompiled(ctx, in, memproof.StatusVerified)
}

// PublishCompiledKnowledge promotes a verified compiled record to published
// (rejects draft records with 409 Conflict).
func (o ops) publishCompiled(ctx context.Context, in *transitionCompiledIn) (*memproof.CompiledRecord, error) {
	return o.doTransitionCompiled(ctx, in, memproof.StatusPublished)
}

func (o ops) doTransitionCompiled(ctx context.Context, in *transitionCompiledIn, target memproof.CompiledStatus) (*memproof.CompiledRecord, error) {
	org, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ExpectedContentHash) == "" {
		return nil, zip.ErrBadRequest("expected_content_hash is required")
	}
	signer, err := orgSigner(org)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "memory signer unavailable: %v", err)
	}
	rec, err := st.transitionCompiled(ctx, strings.TrimSpace(in.ID), in.ExpectedContentHash, target, actorID(ctx), signer, true)
	if err != nil {
		return nil, mapCompiledErr(err)
	}
	return &rec, nil
}

type backlinksOut struct {
	// TargetID is the record or memory ID whose incoming backlinks were derived.
	TargetID string `json:"target_id"`
	// Backlinks holds incoming links_to, cites, and supersedes edges derived at query time.
	Backlinks []memproof.Backlink `json:"backlinks"`
	// Total is the number of derived backlinks.
	Total int `json:"total"`
}

// GetCompiledBacklinks computes incoming links_to, cites, and supersedes edges
// dynamically at query time for any compiled record or memory ID.
func (o ops) compiledBacklinks(ctx context.Context, in *compiledIDIn) (*backlinksOut, error) {
	_, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	all, err := st.listCompiled(ctx, "")
	if err != nil {
		return nil, err
	}
	target := strings.TrimSpace(in.ID)
	bl := memproof.DeriveBacklinks(target, all)
	if bl == nil {
		bl = []memproof.Backlink{}
	}
	return &backlinksOut{TargetID: target, Backlinks: bl, Total: len(bl)}, nil
}

func isQuoteValidationErr(err error) bool {
	return errors.Is(err, memproof.ErrNoClaims) ||
		errors.Is(err, memproof.ErrUnknownSourceMemory) ||
		errors.Is(err, memproof.ErrEmptyQuote) ||
		errors.Is(err, memproof.ErrQuoteNotVerbatim) ||
		errors.Is(err, memproof.ErrInvalidQuoteOffsets) ||
		errors.Is(err, memproof.ErrInvalidEdgeRelation)
}

func mapCompiledErr(err error) error {
	switch {
	case errors.Is(err, errCompiledNotFound):
		return zip.ErrNotFound("compiled record not found")
	case errors.Is(err, errOptimisticConflict):
		return zip.Errorf(http.StatusConflict, "%v", err)
	case errors.Is(err, errInvalidTransition):
		return zip.Errorf(http.StatusConflict, "%v", err)
	case isQuoteValidationErr(err):
		return zip.Errorf(http.StatusUnprocessableEntity, "%v", err)
	default:
		return zip.Errorf(http.StatusInternalServerError, "%v", err)
	}
}

// ── MIF 1.0 JSON-LD Export / Import ───────────────────────────────────────────

type exportMIFIn struct {
	// IncludeReceipts includes recent ML-DSA-65 signed recall receipts in the MIF 1.0 archive when true.
	IncludeReceipts bool `json:"include_receipts,omitempty"`
}

// ExportMIF exports the caller org's latest memory commits, compiled records,
// derived semantic edges, and optional recall receipts as a MIF 1.0 JSON-LD
// bundle for interop with NCZ MNEMOS and zoo.network memory banks.
func (o ops) exportMIF(ctx context.Context, in *exportMIFIn) (*memproof.MIFBundle, error) {
	org, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	memories, err := st.allLatestCommits(ctx)
	if err != nil {
		return nil, err
	}
	compiled, err := st.listCompiled(ctx, "")
	if err != nil {
		return nil, err
	}
	var receipts []memproof.RecallReceipt
	if in.IncludeReceipts {
		receipts, err = st.listRecallReceipts(ctx, "", 100)
		if err != nil {
			return nil, err
		}
	}
	raw, err := memproof.ExportMIF(org, time.Now().UTC().Format(time.RFC3339Nano), memories, compiled, receipts)
	if err != nil {
		return nil, err
	}
	var bundle memproof.MIFBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return nil, err
	}
	return &bundle, nil
}

type importMIFOut struct {
	// ImportedMemories is the number of memory commits imported into the org's signed DAG.
	ImportedMemories int `json:"imported_memories"`
	// ImportedCompiled is the number of verbatim-verified compiled drafts imported.
	ImportedCompiled int `json:"imported_compiled"`
	// ImportedReceipts is the number of verified ML-DSA-65 recall receipts imported.
	ImportedReceipts int `json:"imported_receipts"`
}

// ImportMIF validates and imports a MIF 1.0 JSON-LD bundle (verifying commit
// hashes, verbatim quote grounding, and recall receipt signatures) into the
// caller org's signed memory DAG.
func (o ops) importMIF(ctx context.Context, in *memproof.MIFBundle) (*importMIFOut, error) {
	org, st, err := o.memStore(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, zip.ErrBadRequest("invalid MIF bundle JSON")
	}
	bundle, err := memproof.ImportMIF(raw)
	if err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%v", err)
	}
	signer, err := orgSigner(org)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "memory signer unavailable: %v", err)
	}
	actor := actorID(ctx)
	sources := make(map[string]memproof.SourceMemory, len(bundle.Memories))
	out := &importMIFOut{}
	for _, m := range bundle.Memories {
		ct := m.ChangeType
		if !ct.Valid() {
			ct = memproof.ChangeCreate
		}
		c, _, err := st.writeCommit(ctx, commitWrite{
			MemoryID:      m.MemoryID,
			ChangeType:    ct,
			Title:         m.Title,
			Content:       m.Content,
			Metadata:      m.Metadata,
			Actor:         actor,
			AuditRequired: true,
		}, signer)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "import memory %s: %v", m.MemoryID, err)
		}
		sources[c.MemoryID] = memproof.SourceMemory{MemoryID: c.MemoryID, CommitHash: c.CommitHash, Content: c.Content}
		out.ImportedMemories++
	}
	for _, rec := range bundle.Compiled {
		if _, err := st.createCompiled(ctx, rec, sources, actor, signer, true); err != nil {
			return nil, mapCompiledErr(err)
		}
		out.ImportedCompiled++
	}
	for _, r := range bundle.Receipts {
		if err := st.saveRecallReceipt(ctx, r); err == nil {
			out.ImportedReceipts++
		}
	}
	return out, nil
}
