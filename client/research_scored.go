package client

import "encoding/json"

// ResearchRunRecordScored files a scored run. It is a plane operation: it has no
// /v1 address, so no caller of the API can reach it, and its one producer is the
// eval service on the same host. It takes verdicts and identities, never a number:
// the ledger derives every count, interval and measure from the verdicts itself.
const ResearchRunRecordScored = "research_run_record_scored"

// ResearchCandidateData reads the training data a candidate named, for the
// decontamination the eval service runs on the server.
const ResearchCandidateData = "research_candidate_data"

// ResearchFiler is who the scored run is filed for: the validated caller of the
// request that started the eval, captured when it started and never read from a
// body.
type ResearchFiler struct {
	// By is the caller's stable subject, the id the run's `by` carries.
	By string `json:"by"`
	// As is every identity the caller acts as. Two runs filed under identities that
	// share one are not independent, which is how replication is counted.
	As []string `json:"as"`
	// Person is true only for someone signed in as themselves, never a key or an
	// application: only a person's run counts as a replication.
	Person bool `json:"person"`
}

// ResearchTiming records native generation time in microseconds. The first
// token is timed from admission. Span is from the first token to the last.
type ResearchTiming struct {
	FirstTokenUS uint64 `json:"first_token_us"`
	TokenSpanUS  uint64 `json:"token_span_us"`
	WallUS       uint64 `json:"wall_us"`
	OutputTokens uint64 `json:"output_tokens"`
}

// ResearchVerdict is one item's outcome on one arm.
type ResearchVerdict struct {
	// Item is the benchmark's own item id.
	Item string `json:"item"`
	// Category is the slice of the benchmark the item belongs to: a domain or a
	// subset. Every arm gives an item the same category.
	Category string `json:"category"`
	// Answered is whether an answer came back that the eval service accepted for
	// grading. An item with no answer is wrong, not dropped.
	Answered bool `json:"answered"`
	// Correct is what the pinned grader decided. It is never true for an item that
	// was not answered.
	Correct bool `json:"correct"`
	// Attested is whether the served identity of this item was verified against
	// the worker's hash-chained record. An engine arm answers only attested items.
	Attested bool            `json:"attested"`
	Timing   *ResearchTiming `json:"timing,omitempty"`
}

// ResearchScoredArm is one arm of the eval: a system, who served it, and what it
// answered.
type ResearchScoredArm struct {
	// Name is the arm's label inside the eval: lowercase and short, unique in the
	// eval. The run's id is the eval id, a dash and this name.
	Name string `json:"name"`
	// System is the model the caller asked for, by the name a customer sees.
	System string `json:"system"`
	// Version is the checkpoint or served model id the arm really ran on, in the
	// form a customer may see: an engine's checkpoint digest, a provider arm's
	// served-identity digest.
	Version string `json:"version"`
	// Baseline marks the reference arm of a pair.
	Baseline bool `json:"baseline"`
	// Kind is engine for a model on our own engine, or provider for a baseline a
	// provider served.
	Kind string `json:"kind"`
	// ServedDigest is the SHA-256 (64 lowercase hex) over the canonical JSON of
	// the served identity the eval service verified for this arm. The identity
	// itself stays with the eval service: a provider's vendor model is not the
	// ledger's to show a customer.
	ServedDigest string `json:"served_digest"`
	// AttestDigest is the SHA-256 (64 lowercase hex) over the arm's verified
	// attestation lines, or over the provider responses a provider arm was built
	// from.
	AttestDigest string `json:"attest_digest"`
	// Verdicts has one entry per item the eval selected, answered or not.
	Verdicts []ResearchVerdict `json:"verdicts"`
}

// ResearchScoredIn is a finished eval, as the eval service files it. Every time in
// the record is the ledger's own clock or the eval service's: StartedAt is the eval
// service's server clock when it accepted the request, in unix seconds, and is the
// only time here.
type ResearchScoredIn struct {
	// Project is the project inside the org the run is filed under.
	Project string `json:"project"`
	// Eval is the eval's id, `ev_` and 32 lowercase hex digits, minted by the eval
	// service. Filing the same eval again appends nothing.
	Eval string `json:"eval"`
	// Benchmark is the registry id of the benchmark the items came from, and the
	// gate a hypothesis fixes.
	Benchmark string `json:"benchmark"`
	// Split is the benchmark's split the items came from.
	Split string `json:"split"`
	// ItemsSHA256 is the content address of the registry's item list: the dataset
	// digest of every run of this eval.
	ItemsSHA256 string `json:"items_sha256"`
	// GraderID is the registry id of the grader that decided Correct.
	GraderID string `json:"grader_id"`
	// GraderSHA256 is the digest of the grader's source, pinned in the registry.
	GraderSHA256 string `json:"grader_sha256"`
	// GraderCommit is the commit the grader was built from.
	GraderCommit string `json:"grader_commit"`
	// Items is how many items the eval selected from the registry, which is the
	// denominator of every proportion.
	Items int `json:"items"`
	// Temperature is the sampling temperature the eval sent.
	Temperature float64 `json:"temperature"`
	// MaxTokens is the answer cap the eval sent.
	MaxTokens int `json:"max_tokens"`
	// Candidate is the candidate_id (sha256:<hex>) the eval evaluated, when the
	// project holds one. Empty names none.
	Candidate string `json:"candidate,omitempty"`
	// Hypothesis is the hypothesis_id (sha256:<hex>) the eval tests, when the
	// project holds one. Empty names none.
	Hypothesis string `json:"hypothesis,omitempty"`
	// HypothesisID is the id of the pre-registered hypothesis the eval tests as the
	// caller named it: a sha256:<hex> id or the slug a science lineage registered it
	// under. Every run of the eval carries it. Empty names none.
	HypothesisID string `json:"hypothesis_id,omitempty"`
	// Study is the study the eval's runs belong to: a lineage's slug. Every run of
	// the eval carries it. Empty names none.
	Study string `json:"study,omitempty"`
	// Filer is who the run is filed for.
	Filer ResearchFiler `json:"filer"`
	// StartedAt is when the eval service accepted the request, unix seconds on its
	// own clock. It cannot be in the future.
	StartedAt int64 `json:"started_at"`
	// Decontam is the report the server produced against the candidate's training
	// data, verbatim JSON, or empty when the eval named no candidate. It must name
	// the items digest this eval scored.
	Decontam json.RawMessage `json:"decontam,omitempty"`
	// Arms are the arms, in order; the first is the reference of the pair. Every
	// arm answers the same items.
	Arms []ResearchScoredArm `json:"arms"`
}

// ResearchScoredOut is what the ledger filed.
type ResearchScoredOut struct {
	// Runs are the ids of the run versions the ledger appended, one per arm.
	Runs []string `json:"runs"`
	// Receipts are the content addresses (sha256:<hex>) of the run receipts, one
	// per run, in the order of Runs.
	Receipts []string `json:"receipts"`
	// Decontam is the content address of the server-made decontamination record,
	// empty when none was filed.
	Decontam string `json:"decontam,omitempty"`
}

// ResearchCandidateDataIn names a candidate whose training data the eval service
// needs.
type ResearchCandidateDataIn struct {
	// Project is the project inside the org the candidate is held in.
	Project string `json:"project"`
	// Candidate is the candidate_id (sha256:<hex>) the eval will evaluate; empty
	// names none.
	Candidate string `json:"candidate,omitempty"`
	// Hypothesis is the hypothesis_id (sha256:<hex>) the eval will test; empty names
	// none. The store refuses an id it does not hold, before any compute is spent
	// on it.
	Hypothesis string `json:"hypothesis,omitempty"`
}

// ResearchTrainingData is one training data ref and its bytes.
type ResearchTrainingData struct {
	// Digest is the ref as the candidate named it, sha256:<hex>.
	Digest string `json:"digest"`
	// Content is the bytes of the artifact that Digest addresses; empty when the
	// store does not hold it or it is over the read bound.
	Content []byte `json:"content,omitempty"`
	// Held is whether the store holds that artifact in this project.
	Held bool `json:"held"`
}

// ResearchTrainingSet is the answer: the refs the candidate named, each with its
// bytes when the store holds them.
type ResearchTrainingSet struct {
	// Refs are the training data refs of the candidate, in the order it named them.
	Refs []ResearchTrainingData `json:"refs"`
}
