package research

// scored.go — the one door a scored run enters by.
//
// A run's numbers, counts and times were whatever the harness that filed it said
// they were: a hard-coded score, an invented receipt, a start time chosen to land
// after a hypothesis was registered. The client door (POST /v1/research/runs) now
// refuses every one of those fields. A scored run is filed by the eval service,
// which grades completions with a pinned grader on the server, over the plane: a
// unix socket with no /v1 address, so no caller of the API reaches it.
//
// The op takes verdicts, not numbers. The ledger derives every count, every
// proportion and every Wilson interval from them itself, stamps `ended` from its
// own clock and the append `seq` from its store, derives holdout_blind and
// provenance_clean as it does for any run, and files each run's receipt as bytes it
// made. A decontamination record the eval service made against the candidate's
// training data is filed beside it, marked as the server's, and is the only kind
// provenance_clean accepts.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/stat"
	"zap-proto.io/zip"
)

// receiptSchemaEval is the schema id of the receipt of a scored run.
const receiptSchemaEval = receiptSchema + "eval-v1"

const (
	// maxScoredItems bounds one eval's item count.
	maxScoredItems = 20000
	// maxScoredArms bounds the arms of one eval.
	maxScoredArms = 8
	// maxDataRead bounds the bytes of one training data ref the ledger hands out,
	// and maxDataTotal the bytes of all of them in one answer.
	maxDataRead  = 32 << 20
	maxDataTotal = 128 << 20
)

var (
	evalRunRE = regexp.MustCompile(`^ev_[0-9a-f]{32}-[a-z0-9]{1,8}$`)
	evalIDRE  = regexp.MustCompile(`^ev_[0-9a-f]{32}$`)
	armNameRE = regexp.MustCompile(`^[a-z0-9]{1,8}$`)
	studyRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,62}$`)
	// hypothesisIDRE is a ledger hypothesis id or the slug a science lineage registered one under.
	hypothesisIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	benchIDRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// mountedOps is the ops of the mounted research plane, set at Mount beside
// mountedStores: the in-process filer for code that holds the ledger's own state.
var mountedOps ops

// scoredClock is the ledger's clock. A package value so a test can hold it still.
var scoredClock = time.Now

func exposeScored(o ops) {
	cloud.Plane().Post("/research/runs/scored", o.recordScored,
		zip.WithOperationID(client.ResearchRunRecordScored),
		zip.WithSummary("File a scored run from verdicts the eval service graded; the ledger derives every number"))
	cloud.Plane().Post("/research/candidates/data", o.candidateData,
		zip.WithOperationID(client.ResearchCandidateData),
		zip.WithSummary("Read the training data a candidate named, for server-side decontamination"))
}

// FilerOf is who a scored run started by the request behind ctx is filed for: the
// validated caller, the identities it acts as, and whether it is a person signed in
// as themselves. The eval service reads it when it accepts the request and files it
// with the verdicts, so the person on the run is the person who asked and not a name
// anyone sent.
func FilerOf(ctx context.Context) client.ResearchFiler {
	f := callerFiler(ctx)
	return client.ResearchFiler{By: f.by, As: f.as, Person: f.person}
}

// bad is a 422 about the scored-run input.
func bad(format string, a ...any) error {
	return zip.Errorf(http.StatusUnprocessableEntity, "scored run: "+format, a...)
}

// validateScored checks the shape of a finished eval before anything is written.
func validateScored(in *client.ResearchScoredIn) error {
	switch {
	case !evalIDRE.MatchString(in.Eval):
		return bad("eval id must be ev_ and 32 lowercase hex digits")
	case !benchIDRE.MatchString(in.Benchmark):
		return bad("benchmark id is not a registry id")
	case !isDigest(bareDigest(in.ItemsSHA256)):
		return bad("items_sha256 must be a sha256 digest")
	case in.GraderID == "" || !isDigest(bareDigest(in.GraderSHA256)) || in.GraderCommit == "":
		return bad("the grader must be named by id, sha256 and commit")
	case in.Items <= 0 || in.Items > maxScoredItems:
		return bad("items must be 1 to %d", maxScoredItems)
	case len(in.Arms) == 0 || len(in.Arms) > maxScoredArms:
		return bad("an eval has 1 to %d arms", maxScoredArms)
	case strings.TrimSpace(in.Filer.By) == "" || len(in.Filer.As) == 0:
		return bad("a scored run is filed for a validated caller")
	case in.Study != "" && !studyRE.MatchString(in.Study):
		return bad("study is a lowercase slug of 3 to 63 characters")
	case in.HypothesisID != "" && !hypothesisIDRE.MatchString(in.HypothesisID):
		return bad("hypothesis_id is a sha256 id or a registered hypothesis slug")
	}
	var shape map[string]string
	names := map[string]bool{}
	for i, a := range in.Arms {
		if !armNameRE.MatchString(a.Name) || names[a.Name] {
			return bad("arm names are short, lowercase and unique")
		}
		names[a.Name] = true
		if a.Kind != "engine" && a.Kind != "provider" {
			return bad("arm %s kind must be engine or provider", a.Name)
		}
		if strings.TrimSpace(a.System) == "" {
			return bad("arm %s names no system", a.Name)
		}
		if a.Kind == "engine" && !isDigest(a.Version) {
			return bad("arm %s is served by an engine, so its version is the checkpoint digest it was pinned to", a.Name)
		}
		if !isDigest(a.ServedDigest) || !isDigest(a.AttestDigest) {
			return bad("arm %s must carry the digests of the served identity and of the attestation it was verified against", a.Name)
		}
		if len(a.Verdicts) != in.Items {
			return bad("arm %s has %d verdicts for %d items", a.Name, len(a.Verdicts), in.Items)
		}
		seen := make(map[string]string, len(a.Verdicts))
		for _, v := range a.Verdicts {
			if t := v.Timing; t != nil && (a.Kind != "engine" || !v.Answered ||
				t.WallUS > uint64(time.Hour/time.Microsecond) || t.FirstTokenUS == 0 ||
				t.FirstTokenUS > t.WallUS || t.TokenSpanUS > t.WallUS-t.FirstTokenUS ||
				t.OutputTokens == 0 || t.OutputTokens > 1<<24 || (t.TokenSpanUS == 0) != (t.OutputTokens == 1)) {
				return bad("arm %s has inconsistent generation timing", a.Name)
			}
			switch {
			case v.Item == "" || v.Category == "":
				return bad("arm %s has a verdict with no item or category", a.Name)
			case seen[v.Item] != "":
				return bad("arm %s repeats item %q", a.Name, v.Item)
			case v.Correct && !v.Answered:
				return bad("arm %s marks an unanswered item correct", a.Name)
			case a.Kind == "engine" && v.Answered && !v.Attested:
				return bad("arm %s answers an item its worker record did not attest", a.Name)
			}
			seen[v.Item] = v.Category
		}
		if i == 0 {
			shape = seen
			continue
		}
		for item, cat := range seen {
			if shape[item] != cat {
				return bad("arm %s answers a different item set than arm %s: arms are paired over one set", a.Name, in.Arms[0].Name)
			}
		}
	}
	return nil
}

// armTally counts one arm: correct, answered and per category.
type armTally struct {
	correct, answered int
	cats              map[string][2]int // category -> {correct, n}
}

func armTallyOf(vs []client.ResearchVerdict) armTally {
	t := armTally{cats: map[string][2]int{}}
	for _, v := range vs {
		c := t.cats[v.Category]
		c[1]++
		if v.Answered {
			t.answered++
		}
		if v.Correct {
			t.correct++
			c[0]++
		}
		t.cats[v.Category] = c
	}
	return t
}

// scoredMeasures are the arm's numbers, derived from its verdicts and from nothing
// else: accuracy over every selected item (an item with no answer is wrong, never
// dropped from the denominator), overall and per category, each with its Wilson
// interval and its n.
func scoredMeasures(t armTally, items int) []Measure {
	one := func(cat string, k, n int) Measure {
		lo, hi := stat.Wilson(k, n)
		v, l, h, nn := float64(k)/float64(n), lo, hi, n
		return Measure{Category: cat, Metric: "accuracy", Value: v, Lo: &l, Hi: &h, N: &nn, Of: &nn}
	}
	out := []Measure{one("all", t.correct, items)}
	cats := make([]string, 0, len(t.cats))
	for c := range t.cats {
		cats = append(cats, c)
	}
	sort.Strings(cats)
	for _, c := range cats {
		out = append(out, one(c, t.cats[c][0], t.cats[c][1]))
	}
	return out
}

// Include timing only for complete runs. The first token contributes to
// latency but produces no inter-token interval.
func latency(vs []client.ResearchVerdict) []Measure {
	var first, span, wall, intervals uint64
	n := len(vs)
	if n == 0 {
		return nil
	}
	for _, v := range vs {
		t := v.Timing
		if t == nil {
			return nil
		}
		first += t.FirstTokenUS
		span += t.TokenSpanUS
		wall += t.WallUS
		intervals += t.OutputTokens - 1
	}
	one := func(metric string, value float64) Measure {
		return Measure{Category: "all", Metric: metric, Value: value, N: &n, Of: &n}
	}
	out := []Measure{one("mean_ttft_ms", float64(first)/float64(n)/1e3), one("total_request_wall_s", float64(wall)/1e6)}
	if span > 0 {
		out = append(out, one("decode_tokens_per_second", float64(intervals)*1e6/float64(span)))
	}
	return out
}

// verdictsDigest is the SHA-256 over the arm's verdicts in item order, so a
// receipt names exactly the verdicts it was made from.
func verdictsDigest(vs []client.ResearchVerdict) string {
	cp := append([]client.ResearchVerdict(nil), vs...)
	sort.Slice(cp, func(i, j int) bool { return cp[i].Item < cp[j].Item })
	h := sha256.New()
	for _, v := range cp {
		fmt.Fprintf(h, "%s\t%s\t%t\t%t\t%t\n", v.Item, v.Category, v.Answered, v.Correct, v.Attested)
		if t := v.Timing; t != nil {
			fmt.Fprintf(h, "timing\t%d\t%d\t%d\t%d\n", t.FirstTokenUS, t.TokenSpanUS, t.WallUS, t.OutputTokens)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// scoredReceipt is the run receipt of an eval: what it measured, with what, on
// whose served identity, and the digest of the verdicts behind every number. The
// ledger writes it; nothing else can file one.
type scoredReceipt struct {
	Schema string `json:"schema"`
	// RunID and Arm name the run this receipt records; the rest is the whole eval,
	// so each run's receipt carries the pair it was measured against.
	RunID     string        `json:"run_id"`
	Arm       string        `json:"arm"`
	Eval      string        `json:"eval"`
	Benchmark string        `json:"benchmark"`
	Split     string        `json:"split"`
	Items     int           `json:"items"`
	ItemsSHA  string        `json:"items_sha256"`
	Grader    receiptGrader `json:"grader"`
	FiledBy   string        `json:"filed_by"`
	Started   string        `json:"started"`
	Ended     string        `json:"ended"`
	Arms      []receiptArm  `json:"arms"`
	Paired    *receiptPair  `json:"paired,omitempty"`
	Decontam  string        `json:"decontam,omitempty"`
	// Study and HypothesisID are the labels every run of the eval carries.
	Study        string `json:"study,omitempty"`
	HypothesisID string `json:"hypothesis_id,omitempty"`
	// Signed is false until hanzod signs its ledger head: the worker's record is
	// hash-chained and bound to the server's nonces, not signed.
	Signed        bool     `json:"signed"`
	Qualification string   `json:"qualification_status"`
	Unchecked     []string `json:"unchecked_claims"`
}

type receiptGrader struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Commit string `json:"commit"`
}

type receiptArm struct {
	Name         string  `json:"name"`
	Run          string  `json:"run"`
	System       string  `json:"system"`
	Version      string  `json:"version"`
	Kind         string  `json:"kind"`
	ServedDigest string  `json:"served_digest"`
	AttestDigest string  `json:"attest_digest"`
	VerdictsSHA  string  `json:"verdicts_sha256"`
	N            int     `json:"n"`
	Answered     int     `json:"answered"`
	Correct      int     `json:"correct"`
	Accuracy     float64 `json:"accuracy"`
	Lo           float64 `json:"lo"`
	Hi           float64 `json:"hi"`
}

type receiptPair struct {
	A         string  `json:"a"`
	B         string  `json:"b"`
	BothRight int     `json:"both_correct"`
	AOnly     int     `json:"a_only"`
	BOnly     int     `json:"b_only"`
	Neither   int     `json:"neither"`
	McNemarP  float64 `json:"mcnemar_p"`
}

// pairOf counts the discordant pairs of the first two arms.
func pairOf(a, b client.ResearchScoredArm) *receiptPair {
	right := make(map[string]bool, len(b.Verdicts))
	for _, v := range b.Verdicts {
		right[v.Item] = v.Correct
	}
	p := &receiptPair{}
	for _, v := range a.Verdicts {
		switch bv := right[v.Item]; {
		case v.Correct && bv:
			p.BothRight++
		case v.Correct:
			p.AOnly++
		case bv:
			p.BOnly++
		default:
			p.Neither++
		}
	}
	p.McNemarP = stat.McNemarExact(p.AOnly, p.BOnly)
	return p
}

// recordScored files a finished eval: one run and one receipt per arm, and the
// decontamination record when the eval had one. It is idempotent on the eval id.
func (o ops) recordScored(ctx context.Context, in *client.ResearchScoredIn) (*client.ResearchScoredOut, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateScored(in); err != nil {
		return nil, err
	}
	proj := cmp.Or(strings.TrimSpace(in.Project), principal.DefaultProject)
	now := scoredClock().UTC()
	started := time.Unix(in.StartedAt, 0).UTC()
	if in.StartedAt <= 0 || started.After(now.Add(time.Minute)) {
		return nil, bad("started_at is the eval service's clock when it accepted the request, and cannot be in the future")
	}
	ids := make([]string, len(in.Arms))
	for i, a := range in.Arms {
		ids[i] = in.Eval + "-" + a.Name
	}
	var decontam string
	if len(in.Decontam) > 0 {
		sha, err := o.fileMadeByEval(ctx, st, proj, in.Filer.By, ResearchArtifact{
			ArtifactID: "decontam-" + in.Eval, Kind: "evidence", MediaType: "application/json", RunID: ids[0],
		}, in.Decontam, func(c []byte) error {
			var rep decontamReport
			if json.Unmarshal(c, &rep) != nil || rep.DatasetDigest == nil || bareDigest(*rep.DatasetDigest) != bareDigest(in.ItemsSHA256) {
				return bad("the decontamination record does not name the items digest this eval scored")
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		decontam = "sha256:" + sha
	}
	have, err := st.runs(ctx, runFilter{Project: proj, IDs: ids})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research run read failed")
	}
	// The receipts are made first, so each run can name the receipt made for it, and a
	// replay of a filed eval rebuilds the same bytes from the time its runs carry.
	ended := now.Format(time.RFC3339)
	if len(have) == len(ids) {
		ended = have[0].Ended
	}
	rc := scoredReceipt{
		Schema: receiptSchemaEval, Eval: in.Eval, Benchmark: in.Benchmark, Split: in.Split, Items: in.Items,
		ItemsSHA: "sha256:" + bareDigest(in.ItemsSHA256),
		Grader:   receiptGrader{ID: in.GraderID, SHA256: "sha256:" + bareDigest(in.GraderSHA256), Commit: in.GraderCommit},
		FiledBy:  strings.TrimSpace(in.Filer.By), Started: started.Format(time.RFC3339), Ended: ended,
		Decontam: decontam, Study: in.Study, HypothesisID: in.HypothesisID,
		Qualification: "candidate_consistent", Unchecked: []string{"worker_signature", "achain_receipt_settlement"},
	}
	for i, a := range in.Arms {
		t := armTallyOf(a.Verdicts)
		if a.Kind != "engine" || t.answered != in.Items {
			rc.Qualification = "unverified_exploratory"
		}
		lo, hi := stat.Wilson(t.correct, in.Items)
		rc.Arms = append(rc.Arms, receiptArm{
			Name: a.Name, Run: ids[i], System: a.System, Version: a.Version, Kind: a.Kind,
			ServedDigest: a.ServedDigest, AttestDigest: a.AttestDigest, VerdictsSHA: verdictsDigest(a.Verdicts),
			N: in.Items, Answered: t.answered, Correct: t.correct, Accuracy: float64(t.correct) / float64(in.Items), Lo: lo, Hi: hi,
		})
	}
	var pair *receiptPair
	if len(in.Arms) > 1 {
		pair = pairOf(in.Arms[0], in.Arms[1])
		pair.A, pair.B = in.Arms[0].Name, in.Arms[1].Name
		rc.Paired = pair
	}
	receipts := make([]string, len(in.Arms))
	for i, a := range in.Arms {
		rc.RunID, rc.Arm = ids[i], a.Name
		raw, err := json.Marshal(rc)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "receipt encode failed")
		}
		sha, err := o.fileMadeByEval(ctx, st, proj, in.Filer.By, ResearchArtifact{
			ArtifactID: receiptPrefix + ids[i], Kind: receiptKind, MediaType: "application/json", RunID: ids[i],
		}, raw, nil)
		if err != nil {
			return nil, err
		}
		receipts[i] = sha
	}
	if len(have) < len(ids) {
		runs := make([]Run, len(in.Arms))
		for i, a := range in.Arms {
			t := armTallyOf(a.Verdicts)
			items, answered, lost := in.Items, t.answered, in.Items-t.answered
			temp, maxTok := in.Temperature, in.MaxTokens
			runs[i] = Run{
				ID: ids[i], Benchmark: in.Benchmark, Split: in.Split, System: a.System, Version: a.Version,
				Baseline: a.Baseline, Reader: a.System, Temperature: &temp, MaxTokens: &maxTok, Study: in.Study,
				DatasetDigest: "sha256:" + bareDigest(in.ItemsSHA256), Candidate: in.Candidate, Hypothesis: in.Hypothesis,
				Commit: in.GraderCommit, Questions: &items, Answered: &answered,
				When: started.Format(time.RFC3339), Ended: ended, By: in.Filer.By,
				AgentModel: a.System, AgentHarness: "eval", ProvenanceAuditRef: decontam,
				Kind: "eval", HypothesisID: in.HypothesisID, TotalSamples: &items, InfraErrors: &lost, ReceiptSHA256: receipts[i],
				Measures: append(scoredMeasures(t, in.Items), latency(a.Verdicts)...),
				Notes:    fmt.Sprintf("eval %s arm %s (%s); grader %s sha256:%s at %s", in.Eval, a.Name, a.Kind, in.GraderID, bareDigest(in.GraderSHA256), in.GraderCommit),
			}
			if a.Kind == "engine" {
				runs[i].CheckpointSHA256 = bareDigest(a.Version)
			}
			if pair != nil && i < 2 {
				runs[i].Measures = append(runs[i].Measures, deltaMeasure(in.Benchmark, in.Items, pair))
			}
		}
		f := filer{by: strings.TrimSpace(in.Filer.By), as: in.Filer.As, person: in.Filer.Person}
		if _, err := o.fileRuns(ctx, st, org, proj, runs, f); err != nil {
			return nil, err
		}
	}
	filed, err := st.runs(ctx, runFilter{Project: proj, IDs: ids})
	if err != nil || len(filed) != len(ids) {
		return nil, zip.Errorf(http.StatusInternalServerError, "research run read failed")
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	out := make([]string, len(receipts))
	for i, sha := range receipts {
		out[i] = "sha256:" + sha
	}
	return &client.ResearchScoredOut{Runs: ids, Receipts: out, Decontam: decontam}, nil
}

// deltaMeasure is the paired contrast of an eval: arm b's accuracy minus arm a's over
// the one item set both answered, in fractions of one, with the 95% interval of the
// matched difference. Arm a is the matched baseline and arm b the contrast. It is the
// number a lineage reads, and only the eval service can make it.
func deltaMeasure(benchmark string, items int, p *receiptPair) Measure {
	d, lo, hi := stat.PairedDiff(p.BOnly, p.AOnly, p.BothRight, p.Neither)
	n := items
	return Measure{Category: benchmark, Metric: "delta", Value: d, Lo: &lo, Hi: &hi, N: &n, Of: &n}
}

// fileMadeByEval stores bytes the eval service produced, content-addressed and
// marked as the server's, and answers their sha256. check, when set, reads them
// first.
func (o ops) fileMadeByEval(ctx context.Context, st *store, proj, filedBy string, a ResearchArtifact, content []byte, check func([]byte) error) (string, error) {
	if len(content) == 0 || len(content) > maxArtifactBytes {
		return "", bad("a produced record is 1 byte to %d bytes", maxArtifactBytes)
	}
	if check != nil {
		if err := check(content); err != nil {
			return "", err
		}
	}
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	a.SHA256, a.ContentSHA256, a.Ref = hash, hash, "sha256:"+hash
	a.UncompressedSize = int64(len(content))
	a.TS = scoredClock().Unix()
	if _, _, err := st.putArtifactMadeBy(ctx, proj, filedBy, producerEval, a, content); err != nil {
		if errors.Is(err, errArtifactProducer) {
			return "", zip.Errorf(http.StatusConflict, "these bytes were stored first by a caller")
		}
		o.s.Log.Error("research produced record failed", "err", err)
		return "", zip.Errorf(http.StatusInternalServerError, "research produced record failed")
	}
	return hash, nil
}

// candidateData answers the training data a candidate named, with its bytes where
// the store holds them, and refuses a hypothesis the project does not hold. The
// eval service decontaminates on the server with it, so a decontamination record
// is never a filer's report.
func (o ops) candidateData(ctx context.Context, in *client.ResearchCandidateDataIn) (*client.ResearchTrainingSet, error) {
	st, _, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	proj := cmp.Or(strings.TrimSpace(in.Project), principal.DefaultProject)
	if in.Hypothesis != "" {
		x, err := newReads(ctx, st.db, proj)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "research hypothesis read failed")
		}
		if _, ok := x.hyps[in.Hypothesis]; !ok {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "hypothesis %s is not held by this project", in.Hypothesis)
		}
	}
	out := &client.ResearchTrainingSet{Refs: []client.ResearchTrainingData{}}
	if in.Candidate == "" {
		return out, nil
	}
	var cands []candidateRecord
	if _, err := st.db.Query(kindCandidate).GetAll(ctx, &cands); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research candidate read failed")
	}
	var cand *candidateRecord
	for _, c := range canonical(cands) {
		if c.Project == proj && c.CandidateID == in.Candidate {
			c := c
			cand = &c
		}
	}
	if cand == nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "candidate %s is not held by this project", in.Candidate)
	}
	total := 0
	for _, ref := range cand.TrainingDataRefs {
		d := client.ResearchTrainingData{Digest: "sha256:" + bareDigest(ref)}
		if b, meta, ok := st.artifactBlob(ctx, proj, bareDigest(ref)); ok && meta.Project == proj && len(b) <= maxDataRead && total+len(b) <= maxDataTotal {
			d.Content, d.Held = b, true
			total += len(b)
		}
		out.Refs = append(out.Refs, d)
	}
	return out, nil
}
