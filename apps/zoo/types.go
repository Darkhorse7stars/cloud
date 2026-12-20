package zoo

import "encoding/json"

// Canonical model families exposed by /v1/zoo.
const (
	FamilyZen7              = "Zen 7"
	FamilyZen6              = "Zen 6"
	FamilySatoriJinKaiEnso  = "Satori / Jin / Kai / Enso / Sekai"
	FamilyZoo               = "Zoo"
	FamilyFrontierBaselines = "Frontier Baselines"
)

// Canonical artifact kinds in the zoo.network Open Network Social Commons.
const (
	ArtifactKindWeight  = "weight"
	ArtifactKindMem     = "mem"
	ArtifactKindAgent   = "agent"
	ArtifactKindDataset = "dataset"
	ArtifactKindPolicy  = "policy"
	ArtifactKindSystem  = "system"
	ArtifactKindStudy   = "study"
)

// Canonical MemoryBank kinds.
const (
	MemoryKindMemEpisodic     = "mem_episodic"
	MemoryKindSemanticSkills  = "semantic_skills"
	MemoryKindNeuralEditDelta = "neural_edit_delta"
	MemoryKindVerifiedTraces  = "verified_traces"
)

// Canonical scopes for commons artifacts and memory banks.
const (
	ScopeZooNetwork   = "zoo.network"
	ScopeOrganization = "organization"
	ScopePersonal     = "personal"
)

// PrivacyGuaranteeOptIn states the non-negotiable local-first publication rule.
const PrivacyGuaranteeOptIn = "opt_in_explicit_publish_only"

// ── Health ───────────────────────────────────────────────────────────────────

type noIn struct{}

// UpstreamStatus reports readiness of one composed upstream dependency.
type UpstreamStatus struct {
	// Status is ready, degraded, or unavailable.
	Status string `json:"status"`
	// Detail gives a concise diagnostic when degraded or unavailable.
	Detail string `json:"detail,omitempty"`
	// LatencyMS is the last probe duration in milliseconds when measured.
	LatencyMS int64 `json:"latency_ms,omitempty"`
}

// HealthUpstreams summarizes live readiness of research, models, and chain readers.
type HealthUpstreams struct {
	Research UpstreamStatus `json:"research"`
	Models   UpstreamStatus `json:"models"`
	Chain    UpstreamStatus `json:"chain"`
}

// HealthOut is returned by GET /v1/zoo/health.
type HealthOut struct {
	// OK is true whenever the embedded /v1/zoo plugin is mounted and serving.
	OK bool `json:"ok"`
	// Subsystem names the subsystem ("zoo").
	Subsystem string `json:"subsystem"`
	// Upstreams summarizes live readiness of composed sources.
	Upstreams HealthUpstreams `json:"upstreams"`
}

// ── Shared query & overview types ────────────────────────────────────────────

// ScopeIn carries optional visibility and organization selectors shared across
// read endpoints. IncludePrivate is strictly IAM/SuperAdmin gated.
type ScopeIn struct {
	// Org optionally selects the target organization (defaults to the public org
	// "hanzo" for public reads, or the caller's acting org when authenticated).
	Org string `json:"org"`
	// IncludePrivate requests private lab runs, studies, datasets, and org/personal
	// memory banks. Refused 403 unless the caller is a SuperAdmin (owner=="admin")
	// or authenticated into the target organization.
	IncludePrivate bool `json:"include_private"`
}

// ModelFamilySummary counts Zoo models across canonical families.
type ModelFamilySummary struct {
	Total    int            `json:"total"`
	ByFamily map[string]int `json:"by_family"`
}

// SatoriMilestone tracks honest progress across Satori M0..M5.
type SatoriMilestone struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Status       string   `json:"status"`
	EvidenceRuns int      `json:"evidence_runs"`
	StudyIDs     []string `json:"study_ids"`
	Summary      string   `json:"summary"`
}

// FederatedOverview summarizes open network federated training status.
type FederatedOverview struct {
	Mode           string   `json:"mode"`
	RecordedRounds int      `json:"recorded_rounds"`
	Specs          []string `json:"specs"`
	GovernanceURL  string   `json:"governance_url"`
}

// MemoryBankOverview summarizes cross-model shared memory banks and social commons.
type MemoryBankOverview struct {
	Total           int    `json:"total"`
	PublicCount     int    `json:"public_count"`
	Endpoint        string `json:"endpoint"`
	CommonsTotal    int    `json:"commons_total"`
	CommonsPublic   int    `json:"commons_public"`
	CommonsEndpoint string `json:"commons_endpoint"`
	MarketplaceURL  string `json:"marketplace_url"`
}

// ChainOverview summarizes live Zoo/Hanzo chain and Quasar consensus status.
type ChainOverview struct {
	Status          string `json:"status"`
	ZooChainID      int64  `json:"zoo_chain_id"`
	ZooHeight       uint64 `json:"zoo_height"`
	ZooHasQuorum    bool   `json:"zoo_has_quorum"`
	HanzoChainID    int64  `json:"hanzo_chain_id"`
	HanzoHeight     uint64 `json:"hanzo_height"`
	HanzoHasQuorum  bool   `json:"hanzo_has_quorum"`
	QChainHeight    uint64 `json:"qchain_height"`
	QuasarHasQuorum bool   `json:"quasar_has_quorum"`
	StateRoot       string `json:"state_root,omitempty"`
}

// OverviewOut is returned by GET /v1/zoo/overview.
type OverviewOut struct {
	Visibility            string             `json:"visibility"`
	Models                ModelFamilySummary `json:"models"`
	StudiesTotal          int                `json:"studies_total"`
	RunsTotal             int                `json:"runs_total"`
	DatasetsTotal         int                `json:"datasets_total"`
	ConfirmedImprovements int                `json:"confirmed_improvements"`
	Falsifications        int                `json:"falsifications"`
	ScientificCredit      int                `json:"scientific_credit"`
	SatoriMilestones      []SatoriMilestone  `json:"satori_milestones"`
	Federated             FederatedOverview  `json:"federated"`
	MemoryBanks           MemoryBankOverview `json:"memory_banks"`
	Chain                 ChainOverview      `json:"chain"`
}

// ── Models ───────────────────────────────────────────────────────────────────

// ModelsIn filters GET /v1/zoo/models.
type ModelsIn struct {
	Family         string `json:"family"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ModelIDIn identifies one model for GET /v1/zoo/models/:id.
type ModelIDIn struct {
	ID             string `json:"id" path:"id"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ModelPricing carries public per-1M token pricing when listed in the catalog.
type ModelPricing struct {
	PromptPer1MUSD     float64 `json:"prompt_per_1m_usd"`
	CompletionPer1MUSD float64 `json:"completion_per_1m_usd"`
	Free               bool    `json:"free"`
}

// ModelRadar holds normalized 0..100 capability axes derived strictly from real
// benchmark and telemetry measurements. Every unmeasured axis is explicit JSON
// null — NEVER fabricated.
type ModelRadar struct {
	Math              *float64 `json:"math"`
	Science           *float64 `json:"science"`
	Coding            *float64 `json:"coding"`
	Speed             *float64 `json:"speed"`
	Efficiency        *float64 `json:"efficiency"`
	Safety            *float64 `json:"safety"`
	ContinualLearning *float64 `json:"continual_learning"`
}

// BenchmarkScore records one verified or observed benchmark score for a model.
type BenchmarkScore struct {
	Score      float64  `json:"score"`
	Unit       string   `json:"unit"`
	Metric     string   `json:"metric"`
	DeltaPP    *float64 `json:"delta_pp"`
	RunID      string   `json:"run_id"`
	Completion string   `json:"completion"`
	Verified   bool     `json:"verified"`
	MeasuredAt string   `json:"measured_at,omitempty"`
}

// ModelTelemetry holds measured runtime performance metrics when present in runs.
type ModelTelemetry struct {
	TokPerSec *float64 `json:"tok_per_sec,omitempty"`
	TTFTMS    *float64 `json:"ttft_ms,omitempty"`
	RSSGB     *float64 `json:"rss_gb,omitempty"`
	KVCacheGB *float64 `json:"kv_cache_gb,omitempty"`
}

// RunRef is a compact linked run summary embedded on a model record.
type RunRef struct {
	ID         string `json:"id"`
	Benchmark  string `json:"benchmark"`
	Study      string `json:"study,omitempty"`
	Domain     string `json:"domain"`
	Outcome    string `json:"outcome"`
	Completion string `json:"completion"`
	When       string `json:"when,omitempty"`
}

// MemoryBankRef links a model to a compatible cross-model shared memory bank.
type MemoryBankRef struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Scope         string `json:"scope"`
	SchemaVersion string `json:"schema_version"`
	Verified      bool   `json:"verified"`
	Endpoint      string `json:"endpoint"`
}

// ZooModel represents one model in the unified Model Zoo.
type ZooModel struct {
	ID                string                    `json:"id"`
	Name              string                    `json:"name"`
	Family            string                    `json:"family"`
	Tier              string                    `json:"tier,omitempty"`
	Architecture      string                    `json:"architecture,omitempty"`
	ContextLength     int                       `json:"context_length,omitempty"`
	Pricing           *ModelPricing             `json:"pricing,omitempty"`
	Status            string                    `json:"status"`
	License           string                    `json:"license,omitempty"`
	Radar             ModelRadar                `json:"radar"`
	Benchmarks        map[string]BenchmarkScore `json:"benchmarks"`
	Telemetry         *ModelTelemetry           `json:"telemetry,omitempty"`
	RecentRuns        []RunRef                  `json:"recent_runs"`
	SharedMemoryBanks []MemoryBankRef           `json:"shared_memory_banks,omitempty"`
}

// ModelsOut is returned by GET /v1/zoo/models.
type ModelsOut struct {
	Visibility string         `json:"visibility"`
	Data       []ZooModel     `json:"data"`
	Total      int            `json:"total"`
	ByFamily   map[string]int `json:"by_family"`
}

// ModelDetailOut is returned by GET /v1/zoo/models/:id.
type ModelDetailOut struct {
	Visibility string   `json:"visibility"`
	Model      ZooModel `json:"model"`
}

// ── Datasets ─────────────────────────────────────────────────────────────────

// DatasetsIn filters GET /v1/zoo/datasets.
type DatasetsIn struct {
	Domain         string `json:"domain"`
	Q              string `json:"q"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// DatasetSplit describes one named split of a dataset/benchmark corpus.
type DatasetSplit struct {
	Name       string `json:"name"`
	Items      int    `json:"items"`
	Definition string `json:"definition,omitempty"`
}

// ZooDataset represents one indexed training or evaluation dataset/corpus.
type ZooDataset struct {
	ID                    string         `json:"id"`
	Name                  string         `json:"name"`
	Domain                string         `json:"domain"`
	Splits                []DatasetSplit `json:"splits"`
	ItemCount             int            `json:"item_count"`
	DecontaminationStatus string         `json:"decontamination_status"`
	ArtifactSHA256s       []string       `json:"artifact_sha256s"`
	LinkedStudies         []string       `json:"linked_studies"`
	LinkedRuns            []string       `json:"linked_runs"`
	License               string         `json:"license,omitempty"`
	Origin                string         `json:"origin,omitempty"`
	Tags                  []string       `json:"tags"`
	Visibility            string         `json:"visibility"`
}

// DatasetsOut is returned by GET /v1/zoo/datasets.
type DatasetsOut struct {
	Visibility string       `json:"visibility"`
	Data       []ZooDataset `json:"data"`
	Total      int          `json:"total"`
}

// ── Runs ─────────────────────────────────────────────────────────────────────

// RunsIn filters and paginates GET /v1/zoo/runs.
type RunsIn struct {
	Domain         string `json:"domain"`
	Model          string `json:"model"`
	Study          string `json:"study"`
	Benchmark      string `json:"benchmark"`
	Scientist      string `json:"scientist"`
	Outcome        string `json:"outcome"`
	Q              string `json:"q"`
	Limit          int    `json:"limit"`
	Cursor         string `json:"cursor"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// ZooMeasure is one measured quantity on a run.
type ZooMeasure struct {
	Category string   `json:"category"`
	Metric   string   `json:"metric"`
	Value    float64  `json:"value"`
	Lo       *float64 `json:"lo,omitempty"`
	Hi       *float64 `json:"hi,omitempty"`
	N        *int     `json:"n,omitempty"`
	Of       *int     `json:"of,omitempty"`
}

// ZooRun represents one canonical training, evolution, inference, systems, or
// benchmark run in the Zoo explorer.
type ZooRun struct {
	ID            string       `json:"id"`
	Domain        string       `json:"domain"`
	Model         string       `json:"model"`
	Study         string       `json:"study,omitempty"`
	Benchmark     string       `json:"benchmark"`
	Split         string       `json:"split,omitempty"`
	Scientist     string       `json:"scientist,omitempty"`
	Outcome       string       `json:"outcome"`
	Completion    string       `json:"completion"`
	Visibility    string       `json:"visibility"`
	Baseline      bool         `json:"baseline,omitempty"`
	Measures      []ZooMeasure `json:"measures"`
	DatasetDigest string       `json:"dataset_digest,omitempty"`
	When          string       `json:"when,omitempty"`
	Ended         string       `json:"ended,omitempty"`
	Notes         string       `json:"notes,omitempty"`
}

// RunsOut is returned by GET /v1/zoo/runs.
type RunsOut struct {
	Visibility string   `json:"visibility"`
	Data       []ZooRun `json:"data"`
	Total      int      `json:"total"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

// ── Federated (ZIP-0410 / ZIP-0423) ──────────────────────────────────────────

// ZIPSpec links a canonical Zoo Improvement Proposal governing open training.
type ZIPSpec struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	URL     string `json:"url"`
}

// FederatedRound records one observed federated / DSO round from research runs.
type FederatedRound struct {
	ID            string  `json:"id"`
	Study         string  `json:"study,omitempty"`
	Model         string  `json:"model"`
	Benchmark     string  `json:"benchmark,omitempty"`
	Outcome       string  `json:"outcome"`
	Completion    string  `json:"completion"`
	Score         float64 `json:"score,omitempty"`
	Metric        string  `json:"metric,omitempty"`
	ArtifactHash  string  `json:"artifact_hash,omitempty"`
	Verified      bool    `json:"verified"`
	When          string  `json:"when,omitempty"`
}

// AggregationStatus summarizes Byzantine aggregation & verification receipts.
type AggregationStatus struct {
	Algorithm        string `json:"algorithm"`
	VerifiedReceipts int    `json:"verified_receipts"`
	RejectedReceipts int    `json:"rejected_receipts"`
	PendingReceipts  int    `json:"pending_receipts"`
}

// FederatedOut is returned by GET /v1/zoo/federated.
type FederatedOut struct {
	Visibility     string            `json:"visibility"`
	Mode           string            `json:"mode"`
	Specifications []ZIPSpec         `json:"specifications"`
	Rounds         []FederatedRound  `json:"rounds"`
	TotalRounds    int               `json:"total_rounds"`
	Aggregation    AggregationStatus `json:"aggregation"`
	GovernanceURL  string            `json:"governance_url"`
}

// ── Chain ────────────────────────────────────────────────────────────────────

// ChainNetworkState reports live consensus status for one Lux/Zoo/Hanzo L1.
type ChainNetworkState struct {
	Key            string   `json:"key"`
	Brand          string   `json:"brand"`
	Network        string   `json:"network"`
	NetworkID      uint32   `json:"network_id"`
	ChainID        int64    `json:"chain_id"`
	GenesisHash    string   `json:"genesis_hash,omitempty"`
	Aliases        []string `json:"aliases,omitempty"`
	Height         uint64   `json:"height"`
	Quorum         int      `json:"quorum"`
	CommitteeSize  int      `json:"committee_size"`
	PeersConnected int      `json:"peers_connected"`
	PeersExpected  int      `json:"peers_expected"`
	HasQuorum      bool     `json:"has_quorum"`
}

// QChainState summarizes the Quantum chain tip and epoch commitment root.
type QChainState struct {
	Height              uint64 `json:"height"`
	TipHash             string `json:"tip_hash,omitempty"`
	Epoch               uint64 `json:"epoch"`
	EpochCommitmentRoot string `json:"epoch_commitment_root,omitempty"`
}

// QuasarServiceLease reports an active HA KV or SQL leadership lease.
type QuasarServiceLease struct {
	Service string `json:"service"`
	Epoch   uint64 `json:"epoch"`
	OwnerID string `json:"owner_id"`
}

// QuasarState reports Quasar consensus height, quorum, state root, and HA leases.
type QuasarState struct {
	Height                uint64              `json:"height"`
	HeadHash              string              `json:"head_hash,omitempty"`
	StateRoot             string              `json:"state_root,omitempty"`
	PublicStateHash       string              `json:"public_state_hash,omitempty"`
	QuorumTerm            uint64              `json:"quorum_term"`
	HasQuorum             bool                `json:"has_quorum"`
	CommitteeMembersAlive int                 `json:"committee_members_alive"`
	QuorumThreshold       int                 `json:"quorum_threshold"`
	KV                    *QuasarServiceLease `json:"kv,omitempty"`
	SQL                   *QuasarServiceLease `json:"sql,omitempty"`
}

// PoAIAnchor records an on-chain Proof-of-AI or research artifact anchor receipt.
type PoAIAnchor struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	ArtifactSHA   string `json:"artifact_sha256"`
	Study         string `json:"study,omitempty"`
	ChainID       int64  `json:"chain_id"`
	AnchorStatus  string `json:"anchor_status"`
	RecordedAt    string `json:"recorded_at,omitempty"`
}

// GovernanceLinks points to canonical ZIP governance and Zoo Network endpoints.
type GovernanceLinks struct {
	ZIPsURL    string   `json:"zips_url"`
	NetworkURL string   `json:"network_url"`
	KeyZIPs    []string `json:"key_zips"`
}

// ChainOut is returned by GET /v1/zoo/chain.
type ChainOut struct {
	Status       string             `json:"status"`
	Cached       bool               `json:"cached"`
	FetchedAt    string             `json:"fetched_at,omitempty"`
	Detail       string             `json:"detail,omitempty"`
	ZooMainnet   *ChainNetworkState `json:"zoo_mainnet,omitempty"`
	HanzoMainnet *ChainNetworkState `json:"hanzo_mainnet,omitempty"`
	QChain       *QChainState       `json:"qchain,omitempty"`
	Quasar       *QuasarState       `json:"quasar,omitempty"`
	PoAIAnchors  []PoAIAnchor       `json:"poai_anchors"`
	Governance   GovernanceLinks    `json:"governance"`
}

// ── Shared Memory Banks & Open Network Social Commons (zoo.network) ──────────

// MonetizationSpec describes how an artifact or shared memory bank settles
// royalties on zoo.network (Zoo L1 chainId 200200, ZOO asset).
// Never includes fabricated revenue or fake transaction counts.
type MonetizationSpec struct {
	Network          string  `json:"network"`
	ChainID          int64   `json:"chain_id"`
	Asset            string  `json:"asset"`
	Model            string  `json:"model"`
	CreatorShareBPS  int     `json:"creator_share_bps"`
	ProtocolShareBPS int     `json:"protocol_share_bps"`
	SettlementStatus string  `json:"settlement_status"`
	OnChainAnchor    *string `json:"on_chain_anchor"`
	MarketplaceURL   string  `json:"marketplace_url"`
}

// MemoryBank represents a cross-model Shared Memory Bank mountable across
// compatible Zoo models and monetizable on zoo.network.
type MemoryBank struct {
	ID               string           `json:"id"`
	Name             string           `json:"name"`
	Description      string           `json:"description"`
	Scope            string           `json:"scope"`
	Kind             string           `json:"kind"`
	CompatibleModels []string         `json:"compatible_models"`
	SchemaVersion    string           `json:"schema_version"`
	EntryCount       int              `json:"entry_count"`
	ArtifactSHA256   string           `json:"artifact_sha256,omitempty"`
	LinkedStudies    []string         `json:"linked_studies"`
	Verified         bool             `json:"verified"`
	Monetization     MonetizationSpec `json:"monetization"`
	PrivacyGuarantee string           `json:"privacy_guarantee"`
}

// MemoryBanksIn filters GET /v1/zoo/memory-banks.
type MemoryBanksIn struct {
	Kind            string `json:"kind"`
	CompatibleModel string `json:"compatible_model"`
	Q               string `json:"q"`
	Org             string `json:"org"`
	IncludePrivate  bool   `json:"include_private"`
}

// MemoryBankIDIn identifies one shared memory bank for GET /v1/zoo/memory-banks/:id.
type MemoryBankIDIn struct {
	ID             string `json:"id" path:"id"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// MemoryBanksOut is returned by GET /v1/zoo/memory-banks.
type MemoryBanksOut struct {
	Visibility string       `json:"visibility"`
	Data       []MemoryBank `json:"data"`
	Total      int          `json:"total"`
}

// CommonsArtifact represents any shareable AI artifact in the zoo.network Open
// Network Social Commons (weights, mem / .mem, agents, datasets, policies, systems, studies).
type CommonsArtifact struct {
	ID                 string           `json:"id"`
	Kind               string           `json:"kind"`
	SubKind            string           `json:"sub_kind,omitempty"`
	Name               string           `json:"name"`
	Description        string           `json:"description"`
	Creator            string           `json:"creator"`
	Scope              string           `json:"scope"`
	CompatibleModels   []string         `json:"compatible_models"`
	ParentSHA256       string           `json:"parent_sha256,omitempty"`
	ArtifactSHA256     string           `json:"artifact_sha256,omitempty"`
	VerificationStatus string           `json:"verification_status"`
	SchemaVersion      string           `json:"schema_version,omitempty"`
	EntryCount         int              `json:"entry_count,omitempty"`
	LinkedStudies      []string         `json:"linked_studies"`
	Tags               []string         `json:"tags"`
	Monetization       MonetizationSpec `json:"monetization"`
	PrivacyGuarantee   string           `json:"privacy_guarantee"`
}

// CommonsIn filters GET /v1/zoo/commons.
type CommonsIn struct {
	Kind            string `json:"kind"`
	CompatibleModel string `json:"compatible_model"`
	Q               string `json:"q"`
	Org             string `json:"org"`
	IncludePrivate  bool   `json:"include_private"`
}

// CommonsIDIn identifies one commons artifact for GET /v1/zoo/commons/:id.
type CommonsIDIn struct {
	ID             string `json:"id" path:"id"`
	Org            string `json:"org"`
	IncludePrivate bool   `json:"include_private"`
}

// CommonsOut is returned by GET /v1/zoo/commons.
type CommonsOut struct {
	Visibility string            `json:"visibility"`
	Data       []CommonsArtifact `json:"data"`
	Total      int               `json:"total"`
	ByKind     map[string]int    `json:"by_kind"`
}

// ── Internal decoded research & catalog wire shapes ──────────────────────────

// researchRun mirrors the subset of apps/research.Run read from the plane snapshot.
type researchRun struct {
	Project                    string       `json:"project"`
	ID                         string       `json:"id"`
	Benchmark                  string       `json:"benchmark"`
	Split                      string       `json:"split"`
	System                     string       `json:"system"`
	Version                    string       `json:"version"`
	Baseline                   bool         `json:"baseline"`
	Study                      string       `json:"study"`
	DatasetDigest              string       `json:"dataset_digest"`
	StoreDigest                string       `json:"store_digest"`
	FactsDigest                string       `json:"facts_digest"`
	Candidate                  string       `json:"candidate"`
	Commit                     string       `json:"commit"`
	Questions                  *int         `json:"questions"`
	Answered                   *int         `json:"answered"`
	When                       string       `json:"when"`
	Ended                      string       `json:"ended"`
	By                         string       `json:"by"`
	AgentModel                 string       `json:"agent_model"`
	AgentHarness               string       `json:"agent_harness"`
	CostUSD                    *float64     `json:"cost_usd"`
	DurationMS                 *int64       `json:"duration_ms"`
	EvidenceRefs               []string     `json:"evidence_refs"`
	HoldoutBlind               *bool        `json:"holdout_blind"`
	HoldoutInfluencedSelection bool         `json:"holdout_influenced_selection"`
	ProvenanceClean            *bool        `json:"provenance_clean"`
	ProvenanceAuditRef         string       `json:"provenance_audit_ref"`
	ReplicatedFrom             string       `json:"replicated_from"`
	DiscoveryKind              string       `json:"discovery_kind"`
	Completion                 string       `json:"completion"`
	Measures                   []ZooMeasure `json:"measures"`
	Notes                      string       `json:"notes"`
	Visibility                 string       `json:"visibility"`
}

type researchStudy struct {
	Project  string `json:"project"`
	ID       string `json:"id"`
	Title    string `json:"title"`
	Question string `json:"question"`
	Finding  string `json:"finding"`
	When     string `json:"when"`
}

type researchBenchmark struct {
	Project  string         `json:"project"`
	ID       string         `json:"id"`
	Title    string         `json:"title"`
	Version  string         `json:"version"`
	Dataset  string         `json:"dataset"`
	License  string         `json:"license"`
	Origin   string         `json:"origin"`
	Splits   []DatasetSplit `json:"splits"`
	Metric   string         `json:"metric"`
	Metrics  []string       `json:"metrics"`
	Citation string         `json:"citation"`
	Notes    string         `json:"notes"`
	When     string         `json:"when"`
}

type researchArtifact struct {
	SHA256           string `json:"sha256"`
	ContentSHA256    string `json:"content_sha256"`
	ArtifactID       string `json:"artifact_id"`
	MediaType        string `json:"media_type"`
	UncompressedSize int64  `json:"uncompressed_size"`
	Kind             string `json:"kind"`
	Ref              string `json:"ref"`
	RunID            string `json:"run_id"`
	Project          string `json:"project"`
	Visibility       string `json:"visibility"`
	GitSHA           string `json:"git_sha"`
	ReceivedAt       int64  `json:"received_at"`
	TS               int64  `json:"ts"`
}

type researchExperiment struct {
	Project    string          `json:"project"`
	ID         string          `json:"id"`
	Status     string          `json:"status"`
	Visibility string          `json:"visibility"`
	Kind       string          `json:"kind"`
	Subject    string          `json:"subject"`
	Task       string          `json:"task"`
	Metric     string          `json:"metric"`
	Value      float64         `json:"value"`
	N          int             `json:"n"`
	NTotal     int             `json:"n_total"`
	Meta       json.RawMessage `json:"meta"`
	Tags       []string        `json:"tags"`
	TS         int64           `json:"ts"`
}

// ResearchData holds the decoded snapshot from apps/research.
type ResearchData struct {
	Org         string
	PublicOnly  bool
	Runs        []researchRun
	Studies     []researchStudy
	Benchmarks  []researchBenchmark
	Artifacts   []researchArtifact
	Experiments []researchExperiment
}

// CatalogModelEntry mirrors one visible model entry from GET /v1/models or ai_catalog.
type CatalogModelEntry struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	OwnedBy         string   `json:"owned_by"`
	Class           string   `json:"class"`
	Family          string   `json:"family"`
	ContextWindow   int      `json:"context_window"`
	MaxOutputTokens int      `json:"max_output_tokens"`
	Free            bool     `json:"free"`
	Inputs          []string `json:"inputs"`
	Outputs         []string `json:"outputs"`
	Pricing         *struct {
		PromptPer1M     float64 `json:"prompt_per_1m"`
		CompletionPer1M float64 `json:"completion_per_1m"`
		Prompt          string  `json:"prompt"`
		Completion      string  `json:"completion"`
	} `json:"pricing,omitempty"`
}
