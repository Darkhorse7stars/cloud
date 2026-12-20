package research

// derive.go — what the server decides for itself.
//
// holdout_blind, provenance_clean and was_replicated are statements about a run
// and the candidate it evaluated: that its design was fixed before it began, that
// what it trained on was checked against what it is scored on, that someone else
// measured the same thing. A client that sets them vouches for itself, so no write
// takes them. The server derives each from the records it holds, keeps the value
// beside the rule and the records it read (a Derivation), and the promotion gate
// (integrity.go) derives them again over the ledger as it stands, so a value
// stored when a run was filed never outlives the evidence it rested on.
//
//	holdout_blind     the hypothesis the run names was registered, by the server's
//	                  clock and its append sequence, before the run's reported start
//	                  and before the run was first filed, for the benchmark the run
//	                  measured and over the dataset digest it scored, and no run of
//	                  any project of the org, retracted or not, had scored that
//	                  dataset before the hypothesis was registered.
//	provenance_clean  the decontamination record the run (or its candidate) names
//	                  was produced by the eval service on the server, has a recorded filer, lives in this project, covers the run's
//	                  dataset digest and every training data digest the candidate
//	                  names, and its own counts show no 13-gram, semantic or
//	                  duplicate overlap. The record's own verdict flag is never read.
//	was_replicated    two runs that name the candidate, over the same study,
//	                  benchmark, split and dataset digest, were each filed by a
//	                  person signed in as themselves, under identities that share
//	                  nothing with each other or with the candidate's filer. An API
//	                  key, an application and an agent acting for a person do not count.
//
// What a derivation cannot reach is stated, not hidden: a run filed through the
// client door starts when the server received it, a run the eval service filed
// starts when the service accepted the request, and a decontamination record
// counts only when the eval service produced it on the server (a record a caller
// filed is a claim and shows as one in the basis).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"hanzo.ai/orm"
	"zap-proto.io/zip"
)

// The three attestations the server derives.
const (
	flagHoldoutBlind    = "holdout_blind"
	flagProvenanceClean = "provenance_clean"
	flagWasReplicated   = "was_replicated"
)

// What a decontamination record must show: the 13-gram window and the semantic
// ceiling the gate holds training to (hanzo autopilot decontam's defaults).
const (
	// producerEval is the Producer of an artifact the eval service made itself.
	producerEval = "eval"

	decontamMinNgram  = 13
	decontamMaxCosine = 0.55
)

// Derivation is how the server decided one attestation: its value, the rule that
// decided it, and what the rule read. A false value says why it is false.
type Derivation struct {
	// Flag is the attestation decided: holdout_blind, provenance_clean or was_replicated.
	Flag string `json:"flag"`
	// Value is what the server derived. False means not shown, which is not the same as shown to be violated.
	Value bool `json:"value"`
	// Rule names the rule that decided it, for example registered_before_start.
	Rule string `json:"rule"`
	// Basis is one sentence saying what the value rests on, or what is missing.
	Basis string `json:"basis"`
	// Refs names the records the rule read: hypothesis ids, decontamination record references and run ids.
	Refs []string `json:"refs"`
	// At is when the server derived it, RFC 3339 UTC.
	At string `json:"at"`
}

// derived is the value of one flag in a set of derivations; absent is false.
func derived(ds []Derivation, flag string) Derivation {
	for _, d := range ds {
		if d.Flag == flag {
			return d
		}
	}
	return Derivation{Flag: flag, Rule: "none", Basis: "not derived", Refs: []string{}}
}

// attested is the *bool a record stores for flag, from its derivations; null when
// none was made, which is not the same as false.
func attested(ds []Derivation, flag string) *bool {
	for _, d := range ds {
		if d.Flag == flag {
			v := d.Value
			return &v
		}
	}
	return nil
}

// reads is what a decision about runs reads once: the project's hypotheses and,
// on demand, the records a decontamination audit names. It reads through any
// orm.DB, a store or a transaction, so the write path and the gate derive from
// the same facts the same way.
type reads struct {
	ctx     context.Context
	db      orm.DB
	project string
	at      string
	hyps    map[string]hypothesisRecord
	audits  map[string]auditRead
	evs     []evidenceRecord
	evsRead bool
	looks   *looks
}

// auditRead is a stored record a provenance_audit_ref named. filer is who the
// store recorded as filing it; a record with none was not filed by a caller the
// store validated.
type auditRead struct {
	found    bool
	ref      string
	filer    string
	producer string
	content  []byte
}

// looks is when each dataset was first scored, over every run the org's store
// holds: any project, every version, retracted runs included. A run that recorded
// no dataset digest is a look at every dataset its benchmark has.
type looks struct {
	err      error
	byDigest map[string]int64
	byBench  map[string]int64
}

func benchKey(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func newReads(ctx context.Context, db orm.DB, project string) (*reads, error) {
	var recs []hypothesisRecord
	if _, err := db.Query(kindHypothesis).GetAll(ctx, &recs); err != nil {
		return nil, err
	}
	x := &reads{ctx: ctx, db: db, project: project, at: now(), hyps: map[string]hypothesisRecord{}, audits: map[string]auditRead{}}
	for _, h := range canonical(recs) {
		if h.Project == project {
			x.hyps[h.HypothesisID] = h
		}
	}
	return x, nil
}

// audit reads the stored record a reference names: an artifact by its digest, or
// evidence by its hash, its uri (the newest version) or its record id. A record
// of another project, or one that is not there, is not found.
func (x *reads) audit(ref string) auditRead {
	ref = strings.TrimSpace(ref)
	if a, ok := x.audits[ref]; ok {
		return a
	}
	a := auditRead{ref: ref}
	if ref != "" {
		a = x.find(ref)
	}
	x.audits[ref] = a
	return a
}

func (x *reads) find(ref string) auditRead {
	hex := strings.TrimPrefix(strings.ToLower(ref), "sha256:")
	var meta artRecord
	if x.db.Get(x.ctx, x.db.NewKey(kindArt, artKeyID(hex), 0, nil), &meta) == nil && meta.Project == x.project {
		var blob artBlob
		if x.db.Get(x.ctx, x.db.NewKey(kindArtBlob, artBlobKeyID(hex), 0, nil), &blob) == nil {
			return auditRead{found: true, ref: ref, filer: strings.TrimSpace(meta.FiledBy), producer: meta.Producer, content: blob.Content}
		}
	}
	if !x.evsRead {
		x.evsRead = true
		if _, err := x.db.Query(kindEvidence).GetAll(x.ctx, &x.evs); err != nil {
			x.evs = nil
		}
	}
	var pick evidenceRecord
	for _, e := range x.evs {
		if e.Project == x.project && (e.Hash == hex || e.URI == ref || e.id() == ref) && e.Version >= pick.Version {
			pick = e
		}
	}
	if pick.URI == "" {
		return auditRead{ref: ref}
	}
	var blob artBlob
	if x.db.Get(x.ctx, x.db.NewKey(kindArtBlob, artBlobKeyID(pick.Hash), 0, nil), &blob) != nil {
		return auditRead{ref: ref}
	}
	return auditRead{found: true, ref: ref, filer: strings.TrimSpace(pick.By), content: blob.Content}
}

// firstLook is the append sequence at which a run first scored dataset digest on
// benchmark, and whether any did. It reads every run version of the org once.
func (x *reads) firstLook(benchmark, digest string) (int64, bool, error) {
	if x.looks == nil {
		l := &looks{byDigest: map[string]int64{}, byBench: map[string]int64{}}
		var recs []runRecord
		if _, err := x.db.Query(kindRun).GetAll(x.ctx, &recs); err != nil {
			l.err = err
		}
		earlier := func(m map[string]int64, k string, seq int64) {
			if s, ok := m[k]; !ok || seq < s {
				m[k] = seq
			}
		}
		for _, r := range recs {
			if d := bareDigest(r.DatasetDigest); d != "" {
				earlier(l.byDigest, d, r.Seq)
			} else {
				earlier(l.byBench, benchKey(r.Benchmark), r.Seq)
			}
		}
		x.looks = l
	}
	if x.looks.err != nil {
		return 0, false, x.looks.err
	}
	var first int64
	for _, s := range []struct {
		m map[string]int64
		k string
	}{{x.looks.byDigest, bareDigest(digest)}, {x.looks.byBench, benchKey(benchmark)}} {
		if seq, ok := s.m[s.k]; ok && (first == 0 || seq < first) {
			first = seq
		}
	}
	return first, first != 0, nil
}

// gateID is the benchmark a hypothesis' gate_ref names: benchmark://swe-bench@1.2
// and swe-bench both name swe-bench.
func gateID(ref string) string {
	s := strings.ToLower(strings.TrimSpace(ref))
	s = strings.TrimPrefix(s, "benchmark://")
	if i := strings.LastIndex(s, "@"); i > 0 {
		s = s[:i]
	}
	return s
}

func bareDigest(s string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "sha256:")
}

// holdoutBlind derives whether the design the run names was fixed before the run.
// firstSeq is the append sequence the run was first filed at, or 0 for a run not
// filed yet.
func (x *reads) holdoutBlind(r Run, firstSeq int64) Derivation {
	d := Derivation{Flag: flagHoldoutBlind, Rule: "registered_before_start", Refs: []string{}, At: x.at}
	no := func(format string, a ...any) Derivation {
		d.Basis = fmt.Sprintf(format, a...)
		return d
	}
	if r.HoldoutInfluencedSelection {
		d.Rule = "reported_leak"
		return no("the filer reports that holdout items influenced selection")
	}
	if r.Hypothesis == "" {
		return no("the run names no pre-registered hypothesis")
	}
	h, ok := x.hyps[r.Hypothesis]
	if !ok {
		return no("hypothesis %s is not registered in this project", r.Hypothesis)
	}
	d.Refs = []string{h.HypothesisID}
	if g := gateID(h.GateRef); g != strings.ToLower(strings.TrimSpace(r.Benchmark)) {
		return no("the hypothesis fixes gate %q and the run measured %q", g, r.Benchmark)
	}
	if strings.TrimSpace(r.DatasetDigest) == "" {
		return no("the run records no dataset digest to hold against the hypothesis' dataset_refs")
	}
	if !slices.ContainsFunc(h.DatasetRefs, func(ref string) bool { return bareDigest(ref) == bareDigest(r.DatasetDigest) }) {
		return no("the run's dataset digest %q is not among the hypothesis' dataset_refs", r.DatasetDigest)
	}
	if firstSeq > 0 && h.Seq >= firstSeq {
		return no("the hypothesis (seq %d) was registered after the run was first filed (seq %d)", h.Seq, firstSeq)
	}
	look, scored, err := x.firstLook(r.Benchmark, r.DatasetDigest)
	switch {
	case err != nil:
		return no("the runs the org holds could not be read to check that none scored this dataset first")
	case scored && look < h.Seq:
		return no("a run over this dataset was filed (seq %d) before the hypothesis was registered (seq %d): its scores had been seen when the design was fixed", look, h.Seq)
	}
	start, err := time.Parse(time.RFC3339, strings.TrimSpace(r.When))
	if err != nil {
		return no("the run records no start time the hypothesis' registration can be compared with")
	}
	reg, err := time.Parse(time.RFC3339, h.RegisteredAt)
	if err != nil || !reg.Before(start) {
		return no("the hypothesis was registered at %s, not before the run's reported start %s", h.RegisteredAt, r.When)
	}
	d.Value = true
	d.Basis = fmt.Sprintf("the hypothesis was registered at %s (seq %d), before the run's reported start %s and before the run was first filed; its dataset_refs hold the run's dataset digest", h.RegisteredAt, h.Seq, r.When)
	return d
}

// decontamReport is the part of a decontamination report the server reads: gen's
// DecontamReport, with the digest of the dataset it was run against and the
// digests of the training data it compared that dataset with. Every number is a
// pointer so a report that omits one is a report that does not show it.
type decontamReport struct {
	DatasetDigest *string           `json:"dataset_digest"`
	DevDigests    []string          `json:"dev_digests"`
	NgramSize     *int              `json:"ngram_size"`
	DevCount      *int              `json:"dev_count"`
	ReservedCount *int              `json:"reserved_count"`
	MaxCosine     *float64          `json:"max_observed_cosine"`
	LexicalHits   *int              `json:"lexical_hits"`
	SemanticHits  *int              `json:"semantic_hits"`
	DuplicateIDs  []string          `json:"duplicate_ids"`
	Hits          []json.RawMessage `json:"hits"`
}

// shows reports why a decontamination report does not show dataset clean, or "".
// The report's own `clean` is never read: the counts are.
func (c decontamReport) shows(dataset string, training []string) string {
	named := make([]string, len(c.DevDigests))
	for i, d := range c.DevDigests {
		named[i] = bareDigest(d)
	}
	switch {
	case c.DatasetDigest == nil || bareDigest(*c.DatasetDigest) != bareDigest(dataset):
		return "the record does not name the dataset digest the run scored"
	case slices.ContainsFunc(training, func(t string) bool { return !slices.Contains(named, bareDigest(t)) }):
		return "the record does not name every training data digest the candidate was built from"
	case c.NgramSize == nil || *c.NgramSize < decontamMinNgram:
		return fmt.Sprintf("the record's n-gram window is not at least %d", decontamMinNgram)
	case c.DevCount == nil || c.ReservedCount == nil || *c.DevCount <= 0 || *c.ReservedCount <= 0:
		return "the record compares no documents"
	case c.LexicalHits == nil || c.SemanticHits == nil:
		return "the record states no lexical or semantic hit count"
	case *c.LexicalHits != 0 || *c.SemanticHits != 0 || len(c.Hits) != 0:
		return fmt.Sprintf("the record reports %d lexical and %d semantic overlaps", *c.LexicalHits, *c.SemanticHits)
	case len(c.DuplicateIDs) != 0:
		return "the record reports duplicate ids across splits"
	case c.MaxCosine == nil || *c.MaxCosine >= decontamMaxCosine:
		return fmt.Sprintf("the record's highest semantic similarity is not under %.2f", decontamMaxCosine)
	}
	return ""
}

// provenanceClean derives whether what the candidate was built from was checked
// against the dataset the run scored, from the record the run names, or from the
// candidate's when it names none. A run that names no candidate has no training
// data to check.
func (x *reads) provenanceClean(r Run, cand candidateRecord) Derivation {
	d := Derivation{Flag: flagProvenanceClean, Rule: "decontam_record_clean", Refs: []string{}, At: x.at}
	no := func(format string, a ...any) Derivation {
		d.Basis = fmt.Sprintf(format, a...)
		return d
	}
	ref := strings.TrimSpace(r.ProvenanceAuditRef)
	if ref == "" {
		ref = strings.TrimSpace(cand.ProvenanceAuditRef)
	}
	if ref == "" {
		return no("neither the run nor its candidate names a decontamination record")
	}
	d.Refs = []string{ref}
	if strings.TrimSpace(r.DatasetDigest) == "" {
		return no("the run records no dataset digest for the decontamination record to cover")
	}
	if len(cand.TrainingDataRefs) == 0 {
		return no("the run's candidate names no training data (training_data_refs) for the decontamination record to cover")
	}
	rec := x.audit(ref)
	if !rec.found {
		return no("decontamination record %s is not in this project's store", ref)
	}
	if rec.producer != producerEval {
		return no("decontamination record %s was filed by a caller: a filer's report is a claim, and only a record the eval service made on the server counts", ref)
	}
	if rec.filer == "" {
		return no("decontamination record %s has no recorded filer", ref)
	}
	var rep decontamReport
	if err := json.Unmarshal(rec.content, &rep); err != nil {
		return no("decontamination record %s is not a decontamination report", ref)
	}
	if why := rep.shows(r.DatasetDigest, cand.TrainingDataRefs); why != "" {
		return no("%s", why)
	}
	d.Value = true
	d.Basis = fmt.Sprintf("decontamination record %s, filed by %s, covers the run's dataset digest and the candidate's %d training data digest(s) and shows no overlap (%d-gram window, no semantic hit, similarity under %.2f); the record was made by the eval service on the server", ref, rec.filer, len(cand.TrainingDataRefs), *rep.NgramSize, decontamMaxCosine)
	return d
}

// run derives the attestations of one run. versions are every stored version of
// it, oldest or newest in any order; none is a run not filed yet. cand is the
// candidate it names, the zero candidate when it names none.
func (x *reads) run(r Run, versions []runRecord, cand candidateRecord) []Derivation {
	var first int64
	for _, v := range versions {
		if first == 0 || v.Seq < first {
			first = v.Seq
		}
	}
	return []Derivation{x.holdoutBlind(r, first), x.provenanceClean(r, cand)}
}

// counted is one run that names a candidate, with every version of it and what
// was derived for it.
type counted struct {
	rec      runRecord
	versions []runRecord
	derived  []Derivation
}

// count derives the attestations of each run in runs for the candidate cur.
func (x *reads) count(cur candidateRecord, runs []runRecord, versions map[string][]runRecord) []counted {
	out := make([]counted, 0, len(runs))
	for _, r := range runs {
		out = append(out, counted{rec: r, versions: versions[r.stable()], derived: x.run(r.toRun(), versions[r.stable()], cur)})
	}
	slices.SortFunc(out, func(a, b counted) int { return strings.Compare(a.rec.ID, b.rec.ID) })
	return out
}

// candidate derives the attestations of a candidate from the runs that name it.
func (x *reads) candidate(cur candidateRecord, runs []counted) []Derivation {
	return []Derivation{x.candidateFlag(runs, flagHoldoutBlind, "every_run_holdout_blind", cur.HoldoutInfluencedSelection),
		x.candidateFlag(runs, flagProvenanceClean, "every_run_provenance_clean", false), x.replicated(cur, runs)}
}

// candidateFlag is true when at least one run names the candidate and every run
// that does derives flag true.
func (x *reads) candidateFlag(runs []counted, flag, rule string, leaked bool) Derivation {
	d := Derivation{Flag: flag, Rule: rule, Refs: []string{}, At: x.at}
	switch {
	case leaked:
		d.Rule = "reported_leak"
		d.Basis = "the filer reports that holdout items influenced selection"
		return d
	case len(runs) == 0:
		d.Basis = "no run names this candidate yet"
		return d
	}
	for _, c := range runs {
		d.Refs = append(d.Refs, c.rec.ID)
	}
	for _, c := range runs {
		if v := derived(c.derived, flag); !v.Value {
			d.Basis = fmt.Sprintf("run %q does not derive %s: %s", c.rec.ID, flag, v.Basis)
			return d
		}
	}
	d.Value = true
	d.Basis = fmt.Sprintf("all %d runs that name this candidate derive %s", len(runs), flag)
	return d
}

// replicated derives whether two runs of the candidate, over the same study,
// benchmark, split and dataset, were filed by identities that share nothing with
// each other, as filed, or with the candidate's filer, as ever filed. Only a
// person signed in as themselves counts as a replicator: an application, an API key
// or an agent acting for a person is not known to be anyone but whoever made it,
// so two of them made by one admin would be one replicator. An identity is whatever
// the validated credential names it: nothing here reads a name the harness chose.
func (x *reads) replicated(cur candidateRecord, runs []counted) Derivation {
	d := Derivation{Flag: flagWasReplicated, Rule: "independent_filers", Refs: []string{}, At: x.at}
	if len(runs) < 2 {
		d.Basis = fmt.Sprintf("%d run(s) name this candidate; replication needs two", len(runs))
		return d
	}
	// Two runs are independent of each other by the version each counts as. Neither
	// may ever have been filed by the candidate's filer, in any version.
	who := func(c counted) []string {
		var ids []string
		for _, v := range c.versions {
			ids = append(ids, v.FiledAs...)
		}
		return ids
	}
	people := func(c counted) bool {
		return len(c.versions) > 0 && !slices.ContainsFunc(c.versions, func(v runRecord) bool { return !v.FiledPerson })
	}
	for i, a := range runs {
		for _, b := range runs[i+1:] {
			if a.rec.Study != b.rec.Study || a.rec.Benchmark != b.rec.Benchmark || a.rec.Split != b.rec.Split ||
				strings.TrimSpace(a.rec.DatasetDigest) == "" || a.rec.DatasetDigest != b.rec.DatasetDigest {
				continue
			}
			fa, fb := a.rec.FiledAs, b.rec.FiledAs
			if !people(a) || !people(b) || len(fa) == 0 || len(fb) == 0 || shares(fa, fb) || shares(who(a), cur.FiledAs) || shares(who(b), cur.FiledAs) {
				continue
			}
			d.Value = true
			d.Refs = []string{a.rec.ID, b.rec.ID}
			d.Basis = fmt.Sprintf("runs %q and %q measured study %q, benchmark %q, split %q over one dataset digest and were each filed by a person signed in as themselves, under identities that share nothing with each other or with the candidate's filer", a.rec.ID, b.rec.ID, a.rec.Study, a.rec.Benchmark, a.rec.Split)
			return d
		}
	}
	d.Basis = fmt.Sprintf("none of the %d runs that name this candidate has a partner over the same study, benchmark, split and dataset digest filed by an independent person", len(runs))
	return d
}

// deriveCandidates is the attestations of each candidate in curs over the ledger as
// it stands, reading the runs once. A candidate's runs are the canonical,
// non-baseline runs of its project that name it.
func deriveCandidates(ctx context.Context, db orm.DB, curs []candidateRecord) ([][]Derivation, error) {
	var recs []runRecord
	if _, err := db.Query(kindRun).GetAll(ctx, &recs); err != nil {
		return nil, err
	}
	versions := map[string][]runRecord{}
	for _, r := range recs {
		versions[r.stable()] = append(versions[r.stable()], r)
	}
	naming := map[string][]runRecord{}
	for _, r := range canonical(recs) {
		if r.Candidate != "" && !r.Baseline {
			naming[r.Project+"\x00"+r.Candidate] = append(naming[r.Project+"\x00"+r.Candidate], r)
		}
	}
	readers := map[string]*reads{}
	out := make([][]Derivation, len(curs))
	for i, cur := range curs {
		x, ok := readers[cur.Project]
		if !ok {
			var err error
			if x, err = newReads(ctx, db, cur.Project); err != nil {
				return nil, err
			}
			readers[cur.Project] = x
		}
		out[i] = x.candidate(cur, x.count(cur, naming[cur.Project+"\x00"+cur.CandidateID], versions))
	}
	return out, nil
}

// deriveCandidate is the attestations of cur over the ledger as it stands.
func deriveCandidate(ctx context.Context, db orm.DB, cur candidateRecord) ([]Derivation, error) {
	ds, err := deriveCandidates(ctx, db, []candidateRecord{cur})
	if err != nil {
		return nil, err
	}
	return ds[0], nil
}

// deriveRuns sets, on each run about to be filed, what the server derives for it,
// in place of whatever the filer sent, and refuses a run that names a candidate or
// a hypothesis the project does not hold: a link by id is checked when it is made.
func (o ops) deriveRuns(ctx context.Context, st *store, org, proj string, runs []Run) error {
	x, err := newReads(ctx, st.db, proj)
	if err != nil {
		return o.failed("run derivation", org, err)
	}
	var cands []candidateRecord
	if _, err := st.db.Query(kindCandidate).GetAll(ctx, &cands); err != nil {
		return o.failed("run derivation", org, err)
	}
	held := map[string]candidateRecord{}
	for _, c := range canonical(cands) {
		if c.Project == proj {
			held[c.CandidateID] = c
		}
	}
	var recs []runRecord
	if _, err := st.db.Query(kindRun).GetAll(ctx, &recs); err != nil {
		return o.failed("run derivation", org, err)
	}
	versions := map[string][]runRecord{}
	for _, r := range recs {
		versions[r.stable()] = append(versions[r.stable()], r)
	}
	for i := range runs {
		r := &runs[i]
		var cand candidateRecord
		if r.Candidate != "" {
			c, ok := held[r.Candidate]
			if !ok {
				return zip.Errorf(http.StatusUnprocessableEntity, "run %q names candidate %s, which this project does not hold", r.ID, r.Candidate)
			}
			cand = c
		}
		if r.Hypothesis != "" {
			if _, ok := x.hyps[r.Hypothesis]; !ok {
				return zip.Errorf(http.StatusUnprocessableEntity, "run %q names hypothesis %s, which this project does not hold", r.ID, r.Hypothesis)
			}
		}
		r.Derived = x.run(*r, versions[proj+"\x00"+r.ID], cand)
		r.HoldoutBlind = attested(r.Derived, flagHoldoutBlind)
		r.ProvenanceClean = attested(r.Derived, flagProvenanceClean)
	}
	return nil
}

// derive sets the candidate's three attestations from the ledger as it stands.
func (r *candidateRecord) derive(ctx context.Context, db orm.DB) error {
	ds, err := deriveCandidate(ctx, db, *r)
	if err != nil {
		return err
	}
	r.setDerived(ds)
	return nil
}

// setDerived stores ds and the three flags they decide.
func (r *candidateRecord) setDerived(ds []Derivation) {
	r.Derived = ds
	r.HoldoutBlind = attested(ds, flagHoldoutBlind)
	r.ProvenanceClean = attested(ds, flagProvenanceClean)
	r.WasReplicated = attested(ds, flagWasReplicated)
}
