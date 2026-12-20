package client

import "encoding/json"

// ResearchEvidenceRecord persists experiment outcomes across plugin processes.
const ResearchEvidenceRecord = "research_evidence_record"

// ResearchSnapshot reads a visibility-enforced snapshot of canonical research
// runs, studies, benchmarks, artifacts, and experiments for composition layers
// such as apps/zoo without duplicating the research store.
const ResearchSnapshot = "research_snapshot"

// ResearchEvidenceIn is evidence from a sibling capability. The authenticated
// plane owns the org; Project is only a sub-dimension inside that org.
type ResearchEvidenceIn struct {
	// Project is the experiment's project within the caller's org.
	Project string `json:"project"`
	// Experiments is the array of research Experiment records, without endpoints.
	Experiments json.RawMessage `json:"experiments"`
}

// ResearchEvidenceRecorded confirms a fenced durable write.
type ResearchEvidenceRecorded struct {
	// Recorded is the number of newly appended evidence versions.
	Recorded int `json:"recorded"`
}

// ResearchSnapshotIn requests a visibility-enforced read snapshot from the
// research store. Public callers MUST pass IncludePrivate=false and receive
// only visibility=="public" records through research's served() filter.
type ResearchSnapshotIn struct {
	// Org is the organization whose research snapshot is requested. Empty
	// defaults to the caller's acting org (when IncludePrivate is true) or the
	// public research org ("hanzo").
	Org string `json:"org,omitempty"`
	// IncludePrivate requests private org records. Refused 403 unless the
	// caller is a platform SuperAdmin or authenticated into the target org.
	IncludePrivate bool `json:"include_private,omitempty"`
}

// ResearchSnapshotOut carries canonical research records encoded as JSON arrays
// so sibling composition apps read the single source of truth without importing
// apps/research directly.
type ResearchSnapshotOut struct {
	// Org is the resolved organization that answered the snapshot.
	Org string `json:"org"`
	// PublicOnly is true when private records were excluded and public redaction
	// rules (served()) were enforced.
	PublicOnly bool `json:"public_only"`
	// Runs is a JSON array of canonical research Run records.
	Runs json.RawMessage `json:"runs"`
	// Studies is a JSON array of canonical research Study records.
	Studies json.RawMessage `json:"studies"`
	// Benchmarks is a JSON array of canonical ResearchBenchmark records.
	Benchmarks json.RawMessage `json:"benchmarks"`
	// Artifacts is a JSON array of ResearchArtifact metadata records.
	Artifacts json.RawMessage `json:"artifacts"`
	// Experiments is a JSON array of canonical research Experiment records.
	Experiments json.RawMessage `json:"experiments"`
}
