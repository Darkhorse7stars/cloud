# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package zoo

struct ChainOut {
    Status       text        @0
    Cached       bool        @8
    FetchedAt    text        @16
    Detail       text        @24
    ZooMainnet   bytes       @32
    HanzoMainnet bytes       @40
    QChain       bytes       @48
    Quasar       bytes       @56
    PoAIAnchors  list<bytes> @64
    Governance   bytes       @72
}

struct CommonsArtifact {
    ID                 text       @0
    Kind               text       @8
    SubKind            text       @16
    Name               text       @24
    Description        text       @32
    Creator            text       @40
    Scope              text       @48
    CompatibleModels   list<text> @56
    ParentSHA256       text       @64
    ArtifactSHA256     text       @72
    VerificationStatus text       @80
    SchemaVersion      text       @88
    EntryCount         i64        @96
    LinkedStudies      list<text> @104
    Tags               list<text> @112
    Monetization       bytes      @120
    PrivacyGuarantee   text       @128
}

struct CommonsIDIn {
    ID             text @0
    Org            text @8
    IncludePrivate bool @16
}

struct CommonsIn {
    Kind            text @0
    CompatibleModel text @8
    Q               text @16
    Org             text @24
    IncludePrivate  bool @32
}

struct DatasetsIn {
    Domain         text @0
    Q              text @8
    Org            text @16
    IncludePrivate bool @24
}

struct DatasetsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct FederatedOut {
    Visibility     text        @0
    Mode           text        @8
    Specifications list<bytes> @16
    Rounds         list<bytes> @24
    TotalRounds    i64         @32
    Aggregation    bytes       @40
    GovernanceURL  text        @48
}

struct HealthOut {
    OK        bool  @0
    Subsystem text  @8
    Upstreams bytes @16
}

struct MemoryBank {
    ID               text       @0
    Name             text       @8
    Description      text       @16
    Scope            text       @24
    Kind             text       @32
    CompatibleModels list<text> @40
    SchemaVersion    text       @48
    EntryCount       i64        @56
    ArtifactSHA256   text       @64
    LinkedStudies    list<text> @72
    Verified         bool       @80
    Monetization     bytes      @88
    PrivacyGuarantee text       @96
}

struct MemoryBankIDIn {
    ID             text @0
    Org            text @8
    IncludePrivate bool @16
}

struct MemoryBanksIn {
    Kind            text @0
    CompatibleModel text @8
    Q               text @16
    Org             text @24
    IncludePrivate  bool @32
}

struct MemoryBanksOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
}

struct ModelIDIn {
    ID             text @0
    Org            text @8
    IncludePrivate bool @16
}

struct ModelsIn {
    Family         text @0
    Q              text @8
    Org            text @16
    IncludePrivate bool @24
}

struct RunsIn {
    Domain         text @0
    Model          text @8
    Study          text @16
    Benchmark      text @24
    Scientist      text @32
    Outcome        text @40
    Q              text @48
    Limit          i64  @56
    Cursor         text @64
    Org            text @72
    IncludePrivate bool @80
}

struct RunsOut {
    Visibility text        @0
    Data       list<bytes> @8
    Total      i64         @16
    NextCursor text        @24
}

struct ScopeIn {
    Org            text @0
    IncludePrivate bool @8
}

interface zoo {
    # Returns live on-chain Zoo/Hanzo L1 and Quasar consensus state (15s TTL
    # cached, graceful degradation on timeout), PoAI anchor receipts, and ZIP links.
    get_zoo_chain() returns (rep: ChainOut)
    # Returns one Open Network Social Commons artifact by ID.
    get_zoo_commons_by_id(req: CommonsIDIn) returns (rep: CommonsArtifact)
    # Indexes training & evaluation datasets referenced across visible
    # research studies, benchmarks, runs, and artifacts.
    get_zoo_datasets(req: DatasetsIn) returns (rep: DatasetsOut)
    # Returns open network federated training & DSO status (ZIP-0410 /
    # ZIP-0423), honestly distinguishing spec_and_reference from live_rounds.
    get_zoo_federated(req: ScopeIn) returns (rep: FederatedOut)
    # Reports liveness of /v1/zoo and live readiness of its composed
    # upstream sources (research, models, and chain).
    get_zoo_health() returns (rep: HealthOut)
    # Returns cross-model Shared Memory Banks mountable across
    # compatible Zoo models and monetizable on zoo.network.
    get_zoo_memory_banks(req: MemoryBanksIn) returns (rep: MemoryBanksOut)
    # Returns one Shared Memory Bank by ID, enforcing scope visibility.
    get_zoo_memory_banks_by_id(req: MemoryBankIDIn) returns (rep: MemoryBank)
    # Provides a filterable, cursor-paginated explorer across all visible
    # training, evolution, inference, systems, memory, federated, and benchmark runs.
    get_zoo_runs(req: RunsIn) returns (rep: RunsOut)
}

# ---------------------------------------------------------------------
# 8 op(s) here. What follows is what this schema does not carry.
#
# blocked (5) — the op is absent; the field has no wire form:
#   get_zoo_commons  CommonsOut.ByKind  map[string]int  (map)
#   get_zoo_models  ModelsOut.ByFamily  map[string]int  (map)
#   get_zoo_models  ModelsOut.Data  []zoo.ZooModel  (no wire form)
#   get_zoo_models_by_id  ModelDetailOut.Model  zoo.ZooModel  (reaches one)
#   get_zoo_overview  OverviewOut.Models  zoo.ModelFamilySummary  (reaches one)
#
# opaque (15) — crosses, arrives without its name:
#   ChainOut.Governance  zoo.GovernanceLinks
#   ChainOut.HanzoMainnet  zoo.ChainNetworkState
#   ChainOut.PoAIAnchors  zoo.PoAIAnchor (list element)
#   ChainOut.QChain  zoo.QChainState
#   ChainOut.Quasar  zoo.QuasarState
#   ChainOut.ZooMainnet  zoo.ChainNetworkState
#   CommonsArtifact.Monetization  zoo.MonetizationSpec
#   DatasetsOut.Data  zoo.ZooDataset (list element)
#   FederatedOut.Aggregation  zoo.AggregationStatus
#   FederatedOut.Rounds  zoo.FederatedRound (list element)
#   FederatedOut.Specifications  zoo.ZIPSpec (list element)
#   HealthOut.Upstreams  zoo.HealthUpstreams
#   MemoryBank.Monetization  zoo.MonetizationSpec
#   MemoryBanksOut.Data  zoo.MemoryBank (list element)
#   RunsOut.Data  zoo.ZooRun (list element)
#
# renamed (2) — spelled differently here than on every other surface:
#   get_zoo_memory-banks  ->  get_zoo_memory_banks
#   get_zoo_memory-banks_by_id  ->  get_zoo_memory_banks_by_id
