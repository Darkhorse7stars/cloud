package research

// receipts.go — the ledger as a verifier reads it. A run receipt is an artifact the
// harness filed as kind "result" whose bytes are JSON naming a hanzo-run-receipt
// schema; research does not interpret it, it holds it and answers what a verifier
// asks of the ledger: when a hypothesis was registered and by whom, which runs have
// looked at a benchmark, and the receipts a lineage cites.

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

const (
	// receiptKind is the artifact kind a run receipt is filed under.
	receiptKind = "result"
	// receiptSchema is the prefix of the schema id a run receipt's JSON carries.
	receiptSchema = "hanzo-run-receipt/"
	// receiptPrefix is the artifact_id prefix that names the run a receipt records.
	receiptPrefix = "receipt-"
	// maxReceiptPage bounds a receipt listing.
	maxReceiptPage = 500
)

// receiptSchemaOf is the schema id of content when it is a run receipt.
func receiptSchemaOf(content []byte) (string, bool) {
	var head struct {
		Schema string `json:"schema"`
	}
	if json.Unmarshal(content, &head) != nil || !strings.HasPrefix(head.Schema, receiptSchema) {
		return "", false
	}
	return head.Schema, true
}

// receipt is one stored run receipt: its artifact record, its schema id and its bytes.
type receipt struct {
	art     artRecord
	schema  string
	content []byte
}

// run is the run the receipt records: the artifact's run_id, else its artifact_id
// without the receipt- prefix.
func (r receipt) run() string {
	if r.art.RunID != "" {
		return r.art.RunID
	}
	return strings.TrimPrefix(r.art.ArtifactID, receiptPrefix)
}

// receiptsIn narrows a receipt listing. All are query parameters.
type receiptsIn struct {
	// Project narrows to one project. Empty takes the caller's project scope.
	Project string `json:"project"`
	// Run narrows to the receipts of one run, by its id.
	Run string `json:"run"`
	// SHA256 narrows to one receipt by its content address, with or without the
	// sha256: prefix.
	SHA256 string `json:"sha256"`
	// Since bounds the listing to receipts stored at or after this unix second.
	Since int64 `json:"since"`
}

// ReceiptRow is one run receipt the ledger holds.
type ReceiptRow struct {
	// SHA256 is the receipt's content address. GET /v1/research/artifacts/{sha256}
	// returns its bytes.
	SHA256 string `json:"sha256"`
	// Ref is the content address as sha256:<hash>.
	Ref string `json:"ref"`
	// ArtifactID is the id the producer gave the receipt, receipt-<run id> by convention.
	ArtifactID string `json:"artifact_id,omitempty"`
	// Run is the run the receipt records.
	Run string `json:"run,omitempty"`
	// Schema is the schema id the receipt's own JSON carries.
	Schema string `json:"schema"`
	// ReceivedAt is when research first stored it, unix seconds.
	ReceivedAt int64 `json:"received_at"`
	// Bytes is the receipt's size in bytes.
	Bytes int64 `json:"bytes"`
}

// receiptsOut is the receipt listing.
type receiptsOut struct {
	// Data are the receipts, newest first.
	Data []ReceiptRow `json:"data"`
	// Total is len(data).
	Total int `json:"total"`
}

// receiptsOf reads the project's receipts, newest first: every artifact of kind
// result whose bytes are JSON with a hanzo-run-receipt schema. keep narrows them.
func receiptsOf(ctx context.Context, st *store, project string, keep func(artRecord) bool) ([]receipt, error) {
	arts, err := st.allArt(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(arts, func(i, j int) bool {
		if arts[i].TS != arts[j].TS {
			return arts[i].TS > arts[j].TS
		}
		return arts[i].SHA256 < arts[j].SHA256
	})
	var out []receipt
	for _, a := range arts {
		if a.Kind != receiptKind || (project != "" && a.Project != project) || !keep(a) {
			continue
		}
		content, _, ok := st.artifactBlob(ctx, project, a.SHA256)
		if !ok {
			continue
		}
		if schema, ok := receiptSchemaOf(content); ok {
			out = append(out, receipt{art: a, schema: schema, content: content})
		}
	}
	return out, nil
}

// ListRunReceipts lists the run receipts the ledger holds for the caller's project,
// newest first: the artifacts filed as kind result whose bytes are JSON naming a
// hanzo-run-receipt schema. Each row carries the content address; the receipt itself
// is GET /v1/research/artifacts/{sha256}, byte for byte what was filed, so the
// address is the proof that nothing changed.
func (o ops) listReceipts(ctx context.Context, in *receiptsIn) (*receiptsOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	proj := strings.TrimSpace(in.Project)
	if proj == "" {
		proj = project(ctx)
	}
	run, sha := strings.TrimSpace(in.Run), bareDigest(in.SHA256)
	recs, err := receiptsOf(ctx, st, proj, func(a artRecord) bool {
		return (sha == "" || a.SHA256 == sha) && (in.Since <= 0 || a.TS >= in.Since)
	})
	if err != nil {
		return nil, o.failed("receipt read", org, err)
	}
	out := []ReceiptRow{}
	for _, r := range recs {
		if run != "" && r.run() != run {
			continue
		}
		if len(out) == maxReceiptPage {
			break
		}
		out = append(out, ReceiptRow{SHA256: r.art.SHA256, Ref: r.art.Ref, ArtifactID: r.art.ArtifactID, Run: r.run(), Schema: r.schema, ReceivedAt: r.art.ReceivedAt, Bytes: int64(len(r.content))})
	}
	return &receiptsOut{Data: out, Total: len(out)}, nil
}

// verifyIn is what a verifier asks the ledger about one receipt.
type verifyIn struct {
	// Project is the project the hypothesis and the receipts are read in. Empty
	// takes the caller's project scope. The benchmark's reports are read across the
	// org.
	Project string `json:"project"`
	// HypothesisID is the hypothesis the receipt's claim cites, sha256:<hex>. Empty
	// asks nothing about a hypothesis.
	HypothesisID string `json:"hypothesis_id"`
	// Benchmark is the benchmark the receipt reports on. Empty asks nothing about
	// its reports.
	Benchmark string `json:"benchmark"`
	// Receipts are the receipts the lineages cite, by content address, with or
	// without the sha256: prefix. Empty asks for none.
	Receipts []string `json:"receipts"`
}

// ReportTouch is one run that looked at a benchmark.
type ReportTouch struct {
	// Run is the run's id.
	Run string `json:"run"`
	// Split is the split the run recorded, empty when it recorded none.
	Split string `json:"split,omitempty"`
	// Items is null: research does not hold which items a run read, so a touch
	// counts as a look at all of them.
	Items []string `json:"items"`
}

// verifyOut is the ledger's answer: a section for each thing asked about, and
// none for what was not asked. A key absent from a section is not in the ledger.
type verifyOut struct {
	// Hypotheses holds the hypothesis asked about, by id, as the server registered
	// it: when, by whom, and the dataset digests fixed with it. Present when
	// hypothesis_id was given.
	Hypotheses *map[string]HypothesisRecord `json:"hypotheses,omitempty"`
	// Reports holds, for the benchmark asked about, every run ever filed on it in
	// any project of the org, retracted runs included, each once by its id. A run
	// counts when any version of it names the benchmark. Present when benchmark
	// was given.
	Reports *map[string][]ReportTouch `json:"reports,omitempty"`
	// Receipts holds each receipt asked about, by the address as it was asked, as
	// the JSON that was filed. Present when receipts were given; a receipt the
	// project does not hold is absent.
	Receipts *map[string]json.RawMessage `json:"receipts,omitempty"`
	// MemoryProvenance holds independent Pure-PQ ML-DSA-65 verification proofs for
	// every memory recall receipt embedded in the requested run receipts.
	MemoryProvenance *map[string][]MemoryReceiptProof `json:"memory_provenance,omitempty"`
}

// VerifyReceiptInput answers what a verifier needs of the ledger to check a run
// receipt: the hypothesis registration (when and by whom, both stamped by the
// server), the runs that have looked at the benchmark, and the stored receipts the
// lineages cite. Every answer is read from what research holds, never from the
// receipt under test.
//
// Example: {"hypothesis_id": "sha256:4a8b1f2c9d3e5a7b6c8d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d", "benchmark": "gpqa-diamond", "receipts": ["3f2a9c0e5b7d1f4a6c8e0b2d4f6a8c0e2b4d6f8a0c2e4b6d8f0a2c4e6b8d0f2a"]}
func (o ops) verifyInput(ctx context.Context, in *verifyIn) (*verifyOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	proj := strings.TrimSpace(in.Project)
	if proj == "" {
		proj = project(ctx)
	}
	out := &verifyOut{}
	if id := strings.TrimSpace(in.HypothesisID); id != "" {
		hyps, err := loadAll[hypothesisRecord](ctx, st, kindHypothesis)
		if err != nil {
			return nil, o.failed("hypothesis read", org, err)
		}
		rows := map[string]HypothesisRecord{}
		for _, h := range canonical(hyps) {
			if h.Project == proj && strings.EqualFold(h.HypothesisID, id) {
				rows[id] = h.wire()
			}
		}
		out.Hypotheses = &rows
	}
	if b := gateID(in.Benchmark); b != "" {
		runs, err := loadAll[runRecord](ctx, st, kindRun)
		if err != nil {
			return nil, o.failed("run read", org, err)
		}
		newest := map[string]runRecord{}
		for _, r := range runs {
			if cur, ok := newest[r.ID]; gateID(r.Benchmark) == b && (!ok || r.Seq > cur.Seq) {
				newest[r.ID] = r
			}
		}
		touches := []ReportTouch{}
		for _, r := range newest {
			touches = append(touches, ReportTouch{Run: r.ID, Split: r.Split})
		}
		sort.Slice(touches, func(i, j int) bool { return touches[i].Run < touches[j].Run })
		out.Reports = &map[string][]ReportTouch{strings.TrimSpace(in.Benchmark): touches}
	}
	if len(in.Receipts) > 0 {
		if len(in.Receipts) > maxReceiptPage {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "receipts names at most %d receipts", maxReceiptPage)
		}
		want := map[string]bool{}
		for _, s := range in.Receipts {
			want[bareDigest(s)] = true
		}
		recs, err := receiptsOf(ctx, st, proj, func(a artRecord) bool { return want[a.SHA256] })
		if err != nil {
			return nil, o.failed("receipt read", org, err)
		}
		held := map[string]json.RawMessage{}
		for _, r := range recs {
			held[r.art.SHA256] = json.RawMessage(r.content)
		}
		rows := map[string]json.RawMessage{}
		memProv := map[string][]MemoryReceiptProof{}
		for _, s := range in.Receipts {
			key := strings.TrimSpace(s)
			if c, ok := held[bareDigest(s)]; ok {
				rows[key] = c
				if proofs, has := verifyEmbeddedMemoryReceipts(c); has {
					memProv[key] = proofs
				}
			}
		}
		out.Receipts = &rows
		if len(memProv) > 0 {
			out.MemoryProvenance = &memProv
		}
	}
	return out, nil
}

// receiptRoutes mounts the ledger surface a verifier reads under /v1/research.
func receiptRoutes(app cloud.Router, o ops) {
	g := app.Group("/v1/research")
	g.Get("/receipts", o.listReceipts)
	g.Post("/verify-input", o.verifyInput)
}
