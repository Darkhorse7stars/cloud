package zoo

// zoo.go — canonical /v1/zoo/* embedded plugin composition surface.
//
// Zero duplicated storage, zero idle goroutines, strict public/private
// visibility enforcement, and typed zip routes for OpenAPI / CLI / SDK projection.

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// Options lets tests or custom hosts inject upstream readers cleanly.
type Options struct {
	Research ResearchSource
	Models   ModelSource
	Chain    ChainSource
}

type state struct {
	research ResearchSource
	models   ModelSource
	chain    ChainSource
}

// Use mounts the embedded /v1/zoo/* plugin on app using default in-process
// plane clients (apps/research, apps/ai) and the 15s-cached public chain reader.
func Use(app cloud.Router, deps cloud.Deps) error {
	return UseWithOptions(app, deps, Options{})
}

// UseWithOptions mounts /v1/zoo/* with optional injected upstream sources.
func UseWithOptions(app cloud.Router, deps cloud.Deps, opt Options) error {
	b := cloud.NewBase(deps, "zoo")
	st := &state{
		research: opt.Research,
		models:   opt.Models,
		chain:    opt.Chain,
	}
	if st.research == nil {
		st.research = planeResearchSource{}
	}
	if st.models == nil {
		st.models = newDefaultModelSource()
	}
	if st.chain == nil {
		st.chain = newDefaultChainSource()
	}
	svc := &cloud.Service[*state]{Base: b, State: st}
	routes(app, svc)
	b.Log.Info("zoo embedded plugin mounted", "prefix", "/v1/zoo")
	return nil
}

// Shutdown releases any resources held by the zoo plugin (stateless no-op).
func Shutdown() error { return nil }

//go:generate go run zap-proto.io/zip/cmd/zipdoc
func routes(app cloud.Router, s *cloud.Service[*state]) {
	o := ops{s: s}
	g := app.Group("/v1/zoo")
	g.Get("/health", o.health)
	g.Get("/overview", o.overview)
	g.Get("/models", o.listModels)
	g.Get("/models/:id", o.getModel)
	g.Get("/datasets", o.listDatasets)
	g.Get("/runs", o.listRuns)
	g.Get("/federated", o.federated)
	g.Get("/chain", o.chain)
	g.Get("/memory-banks", o.listMemoryBanks)
	g.Get("/memory-banks/:id", o.getMemoryBank)
	g.Get("/commons", o.listCommons)
	g.Get("/commons/:id", o.getCommonsArtifact)
}

type ops struct{ s *cloud.Service[*state] }

// loadResearch fetches canonical research data with strict visibility isolation
// and graceful degradation when the research peer is unavailable.
func (o ops) loadResearch(ctx context.Context, org string, includePrivate bool) (ResearchData, error) {
	data, err := o.s.State.research.Snapshot(ctx, org, includePrivate)
	if err != nil {
		// Propagate explicit 403/401 auth refusals; degrade gracefully on transport/peer errors.
		var he *zip.HTTPError
		if ok := asHTTPError(err, &he); ok && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden) {
			return ResearchData{}, err
		}
		o.s.Log.Warn("zoo: research snapshot degraded", "org", org, "err", err)
		return ResearchData{Org: org, PublicOnly: !includePrivate}, nil
	}
	if !includePrivate {
		data = filterPublicResearch(data)
	}
	return data, nil
}

func (o ops) loadCatalog(ctx context.Context) []CatalogModelEntry {
	rows, err := o.s.State.models.ListModels(ctx)
	if err != nil {
		o.s.Log.Warn("zoo: model catalog degraded", "err", err)
		return nil
	}
	return rows
}

func (o ops) loadChain(ctx context.Context) (ChainSnapshot, error) {
	return o.s.State.chain.State(ctx)
}

func visibilityLabel(includePrivate bool) string {
	if includePrivate {
		return "private_included"
	}
	return "public"
}

// ── Handlers ─────────────────────────────────────────────────────────────────

// health reports liveness of /v1/zoo and live readiness of its composed
// upstream sources (research, models, and chain).
func (o ops) health(ctx context.Context, _ *noIn) (*HealthOut, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	t0 := time.Now()
	_, rErr := o.s.State.research.Snapshot(probeCtx, defaultPublicOrg(), false)
	rStatus := UpstreamStatus{Status: "ready", LatencyMS: time.Since(t0).Milliseconds()}
	if rErr != nil {
		rStatus.Status = "degraded"
		if isNoPeerErr(rErr) {
			rStatus.Status = "unavailable"
		}
		rStatus.Detail = "research snapshot unavailable"
	}

	t1 := time.Now()
	_, mErr := o.s.State.models.ListModels(probeCtx)
	mStatus := UpstreamStatus{Status: "ready", LatencyMS: time.Since(t1).Milliseconds()}
	if mErr != nil {
		mStatus.Status = "degraded"
		if isNoPeerErr(mErr) {
			mStatus.Status = "unavailable"
		}
		mStatus.Detail = "model catalog unavailable"
	}

	t2 := time.Now()
	_, cErr := o.s.State.chain.State(probeCtx)
	cStatus := UpstreamStatus{Status: "ready", LatencyMS: time.Since(t2).Milliseconds()}
	if cErr != nil {
		cStatus.Status = "degraded"
		cStatus.Detail = "chain state upstream degraded"
	}

	return &HealthOut{
		OK:        true,
		Subsystem: "zoo",
		Upstreams: HealthUpstreams{
			Research: rStatus,
			Models:   mStatus,
			Chain:    cStatus,
		},
	}, nil
}

// overview returns the aggregated Zoo summary across models, studies, runs,
// datasets, verified discoveries, Satori milestones, federated DSO status,
// shared memory banks / social commons, and live chain state.
func (o ops) overview(ctx context.Context, in *ScopeIn) (*OverviewOut, error) {
	if in == nil {
		in = &ScopeIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	publicOnly := !allowPrivate

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	catalog := o.loadCatalog(ctx)
	models := buildZooModels(catalog, res, publicOnly)
	datasets := buildZooDatasets(res)
	confirmed, falsifications := countDiscoveries(res)
	fed := buildFederated(res, visibilityLabel(allowPrivate))
	commons := buildCommonsArtifacts(res, models, publicOnly)
	banks := buildMemoryBanks(res, models, publicOnly)

	pubBanks := 0
	for _, b := range banks {
		if b.Scope == ScopeZooNetwork {
			pubBanks++
		}
	}
	pubCommons := 0
	for _, c := range commons {
		if c.Scope == ScopeZooNetwork {
			pubCommons++
		}
	}

	chainSummary := ChainOverview{
		Status:       "degraded",
		ZooChainID:   zooChainID,
		HanzoChainID: hanzoChainID,
	}
	if cs, cerr := o.loadChain(ctx); cerr == nil {
		chainSummary.Status = "live"
		if cs.ZooMainnet != nil {
			chainSummary.ZooHeight = cs.ZooMainnet.Height
			chainSummary.ZooHasQuorum = cs.ZooMainnet.HasQuorum
		}
		if cs.HanzoMainnet != nil {
			chainSummary.HanzoHeight = cs.HanzoMainnet.Height
			chainSummary.HanzoHasQuorum = cs.HanzoMainnet.HasQuorum
		}
		if cs.QChain != nil {
			chainSummary.QChainHeight = cs.QChain.Height
		}
		if cs.Quasar != nil {
			chainSummary.QuasarHasQuorum = cs.Quasar.HasQuorum
			chainSummary.StateRoot = cs.Quasar.StateRoot
		}
	}

	return &OverviewOut{
		Visibility: visibilityLabel(allowPrivate),
		Models: ModelFamilySummary{
			Total:    len(models),
			ByFamily: countByFamily(models),
		},
		StudiesTotal:          len(res.Studies),
		RunsTotal:             len(res.Runs),
		DatasetsTotal:         len(datasets),
		ConfirmedImprovements: confirmed,
		Falsifications:        falsifications,
		ScientificCredit:      confirmed + falsifications,
		SatoriMilestones:      buildSatoriMilestones(res),
		Federated: FederatedOverview{
			Mode:           fed.Mode,
			RecordedRounds: fed.TotalRounds,
			Specs:          []string{"ZIP-0410", "ZIP-0423"},
			GovernanceURL:  zipsGovernanceURL,
		},
		MemoryBanks: MemoryBankOverview{
			Total:           len(banks),
			PublicCount:     pubBanks,
			Endpoint:        "/v1/zoo/memory-banks",
			CommonsTotal:    len(commons),
			CommonsPublic:   pubCommons,
			CommonsEndpoint: "/v1/zoo/commons",
			MarketplaceURL:  zooNetworkURL,
		},
		Chain: chainSummary,
	}, nil
}

// listModels returns every model in the Model Zoo with real benchmark scores,
// strictly measured 0..100 radar axes (null when unmeasured), telemetry, and
// compatible shared memory banks.
func (o ops) listModels(ctx context.Context, in *ModelsIn) (*ModelsOut, error) {
	if in == nil {
		in = &ModelsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	publicOnly := !allowPrivate

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	all := buildZooModels(o.loadCatalog(ctx), res, publicOnly)

	famFilter := strings.ToLower(strings.TrimSpace(in.Family))
	qFilter := strings.ToLower(strings.TrimSpace(in.Q))
	filtered := make([]ZooModel, 0, len(all))
	for _, m := range all {
		if famFilter != "" && !strings.EqualFold(m.Family, famFilter) && !strings.Contains(strings.ToLower(m.Family), famFilter) {
			continue
		}
		if qFilter != "" {
			hay := strings.ToLower(m.ID + " " + m.Name + " " + m.Family + " " + m.Architecture + " " + m.Tier)
			if !strings.Contains(hay, qFilter) {
				continue
			}
		}
		filtered = append(filtered, m)
	}

	return &ModelsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       filtered,
		Total:      len(filtered),
		ByFamily:   countByFamily(filtered),
	}, nil
}

// getModel returns one Zoo model by ID, including radar axes, benchmarks,
// telemetry, recent runs, and compatible shared memory bank references.
func (o ops) getModel(ctx context.Context, in *ModelIDIn) (*ModelDetailOut, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("model id is required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	publicOnly := !allowPrivate
	wantID := strings.TrimSpace(in.ID)
	if decoded, err := url.PathUnescape(wantID); err == nil && decoded != "" {
		wantID = decoded
	}

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	all := buildZooModels(o.loadCatalog(ctx), res, publicOnly)
	for _, m := range all {
		if m.ID == wantID || strings.EqualFold(m.ID, wantID) {
			return &ModelDetailOut{
				Visibility: visibilityLabel(allowPrivate),
				Model:      m,
			}, nil
		}
	}
	return nil, zip.ErrNotFound("model not found")
}

// listDatasets indexes training & evaluation datasets referenced across visible
// research studies, benchmarks, runs, and artifacts.
func (o ops) listDatasets(ctx context.Context, in *DatasetsIn) (*DatasetsOut, error) {
	if in == nil {
		in = &DatasetsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	all := buildZooDatasets(res)

	dom := strings.ToLower(strings.TrimSpace(in.Domain))
	q := strings.ToLower(strings.TrimSpace(in.Q))
	out := make([]ZooDataset, 0, len(all))
	for _, ds := range all {
		if dom != "" && !strings.EqualFold(ds.Domain, dom) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(ds.ID + " " + ds.Name + " " + ds.Domain + " " + strings.Join(ds.Tags, " "))
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, ds)
	}
	return &DatasetsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       out,
		Total:      len(out),
	}, nil
}

// listRuns provides a filterable, cursor-paginated explorer across all visible
// training, evolution, inference, systems, memory, federated, and benchmark runs.
func (o ops) listRuns(ctx context.Context, in *RunsIn) (*RunsOut, error) {
	if in == nil {
		in = &RunsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	limit := in.Limit
	if limit < 0 || limit > 200 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "limit must be 1 to 200")
	}
	if limit == 0 {
		limit = 50
	}
	offset, ok := decodeRunCursor(strings.TrimSpace(in.Cursor))
	if !ok {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid cursor")
	}

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	all := buildZooRuns(res, !allowPrivate)

	dom := strings.ToLower(strings.TrimSpace(in.Domain))
	modelF := strings.ToLower(strings.TrimSpace(in.Model))
	studyF := strings.ToLower(strings.TrimSpace(in.Study))
	benchF := strings.ToLower(strings.TrimSpace(in.Benchmark))
	sciF := strings.ToLower(strings.TrimSpace(in.Scientist))
	outF := strings.ToLower(strings.TrimSpace(in.Outcome))
	q := strings.ToLower(strings.TrimSpace(in.Q))

	matched := make([]ZooRun, 0, len(all))
	for _, r := range all {
		if dom != "" && !strings.EqualFold(r.Domain, dom) {
			continue
		}
		if modelF != "" && !strings.EqualFold(r.Model, modelF) && !strings.Contains(strings.ToLower(r.Model), modelF) {
			continue
		}
		if studyF != "" && !strings.EqualFold(r.Study, studyF) {
			continue
		}
		if benchF != "" && !strings.EqualFold(r.Benchmark, benchF) {
			continue
		}
		if sciF != "" && !strings.Contains(strings.ToLower(r.Scientist), sciF) {
			continue
		}
		if outF != "" && !strings.EqualFold(r.Outcome, outF) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(r.ID + " " + r.Model + " " + r.Study + " " + r.Benchmark + " " + r.Domain + " " + r.Notes)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		matched = append(matched, r)
	}

	total := len(matched)
	if offset >= total {
		return &RunsOut{
			Visibility: visibilityLabel(allowPrivate),
			Data:       []ZooRun{},
			Total:      total,
		}, nil
	}
	end := offset + limit
	nextCursor := ""
	if end < total {
		nextCursor = encodeRunCursor(end)
	} else {
		end = total
	}
	return &RunsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       matched[offset:end],
		Total:      total,
		NextCursor: nextCursor,
	}, nil
}

// federated returns open network federated training & DSO status (ZIP-0410 /
// ZIP-0423), honestly distinguishing spec_and_reference from live_rounds.
func (o ops) federated(ctx context.Context, in *ScopeIn) (*FederatedOut, error) {
	if in == nil {
		in = &ScopeIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	out := buildFederated(res, visibilityLabel(allowPrivate))
	return &out, nil
}

// chain returns live on-chain Zoo/Hanzo L1 and Quasar consensus state (15s TTL
// cached, graceful degradation on timeout), PoAI anchor receipts, and ZIP links.
func (o ops) chain(ctx context.Context, _ *noIn) (*ChainOut, error) {
	snap, err := o.loadChain(ctx)
	res, _ := o.loadResearch(ctx, defaultPublicOrg(), false)

	out := &ChainOut{
		Status:      "live",
		Cached:      snap.Cached,
		ZooMainnet:  snap.ZooMainnet,
		HanzoMainnet: snap.HanzoMainnet,
		QChain:      snap.QChain,
		Quasar:      snap.Quasar,
		PoAIAnchors: buildPoAIAnchors(res),
		Governance: GovernanceLinks{
			ZIPsURL:    zipsGovernanceURL,
			NetworkURL: zooNetworkURL,
			KeyZIPs:    []string{"ZIP-0410", "ZIP-0423"},
		},
	}
	if !snap.FetchedAt.IsZero() {
		out.FetchedAt = snap.FetchedAt.UTC().Format(time.RFC3339)
	}
	if err != nil {
		out.Status = "degraded"
		out.Detail = "chain state upstream temporarily unavailable"
	}
	return out, nil
}

// listMemoryBanks returns cross-model Shared Memory Banks mountable across
// compatible Zoo models and monetizable on zoo.network.
func (o ops) listMemoryBanks(ctx context.Context, in *MemoryBanksIn) (*MemoryBanksOut, error) {
	if in == nil {
		in = &MemoryBanksIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	publicOnly := !allowPrivate

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	models := buildZooModels(o.loadCatalog(ctx), res, publicOnly)
	all := buildMemoryBanks(res, models, publicOnly)

	kindF := normalizeMemoryKindFilter(in.Kind)
	modelF := strings.ToLower(strings.TrimSpace(in.CompatibleModel))
	q := strings.ToLower(strings.TrimSpace(in.Q))

	filtered := make([]MemoryBank, 0, len(all))
	for _, b := range all {
		if kindF != "" && !strings.EqualFold(b.Kind, kindF) {
			continue
		}
		if modelF != "" && !containsModelFold(b.CompatibleModels, modelF) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(b.ID + " " + b.Name + " " + b.Description + " " + b.Kind + " " + b.SchemaVersion)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		filtered = append(filtered, b)
	}
	return &MemoryBanksOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       filtered,
		Total:      len(filtered),
	}, nil
}

// getMemoryBank returns one Shared Memory Bank by ID, enforcing scope visibility.
func (o ops) getMemoryBank(ctx context.Context, in *MemoryBankIDIn) (*MemoryBank, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("memory bank id is required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	publicOnly := !allowPrivate

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	models := buildZooModels(o.loadCatalog(ctx), res, publicOnly)
	want := normalizeMemCommonsID(strings.TrimSpace(in.ID))
	for _, b := range buildMemoryBanks(res, models, publicOnly) {
		if b.ID == want || strings.EqualFold(b.ID, want) {
			bc := b
			return &bc, nil
		}
	}
	return nil, zip.ErrNotFound("memory bank not found")
}

// listCommons returns the unified zoo.network Open Network Social Commons feed
// across all shareable AI artifact kinds (weight, mem, agent, dataset, policy,
// system, study). Accepts ?kind=hmem as a backwards-compatible alias for mem.
func (o ops) listCommons(ctx context.Context, in *CommonsIn) (*CommonsOut, error) {
	if in == nil {
		in = &CommonsIn{}
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	publicOnly := !allowPrivate

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	models := buildZooModels(o.loadCatalog(ctx), res, publicOnly)
	all := buildCommonsArtifacts(res, models, publicOnly)

	kindF := normalizeCommonsKindFilter(in.Kind)
	modelF := strings.ToLower(strings.TrimSpace(in.CompatibleModel))
	q := strings.ToLower(strings.TrimSpace(in.Q))

	filtered := make([]CommonsArtifact, 0, len(all))
	byKind := map[string]int{
		ArtifactKindWeight:  0,
		ArtifactKindMem:     0,
		ArtifactKindAgent:   0,
		ArtifactKindDataset: 0,
		ArtifactKindPolicy:  0,
		ArtifactKindSystem:  0,
		ArtifactKindStudy:   0,
	}
	for _, a := range all {
		if kindF != "" && !strings.EqualFold(a.Kind, kindF) {
			continue
		}
		if modelF != "" && !containsModelFold(a.CompatibleModels, modelF) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(a.ID + " " + a.Name + " " + a.Description + " " + a.Kind + " " + strings.Join(a.Tags, " "))
			if !strings.Contains(hay, q) {
				continue
			}
		}
		filtered = append(filtered, a)
		byKind[a.Kind]++
	}
	return &CommonsOut{
		Visibility: visibilityLabel(allowPrivate),
		Data:       filtered,
		Total:      len(filtered),
		ByKind:     byKind,
	}, nil
}

// getCommonsArtifact returns one Open Network Social Commons artifact by ID.
func (o ops) getCommonsArtifact(ctx context.Context, in *CommonsIDIn) (*CommonsArtifact, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("commons artifact id is required")
	}
	org, allowPrivate, err := authorizeScope(ctx, in.Org, in.IncludePrivate)
	if err != nil {
		return nil, err
	}
	publicOnly := !allowPrivate

	res, err := o.loadResearch(ctx, org, allowPrivate)
	if err != nil {
		return nil, err
	}
	models := buildZooModels(o.loadCatalog(ctx), res, publicOnly)
	want := normalizeMemCommonsID(strings.TrimSpace(in.ID))
	for _, a := range buildCommonsArtifacts(res, models, publicOnly) {
		if a.ID == want || strings.EqualFold(a.ID, want) {
			ac := a
			return &ac, nil
		}
	}
	return nil, zip.ErrNotFound("commons artifact not found")
}

func normalizeCommonsKindFilter(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "hmem" || k == ".mem" {
		return ArtifactKindMem
	}
	return k
}

func normalizeMemoryKindFilter(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "hmem_episodic" {
		return MemoryKindMemEpisodic
	}
	return k
}

func normalizeMemCommonsID(id string) string {
	if strings.HasPrefix(strings.ToLower(id), "hmem-commons-") {
		return "mem-commons-" + id[len("hmem-commons-"):]
	}
	return id
}

func containsModelFold(models []string, want string) bool {
	return slices.ContainsFunc(models, func(m string) bool {
		return strings.EqualFold(m, want) || strings.Contains(strings.ToLower(m), want)
	})
}

func asHTTPError(err error, target **zip.HTTPError) bool {
	if err == nil {
		return false
	}
	he, ok := err.(*zip.HTTPError)
	if ok {
		*target = he
		return true
	}
	return false
}
