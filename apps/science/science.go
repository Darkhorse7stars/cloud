package science

// science.go — the /v1/science composition surface.
//
// Every route is typed via zap-proto.io/zip so schemas, OpenAPI, MCP tools,
// CLI verbs, and generated SDKs project directly from Go source.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/memproof"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

type state struct {
	stores *cloud.OrgStore[*store]
}

var mounted *state

// Use mounts the /v1/science composition layer on app.
func Use(app cloud.Router, deps cloud.Deps) error {
	if cloud.DataDir() == "" {
		return fmt.Errorf("science.Use: empty cloud.DataDir()")
	}
	b := cloud.NewBase(deps, "science")
	mounted = &state{
		stores: cloud.NewOrgStore[*store](b, "science", openStore),
	}
	svc := &cloud.Service[*state]{Base: b, State: mounted}
	routes(app, svc)
	b.Log.Info("science composition layer mounted", "prefix", "/v1/science", "surfaces", len(AllSurfaces))
	return nil
}

// Shutdown closes every open per-org science metadata store.
func Shutdown() error {
	if mounted == nil || mounted.stores == nil {
		return nil
	}
	return mounted.stores.CloseAll()
}

//go:generate go run zap-proto.io/zip/cmd/zipdoc
func routes(app cloud.Router, s *cloud.Service[*state]) {
	o := ops{s: s}

	g := app.Group("/v1/science")
	g.Get("/health", o.health)
	g.Get("/topology", o.topology)

	g.Get("/programs", o.listPrograms)
	g.Post("/programs", o.putProgram, zip.WithStatus(http.StatusCreated))
	g.Get("/programs/:id", o.getProgram)

	g.Get("/benchmarks", o.listBenchmarks)
	g.Get("/benchmarks/:id", o.getBenchmark)
	g.Get("/protocols", o.listProtocols)
	g.Get("/protocols/:id", o.getProtocol)
	g.Get("/credits", o.listCredits)

	g.Get("/studies", o.listStudies)
	g.Post("/studies", o.putStudy, zip.WithStatus(http.StatusCreated))
	g.Get("/studies/:id", o.getStudy)
	g.Get("/studies/:id/reconcile", o.reconcileStudy)

	g.Post("/operations", o.recordOperation, zip.WithStatus(http.StatusCreated))
	g.Get("/operations", o.listOperations)
	g.Get("/runs/:run_id", o.getRunLineage)
}

type ops struct{ s *cloud.Service[*state] }

type noIn struct{}

func tenant(ctx context.Context) (org, project string, err error) {
	org, err = principal.Acting(ctx)
	if err != nil {
		return "", "", err
	}
	project = principal.ProjectFrom(ctx)
	if principal.IsDefaultProject(project) {
		project = ""
	}
	return org, project, nil
}

func storeFor(s *cloud.Service[*state], org, project string) (*store, error) {
	ns, err := principal.OrgNamespace(org, project)
	if err != nil {
		return nil, err
	}
	return s.State.stores.For(ns)
}

func actorOf(ctx context.Context) string {
	c, ok := cloud.Request(ctx)
	if !ok {
		return ""
	}
	if email := strings.TrimSpace(c.UserEmail()); email != "" {
		return email
	}
	return strings.TrimSpace(cloud.Who(ctx).User)
}

func refusal(code, msg string) error {
	return &zip.HTTPError{Status: http.StatusConflict, Code: code, Msg: msg}
}

// ── health & topology ─────────────────────────────────────────────────────────

type healthOut struct {
	// OK is true when the /v1/science composition routes are mounted and dispatching.
	OK bool `json:"ok"`
	// Subsystem names the subsystem ("science").
	Subsystem string `json:"subsystem"`
}

// health reports liveness of the /v1/science composition surface.
func (o ops) health(_ context.Context, _ *noIn) (*healthOut, error) {
	return &healthOut{OK: true, Subsystem: "science"}, nil
}

// topology returns the Unified Hanzo Science composition map linking the nine
// canonical operations (design..publish) onto the eight existing Hanzo APIs
// with zero duplicate evidence databases.
func (o ops) topology(_ context.Context, _ *noIn) (*Topology, error) {
	bindings := make([]OperationBinding, 0, len(CanonicalOperationOrder))
	for _, k := range CanonicalOperationOrder {
		bindings = append(bindings, OperationBinding{
			Operation: k,
			Surfaces:  slices.Clone(operationSurfaces[k]),
		})
	}
	defaults := DefaultPrograms()
	progIDs := make([]string, 0, len(defaults))
	for _, p := range defaults {
		progIDs = append(progIDs, p.ID)
	}
	benchSpecs := CanonicalBenchmarkSpecs()
	benchIDs := make([]string, 0, len(benchSpecs))
	for _, b := range benchSpecs {
		benchIDs = append(benchIDs, b.ID)
	}
	protoSpecs := CanonicalProtocolSpecs()
	protoIDs := make([]string, 0, len(protoSpecs))
	for _, p := range protoSpecs {
		protoIDs = append(protoIDs, p.ID)
	}
	return &Topology{
		Subsystem:              "science",
		DuplicateEvidenceStore: false,
		Surfaces:               slices.Clone(AllSurfaces),
		StudyModes:             []StudyMode{ModeExploratory, ModeConfirmatory, ModeReplication, ModeQualification, ModeMonitoring},
		Operations:             bindings,
		Programs:               progIDs,
		Benchmarks:             benchIDs,
		Protocols:              protoIDs,
	}, nil
}

// ── programs ──────────────────────────────────────────────────────────────────

type idRef struct {
	// ID is the resource slug from the URL path.
	ID string `json:"id" path:"id"`
}

type programList struct {
	// Data holds the canonical and tenant-registered Hanzo Science programs, ordered by id.
	Data []Program `json:"data"`
	// Total is the number of programs returned.
	Total int `json:"total"`
}

type programIn struct {
	// ID is the program slug (e.g. zen, kai, enso, hanzo-engine, hanzo-agents, infrastructure, product-science, research-methods).
	ID string `json:"id" validate:"required"`
	// Name is the program's display name.
	Name string `json:"name" validate:"required"`
	// Owner is the accountable owner for this program.
	Owner string `json:"owner" validate:"required"`
	// Charter states the program's scientific mandate and scope.
	Charter string `json:"charter" validate:"required"`
	// ComputeBudgetUSD is the approved compute budget ceiling in USD (non-negative).
	ComputeBudgetUSD float64 `json:"computeBudgetUsd"`
	// ComputeSpentUSD is the cumulative compute spend attributed to this program (non-negative).
	ComputeSpentUSD float64 `json:"computeSpentUsd"`
	// AcceptancePolicy defines minimum rigor and approval gates for this program.
	AcceptancePolicy *AcceptancePolicy `json:"acceptancePolicy,omitempty"`
	// Surfaces lists which of the eight existing Hanzo API surfaces this program composes.
	// Defaults to all eight surfaces when omitted.
	Surfaces []string `json:"surfaces,omitempty"`
}

// listPrograms returns every Hanzo Science program for the caller's org and
// project, overlaying tenant customizations onto the canonical eight default programs.
func (o ops) listPrograms(ctx context.Context, _ *noIn) (*programList, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	stored, err := st.listPrograms(ctx, project)
	if err != nil {
		return nil, err
	}
	byID := map[string]Program{}
	for _, p := range DefaultPrograms() {
		p.Project = project
		byID[p.ID] = p
	}
	for _, p := range stored {
		p.BuiltIn = false
		byID[p.ID] = p
	}
	out := make([]Program, 0, len(byID))
	for _, p := range byID {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return &programList{Data: out, Total: len(out)}, nil
}

// getProgram returns one Hanzo Science program by slug.
func (o ops) getProgram(ctx context.Context, in *idRef) (*Program, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if !slugRE.MatchString(id) {
		return nil, zip.ErrNotFound("program not found")
	}
	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	if p, ok, err := st.getProgram(ctx, project, id); err != nil {
		return nil, err
	} else if ok {
		return &p, nil
	}
	for _, p := range DefaultPrograms() {
		if p.ID == id {
			p.Project = project
			return &p, nil
		}
	}
	return nil, zip.ErrNotFound("program not found")
}

// putProgram registers or updates a Hanzo Science program (owner, charter,
// compute budget, and acceptance policy) for the caller's org and project.
func (o ops) putProgram(ctx context.Context, in *programIn) (*Program, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if !slugRE.MatchString(id) {
		return nil, zip.ErrBadRequest("program id must be a slug [A-Za-z0-9][A-Za-z0-9._:-]{0,127}")
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Owner) == "" || strings.TrimSpace(in.Charter) == "" {
		return nil, zip.ErrBadRequest("program requires name, owner, and charter")
	}
	if in.ComputeBudgetUSD < 0 || in.ComputeSpentUSD < 0 {
		return nil, zip.ErrBadRequest("computeBudgetUsd and computeSpentUsd must be non-negative")
	}
	surfs := in.Surfaces
	if len(surfs) == 0 {
		surfs = slices.Clone(AllSurfaces)
	} else {
		for _, sf := range surfs {
			if !slices.Contains(AllSurfaces, sf) {
				return nil, zip.Errorf(http.StatusUnprocessableEntity, "unknown surface %q; must be one of %v", sf, AllSurfaces)
			}
		}
	}
	pol := AcceptancePolicy{
		MinQuestions:        100,
		RequireIntervals:    true,
		RequireConfirmatory: true,
		MaxRegression:       0.01,
		RequiredApprovals:   1,
		AllowedModes:        []StudyMode{ModeExploratory, ModeConfirmatory, ModeReplication, ModeQualification, ModeMonitoring},
	}
	if in.AcceptancePolicy != nil {
		pol = *in.AcceptancePolicy
		if pol.MinQuestions < 0 || pol.MaxRegression < 0 || pol.RequiredApprovals < 0 {
			return nil, zip.ErrBadRequest("acceptancePolicy numeric thresholds must be non-negative")
		}
		if len(pol.AllowedModes) == 0 {
			pol.AllowedModes = []StudyMode{ModeExploratory, ModeConfirmatory, ModeReplication, ModeQualification, ModeMonitoring}
		}
		for _, m := range pol.AllowedModes {
			if !m.Valid() {
				return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid study mode %q in acceptancePolicy.allowedModes", m)
			}
		}
	}

	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	createdAt := now
	createdBy := actorOf(ctx)
	if prev, ok, err := st.getProgram(ctx, project, id); err == nil && ok {
		createdAt = prev.CreatedAt
		createdBy = prev.CreatedBy
	}
	p := Program{
		Project:          project,
		ID:               id,
		Name:             strings.TrimSpace(in.Name),
		Owner:            strings.TrimSpace(in.Owner),
		Charter:          strings.TrimSpace(in.Charter),
		ComputeBudgetUSD: in.ComputeBudgetUSD,
		ComputeSpentUSD:  in.ComputeSpentUSD,
		AcceptancePolicy: pol,
		Surfaces:         surfs,
		BuiltIn:          false,
		CreatedBy:        createdBy,
		CreatedAt:        createdAt,
		UpdatedAt:        now,
	}
	if err := st.upsertProgram(ctx, p); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save program: %v", err)
	}
	return &p, nil
}

// ── studies (epistemic modes & pre-registered expected runs) ──────────────────

type studyIn struct {
	// ID is the study slug, unique within the project.
	ID string `json:"id" validate:"required"`
	// ProgramID names the governing program (e.g. zen, kai, enso).
	ProgramID string `json:"programId" validate:"required"`
	// Title is the human-readable study title.
	Title string `json:"title" validate:"required"`
	// Question is the falsifiable question or hypothesis this study investigates.
	// Required for confirmatory, replication, and qualification studies.
	Question string `json:"question"`
	// Mode is exploratory, confirmatory, replication, qualification, or monitoring.
	// Once registered as exploratory, a study cannot be promoted in-place to a
	// confirmatory mode; register a new study citing parentStudyId instead.
	Mode StudyMode `json:"mode" validate:"required"`
	// ParentStudyID optionally links a confirmatory or replication study back to
	// a prior exploratory or reference study.
	ParentStudyID string `json:"parentStudyId,omitempty"`
	// ExpectedRuns lists the planned executions registered BEFORE running so
	// missing, failed, or partial runs are reconciled visibly.
	ExpectedRuns []PlannedRun `json:"expectedRuns,omitempty"`
}

type studyFilter struct {
	// ProgramID narrows studies to one governing program.
	ProgramID string `json:"programId"`
	// Mode narrows studies to one epistemic mode.
	Mode StudyMode `json:"mode"`
}

type studyList struct {
	// Data holds the matching studies, ordered by id.
	Data []Study `json:"data"`
	// Total is the number of studies returned.
	Total int `json:"total"`
}

// putStudy registers or updates a scientific study while strictly enforcing
// epistemic mode invariants: exploratory studies can NEVER silently become
// confirmatory, replication, or qualification studies, and confirmatory-class
// studies freeze a deterministic pre-registration hash.
func (o ops) putStudy(ctx context.Context, in *studyIn) (*Study, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if !slugRE.MatchString(id) {
		return nil, zip.ErrBadRequest("study id must be a slug [A-Za-z0-9][A-Za-z0-9._:-]{0,127}")
	}
	programID := strings.TrimSpace(in.ProgramID)
	if !slugRE.MatchString(programID) {
		return nil, zip.ErrBadRequest("programId must be a valid slug")
	}
	if strings.TrimSpace(in.Title) == "" {
		return nil, zip.ErrBadRequest("study title is required")
	}
	if !in.Mode.Valid() {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"mode must be one of exploratory, confirmatory, replication, qualification, or monitoring (got %q)", in.Mode)
	}
	if in.Mode.IsConfirmatoryClass() && strings.TrimSpace(in.Question) == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"mode %q requires a non-empty pre-registered question/hypothesis", in.Mode)
	}

	// Validate planned runs: distinct studyId != benchmarkId, valid slugs.
	// Identical duplicate entries (e.g. from a retry) are deduplicated idempotently;
	// conflicting benchmark/candidate definitions under the same runId are rejected 422.
	seenRun := map[string]PlannedRun{}
	cleanedPlanned := make([]PlannedRun, 0, len(in.ExpectedRuns))
	for _, pr := range in.ExpectedRuns {
		rid := strings.TrimSpace(pr.RunID)
		bid := strings.TrimSpace(pr.BenchmarkID)
		cid := strings.TrimSpace(pr.CandidateID)
		am := strings.TrimSpace(pr.AgentModel)
		ah := strings.TrimSpace(pr.AgentHarness)
		eg := strings.TrimSpace(pr.ExperimentGroup)
		if !slugRE.MatchString(rid) || !slugRE.MatchString(bid) {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "planned run requires valid runId and benchmarkId slugs")
		}
		if strings.EqualFold(id, bid) {
			return nil, zip.Errorf(http.StatusUnprocessableEntity,
				"planned run benchmarkId %q must be distinct from study id %q", bid, id)
		}
		norm := PlannedRun{
			RunID:           rid,
			BenchmarkID:     bid,
			CandidateID:     cid,
			AgentModel:      am,
			AgentHarness:    ah,
			ExperimentGroup: eg,
		}
		if prev, dup := seenRun[rid]; dup {
			if prev == norm {
				continue
			}
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "conflicting duplicate planned runId %q", rid)
		}
		seenRun[rid] = norm
		cleanedPlanned = append(cleanedPlanned, norm)
	}

	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}

	// Verify governing program exists (tenant or canonical default) and allows this mode.
	prog, err := o.resolveProgram(ctx, st, project, programID)
	if err != nil {
		return nil, err
	}
	if len(prog.AcceptancePolicy.AllowedModes) > 0 && !slices.Contains(prog.AcceptancePolicy.AllowedModes, in.Mode) {
		return nil, refusal("mode_not_allowed",
			fmt.Sprintf("program %q does not allow study mode %q", programID, in.Mode))
	}

	now := time.Now().UTC().Format(time.RFC3339)
	createdAt := now
	createdBy := actorOf(ctx)
	var preregHash, preregAt string

	prev, exists, err := st.getStudy(ctx, project, id)
	if err != nil {
		return nil, err
	}
	if exists {
		// EPISTEMIC INTEGRITY INVARIANT: an exploratory or monitoring study can
		// NEVER silently become confirmatory, replication, or qualification.
		if !prev.Mode.IsConfirmatoryClass() && in.Mode.IsConfirmatoryClass() {
			return nil, refusal("epistemic_mode_locked",
				fmt.Sprintf("study %q is %q and cannot be silently promoted to %q; register a new pre-registered %q study with parentStudyId=%q instead",
					id, prev.Mode, in.Mode, in.Mode, id))
		}
		if prev.Mode != in.Mode {
			return nil, refusal("epistemic_mode_locked",
				fmt.Sprintf("study %q mode is locked to %q and cannot be mutated to %q", id, prev.Mode, in.Mode))
		}
		createdAt = prev.CreatedAt
		createdBy = prev.CreatedBy
		preregHash = prev.PreregistrationHash
		preregAt = prev.PreregisteredAt
	}

	study := Study{
		Project:       project,
		ID:            id,
		ProgramID:     programID,
		Title:         strings.TrimSpace(in.Title),
		Question:      strings.TrimSpace(in.Question),
		Mode:          in.Mode,
		ParentStudyID: strings.TrimSpace(in.ParentStudyID),
		ExpectedRuns:  cleanedPlanned,
		CreatedBy:     createdBy,
		CreatedAt:     createdAt,
		UpdatedAt:     now,
	}
	if study.Mode.IsConfirmatoryClass() {
		wantHash := computePreregistrationHash(study)
		if exists && preregHash != "" && preregHash != wantHash {
			return nil, refusal("preregistration_frozen",
				fmt.Sprintf("study %q (%s) has a frozen pre-registration (%s); create a new study version rather than altering its design",
					id, study.Mode, preregHash))
		}
		study.PreregistrationHash = wantHash
		if preregAt == "" {
			preregAt = now
		}
		study.PreregisteredAt = preregAt
	}

	if err := st.upsertStudy(ctx, study); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "save study: %v", err)
	}
	return &study, nil
}

func (o ops) resolveProgram(ctx context.Context, st *store, project, programID string) (Program, error) {
	if p, ok, err := st.getProgram(ctx, project, programID); err != nil {
		return Program{}, err
	} else if ok {
		return p, nil
	}
	for _, p := range DefaultPrograms() {
		if p.ID == programID {
			p.Project = project
			return p, nil
		}
	}
	return Program{}, zip.Errorf(http.StatusUnprocessableEntity, "unknown programId %q", programID)
}

// listStudies lists scientific studies in the caller's org and project.
func (o ops) listStudies(ctx context.Context, in *studyFilter) (*studyList, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	if in.Mode != "" && !in.Mode.Valid() {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid study mode %q", in.Mode)
	}
	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	list, err := st.listStudies(ctx, project, strings.TrimSpace(in.ProgramID), in.Mode)
	if err != nil {
		return nil, err
	}
	return &studyList{Data: list, Total: len(list)}, nil
}

// getStudy returns one study definition by id.
func (o ops) getStudy(ctx context.Context, in *idRef) (*Study, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if !slugRE.MatchString(id) {
		return nil, zip.ErrNotFound("study not found")
	}
	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	study, ok, err := st.getStudy(ctx, project, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zip.ErrNotFound("study not found")
	}
	return &study, nil
}

// reconcileStudy reconciles a study's pre-registered expected runs against all
// append-only operations recorded for it, preserving failed and partial runs visibly.
func (o ops) reconcileStudy(ctx context.Context, in *idRef) (*StudyReconciliation, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if !slugRE.MatchString(id) {
		return nil, zip.ErrNotFound("study not found")
	}
	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	study, ok, err := st.getStudy(ctx, project, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zip.ErrNotFound("study not found")
	}
	opsList, err := st.listOperations(ctx, opQuery{project: project, studyID: study.ID})
	if err != nil {
		return nil, err
	}
	rec := computeStudyReconciliation(study, opsList)
	return &rec, nil
}

func computeStudyReconciliation(study Study, opsList []Operation) StudyReconciliation {
	rec := StudyReconciliation{
		Study:           study,
		Blocks:          []string{},
		Expected:        make([]ExpectedRunState, 0, len(study.ExpectedRuns)),
		TotalOperations: len(opsList),
	}
	byRun := map[string][]Operation{}
	for _, op := range opsList {
		byRun[op.Ref.RunID] = append(byRun[op.Ref.RunID], op)
		if op.Status.IsFailureOrPartial() {
			rec.FailedOrPartial++
		}
		confirmed, falsKind := ClassifyOperationDiscovery(op)
		if confirmed {
			rec.ConfirmedImprovements++
		} else if falsKind != "" {
			rec.FalsificationDiscoveries++
		}
	}
	rec.ScientificCredit = rec.ConfirmedImprovements + rec.FalsificationDiscoveries
	if !study.Mode.IsConfirmatoryClass() {
		rec.Blocks = append(rec.Blocks, fmt.Sprintf("study mode is %q; exploratory or monitoring results cannot support confirmatory claims", study.Mode))
	}
	if len(study.ExpectedRuns) == 0 && study.Mode.IsConfirmatoryClass() {
		rec.Blocks = append(rec.Blocks, "study declares no pre-registered expectedRuns")
	}
	for _, pr := range study.ExpectedRuns {
		runOps := byRun[pr.RunID]
		state := ExpectedRunState{
			RunID:       pr.RunID,
			BenchmarkID: pr.BenchmarkID,
			CandidateID: pr.CandidateID,
			Operations:  len(runOps),
		}
		if len(runOps) == 0 {
			state.Status = "missing"
			rec.Missing++
			rec.Blocks = append(rec.Blocks, fmt.Sprintf("expected run %q (%s) is missing", pr.RunID, pr.BenchmarkID))
		} else {
			latest := runOps[len(runOps)-1].Status
			for _, op := range runOps {
				if op.Status.IsFailureOrPartial() {
					state.PreservedFailures++
				}
			}
			state.Status = string(latest)
			if latest == StatusComplete {
				rec.Complete++
			} else {
				rec.Blocks = append(rec.Blocks, fmt.Sprintf("expected run %q (%s) status is %q, not complete", pr.RunID, pr.BenchmarkID, latest))
			}
		}
		rec.Expected = append(rec.Expected, state)
	}
	rec.ReadyForConfirmatory = len(rec.Blocks) == 0
	return rec
}

// ── composable operations & run lineage ───────────────────────────────────────

type operationIn struct {
	// ProgramID names the governing program (inferred from studyId when omitted).
	ProgramID string `json:"programId,omitempty"`
	// Kind is one of design, execute, observe, score, aggregate, compare, infer, review, or publish.
	Kind OperationKind `json:"kind" validate:"required"`
	// Surface is the authoritative existing Hanzo API surface backing this operation
	// (e.g. /v1/research, /v1/benchmark, /v1/eval). Must match the operation's allowed surfaces.
	Surface string `json:"surface" validate:"required"`
	// UpstreamRef is the pointer/URI on Surface (e.g. /v1/research/runs?id=run-1).
	UpstreamRef string `json:"upstreamRef,omitempty"`
	// Ref is the shared typed execution reference linking runId with distinct
	// studyId, benchmarkId, candidateId, itemId, and traceId.
	Ref RunRef `json:"runRef" validate:"required"`
	// Status is planned, running, complete, partial, failed, inconsistent, or aborted.
	// Defaults to complete when omitted. Failed and partial runs are preserved permanently.
	Status OperationStatus `json:"status,omitempty"`
	// ConfirmatoryClaim marks a review or publish operation as making a confirmatory
	// or qualification claim. Refused on exploratory studies or incomplete expected runs.
	ConfirmatoryClaim bool `json:"confirmatoryClaim,omitempty"`
	// DiscoveryKind optionally tags this operation as a confirmed_improvement or a
	// first-class falsification/audit discovery (contradicted_claim, leaked_holdout,
	// contamination_finding, negative_control, verified_audit) for equal 1:1 credit.
	DiscoveryKind string `json:"discovery_kind,omitempty"`
	// Integrity supplies the 5-rule promotion integrity attestation evaluated
	// fail-closed on confirmatory review/publish claims (per-question evidence,
	// holdout blindness, training provenance, independent replication, safety/intelligence).
	Integrity *IntegrityAttestation `json:"integrity,omitempty"`
	// Summary is a concise description of this operation's outcome or failure reason.
	Summary string `json:"summary,omitempty"`
	// Metadata carries optional lightweight JSON pointers (never raw evidence rows).
	Metadata json.RawMessage `json:"metadata,omitempty"`
	// MemoryReceipts attaches Pure-PQ ML-DSA-65 signed memory recall receipts verified
	// fail-closed on write to prove exact memory commits and recall order seen by this run.
	MemoryReceipts []memproof.RecallReceipt `json:"memoryReceipts,omitempty"`
}

type operationFilter struct {
	// ProgramID narrows to operations under one program.
	ProgramID string `json:"programId"`
	// RunID narrows to operations sharing one execution runId.
	RunID string `json:"runId"`
	// StudyID narrows to operations linked to one study.
	StudyID string `json:"studyId"`
	// BenchmarkID narrows to operations linked to one benchmark.
	BenchmarkID string `json:"benchmarkId"`
	// CandidateID narrows to operations linked to one candidate digest.
	CandidateID string `json:"candidateId"`
	// AgentModel narrows to operations executed by one agent model.
	AgentModel string `json:"agentModel"`
	// AgentHarness narrows to operations executed by one agent harness.
	AgentHarness string `json:"agentHarness"`
	// MCPClient narrows to operations submitted via one MCP client.
	MCPClient string `json:"mcpClient"`
	// ExperimentGroup narrows to operations belonging to one experiment group.
	ExperimentGroup string `json:"experimentGroup"`
	// Kind narrows to one composable stage (design..publish).
	Kind OperationKind `json:"kind"`
	// Status narrows to one execution status (including failed and partial).
	Status OperationStatus `json:"status"`
}

type operationList struct {
	// Data holds the matching append-only operation records, chronological.
	Data []Operation `json:"data"`
	// Total is the number of operations returned.
	Total int `json:"total"`
}

type runIDRef struct {
	// RunID is the shared execution identifier from the URL path.
	RunID string `json:"run_id" path:"run_id"`
}

// recordOperation appends one composable science operation pointer linking a
// shared RunRef to its authoritative existing Hanzo API surface. Failed and
// partial runs are retained permanently, and confirmatory review/publish claims
// are refused for exploratory studies or studies with missing/incomplete expected runs.
func (o ops) recordOperation(ctx context.Context, in *operationIn) (*Operation, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	if !in.Kind.Valid() {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid operation kind %q", in.Kind)
	}
	if v := in.Integrity.vouches(); len(v) > 0 {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"%s are derived from the /v1/research ledger and never taken from a write; send them false or leave them out", strings.Join(v, ", "))
	}
	surface := strings.TrimSpace(in.Surface)
	if !slices.Contains(operationSurfaces[in.Kind], surface) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"surface %q is not a valid backing API for operation %q (allowed: %v)", surface, in.Kind, operationSurfaces[in.Kind])
	}
	ref := RunRef{
		RunID:           strings.TrimSpace(in.Ref.RunID),
		StudyID:         strings.TrimSpace(in.Ref.StudyID),
		BenchmarkID:     strings.TrimSpace(in.Ref.BenchmarkID),
		CandidateID:     strings.TrimSpace(in.Ref.CandidateID),
		ItemID:          strings.TrimSpace(in.Ref.ItemID),
		TraceID:         strings.TrimSpace(in.Ref.TraceID),
		AgentModel:      strings.TrimSpace(in.Ref.AgentModel),
		AgentHarness:    strings.TrimSpace(in.Ref.AgentHarness),
		MCPClient:       strings.TrimSpace(in.Ref.MCPClient),
		ExperimentGroup: strings.TrimSpace(in.Ref.ExperimentGroup),
	}
	if err := ref.Validate(); err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%s", err.Error())
	}
	status := in.Status
	if status == "" {
		status = StatusComplete
	}
	if !status.Valid() {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid operation status %q", status)
	}

	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	programID := strings.TrimSpace(in.ProgramID)
	if ref.StudyID != "" {
		study, found, err := st.getStudy(ctx, project, ref.StudyID)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, zip.Errorf(http.StatusUnprocessableEntity, "unknown studyId %q in project", ref.StudyID)
		}
		if programID == "" {
			programID = study.ProgramID
		}
		// Confirmatory guard on review/publish: exploratory studies can NEVER
		// certify confirmatory claims, and missing/partial/failed expected runs fail closed.
		if in.ConfirmatoryClaim && (in.Kind == OpPublish || in.Kind == OpReview) {
			if !study.Mode.IsConfirmatoryClass() {
				return nil, refusal("exploratory_cannot_confirm",
					fmt.Sprintf("study %q is %q; exploratory or monitoring studies cannot make confirmatory %s claims",
						study.ID, study.Mode, in.Kind))
			}
			existingOps, err := st.listOperations(ctx, opQuery{project: project, studyID: study.ID})
			if err != nil {
				return nil, err
			}
			rec := computeStudyReconciliation(study, existingOps)
			if !rec.ReadyForConfirmatory {
				return nil, refusal("incomplete_study_evidence",
					fmt.Sprintf("cannot certify confirmatory %s for study %q: %s", in.Kind, study.ID, strings.Join(rec.Blocks, "; ")))
			}
			// Fail-closed 5-rule scientific integrity promotion gate on confirmatory claims.
			reasons, primaryCode := EvaluateFiveRuleGate(in.Integrity, ref.RunID)
			if len(reasons) > 0 {
				return nil, (&zip.HTTPError{
					Status: http.StatusConflict,
					Code:   primaryCode,
					Msg:    fmt.Sprintf("confirmatory %s blocked by scientific integrity gate (%s): %s", in.Kind, primaryCode, reasons[0].Detail),
				}).With(map[string]any{
					"reasons":      reasons,
					"failed_codes": FailedCodesOf(reasons),
				})
			}
		}
	} else if in.ConfirmatoryClaim && (in.Kind == OpPublish || in.Kind == OpReview) {
		return nil, refusal("exploratory_cannot_confirm",
			"confirmatory review or publish requires a registered confirmatory, replication, or qualification studyId")
	}

	if err := validateOperationMemoryReceipts(in.MemoryReceipts); err != nil {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%s", err.Error())
	}
	discoveryKind := NormalizeDiscoveryKind(in.DiscoveryKind)
	if strings.TrimSpace(in.DiscoveryKind) != "" && discoveryKind == "" {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid discovery_kind %q", in.DiscoveryKind)
	}

	op := Operation{
		ID:                mint.ID("sciop"),
		Project:           project,
		ProgramID:         programID,
		Kind:              in.Kind,
		Surface:           surface,
		UpstreamRef:       strings.TrimSpace(in.UpstreamRef),
		Ref:               ref,
		Status:            status,
		ConfirmatoryClaim: in.ConfirmatoryClaim,
		DiscoveryKind:     discoveryKind,
		Integrity:         in.Integrity,
		Summary:           strings.TrimSpace(in.Summary),
		Metadata:          in.Metadata,
		MemoryReceipts:    in.MemoryReceipts,
		RecordedBy:        actorOf(ctx),
		RecordedAt:        time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := st.appendOperation(ctx, op); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "record operation: %v", err)
	}
	return &op, nil
}

// listOperations returns append-only science operation pointers filtered by
// program, runId, studyId, benchmarkId, candidateId, kind, or status.
func (o ops) listOperations(ctx context.Context, in *operationFilter) (*operationList, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	if in.Kind != "" && !in.Kind.Valid() {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid operation kind %q", in.Kind)
	}
	if in.Status != "" && !in.Status.Valid() {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "invalid operation status %q", in.Status)
	}
	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	list, err := st.listOperations(ctx, opQuery{
		project:         project,
		programID:       strings.TrimSpace(in.ProgramID),
		runID:           strings.TrimSpace(in.RunID),
		studyID:         strings.TrimSpace(in.StudyID),
		benchmarkID:     strings.TrimSpace(in.BenchmarkID),
		candidateID:     strings.TrimSpace(in.CandidateID),
		agentModel:      strings.TrimSpace(in.AgentModel),
		agentHarness:    strings.TrimSpace(in.AgentHarness),
		mcpClient:       strings.TrimSpace(in.MCPClient),
		experimentGroup: strings.TrimSpace(in.ExperimentGroup),
		kind:            in.Kind,
		status:          in.Status,
	})
	if err != nil {
		return nil, err
	}
	return &operationList{Data: list, Total: len(list)}, nil
}

// getRunLineage returns the complete cross-surface lineage for one shared
// run_id, preserving distinct study_id, benchmark_id, candidate_id, item_id,
// and trace_id links as well as every retained failed or partial operation.
func (o ops) getRunLineage(ctx context.Context, in *runIDRef) (*RunLineage, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	runID := strings.TrimSpace(in.RunID)
	if !slugRE.MatchString(runID) {
		return nil, zip.ErrNotFound("run not found")
	}
	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	opsList, err := st.listOperations(ctx, opQuery{project: project, runID: runID})
	if err != nil {
		return nil, err
	}
	if len(opsList) == 0 {
		return nil, zip.ErrNotFound("run not found")
	}
	lin := &RunLineage{
		RunID:           runID,
		StudyIDs:        []string{},
		BenchmarkIDs:    []string{},
		CandidateIDs:    []string{},
		ItemIDs:         []string{},
		TraceIDs:        []string{},
		StagesCovered:   []OperationKind{},
		SurfacesTouched: []string{},
		Operations:      opsList,
	}
	addUnique := func(dst *[]string, v string) {
		if v != "" && !slices.Contains(*dst, v) {
			*dst = append(*dst, v)
		}
	}
	stageSet := map[OperationKind]bool{}
	for _, op := range opsList {
		addUnique(&lin.StudyIDs, op.Ref.StudyID)
		addUnique(&lin.BenchmarkIDs, op.Ref.BenchmarkID)
		addUnique(&lin.CandidateIDs, op.Ref.CandidateID)
		addUnique(&lin.ItemIDs, op.Ref.ItemID)
		addUnique(&lin.TraceIDs, op.Ref.TraceID)
		addUnique(&lin.SurfacesTouched, op.Surface)
		stageSet[op.Kind] = true
		if op.Status.IsFailureOrPartial() {
			lin.HasFailedOrPartial = true
		}
	}
	for _, k := range CanonicalOperationOrder {
		if stageSet[k] {
			lin.StagesCovered = append(lin.StagesCovered, k)
		}
	}
	sort.Strings(lin.StudyIDs)
	sort.Strings(lin.BenchmarkIDs)
	sort.Strings(lin.CandidateIDs)
	sort.Strings(lin.ItemIDs)
	sort.Strings(lin.TraceIDs)
	sort.Strings(lin.SurfacesTouched)
	if rcptIDs, memCommits := collectLineageMemoryProvenance(opsList); len(rcptIDs) > 0 || len(memCommits) > 0 {
		lin.MemoryReceiptIDs = rcptIDs
		lin.MemoryCommits = memCommits
	}
	return lin, nil
}

// ── canonical benchmark suites & scientific discovery credits ─────────────────

type benchmarkSpecList struct {
	// Data holds the canonical model-agnostic scientific benchmark specifications.
	Data []CanonicalBenchmarkSpec `json:"data"`
	// Total is the number of canonical benchmark specifications returned.
	Total int `json:"total"`
}

// listBenchmarks returns the canonical model-agnostic Hanzo Science benchmark
// specifications (including recursive-si-v1 with its 6 tracks, 6 ablation arms,
// and efficiency/attribution schema).
func (o ops) listBenchmarks(_ context.Context, _ *noIn) (*benchmarkSpecList, error) {
	specs := CanonicalBenchmarkSpecs()
	return &benchmarkSpecList{Data: specs, Total: len(specs)}, nil
}

// getBenchmark returns one canonical Hanzo Science benchmark specification by id.
func (o ops) getBenchmark(_ context.Context, in *idRef) (*CanonicalBenchmarkSpec, error) {
	id := strings.TrimSpace(in.ID)
	for _, s := range CanonicalBenchmarkSpecs() {
		if s.ID == id {
			cp := s
			return &cp, nil
		}
	}
	return nil, zip.ErrNotFound("benchmark spec not found")
}

type protocolSpecList struct {
	// Data holds the canonical model-agnostic Hanzo Science autopilot protocol specifications.
	Data []CanonicalProtocolSpec `json:"data"`
	// Total is the number of canonical protocol specifications returned.
	Total int `json:"total"`
}

// listProtocols returns all canonical model-agnostic Hanzo Science autopilot
// protocol specifications (including surgical-1by1-autopilot-v1).
func (o ops) listProtocols(_ context.Context, _ *noIn) (*protocolSpecList, error) {
	specs := CanonicalProtocolSpecs()
	return &protocolSpecList{Data: specs, Total: len(specs)}, nil
}

// getProtocol returns one canonical Hanzo Science autopilot protocol specification by id.
func (o ops) getProtocol(_ context.Context, in *idRef) (*CanonicalProtocolSpec, error) {
	id := strings.TrimSpace(in.ID)
	for _, s := range CanonicalProtocolSpecs() {
		if s.ID == id {
			cp := s
			return &cp, nil
		}
	}
	return nil, zip.ErrNotFound("protocol spec not found")
}

type creditsFilter struct {
	// ProgramID narrows credit scoring to operations under one governing program.
	ProgramID string `json:"programId"`
	// StudyID narrows credit scoring to operations under one study.
	StudyID string `json:"studyId"`
	// ExperimentGroup narrows credit scoring to one head-to-head experiment group.
	ExperimentGroup string `json:"experimentGroup"`
}

// listCredits returns the symmetric scientific discovery credit leaderboard,
// awarding equal 1:1 weight to confirmed_improvements and falsification_discoveries
// (contradicted_claim, leaked_holdout, contamination_finding, negative_control,
// verified_audit) so auditor and experimenter agents are rewarded symmetrically.
func (o ops) listCredits(ctx context.Context, in *creditsFilter) (*ScientificCreditsOut, error) {
	org, project, err := tenant(ctx)
	if err != nil {
		return nil, err
	}
	st, err := storeFor(o.s, org, project)
	if err != nil {
		return nil, err
	}
	opsList, err := st.listOperations(ctx, opQuery{
		project:         project,
		programID:       strings.TrimSpace(in.ProgramID),
		studyID:         strings.TrimSpace(in.StudyID),
		experimentGroup: strings.TrimSpace(in.ExperimentGroup),
	})
	if err != nil {
		return nil, err
	}

	type acc struct {
		row AgentCreditRow
	}
	byAgent := map[string]*acc{}
	var totalConfirmed, totalFalsified int
	for _, op := range opsList {
		model := strings.TrimSpace(op.Ref.AgentModel)
		harness := strings.TrimSpace(op.Ref.AgentHarness)
		if model == "" && harness == "" {
			if rb := strings.TrimSpace(op.RecordedBy); rb != "" {
				model = rb
			} else {
				model = "unattributed"
			}
		}
		key := strings.ToLower(model) + "\x00" + strings.ToLower(harness)
		a := byAgent[key]
		if a == nil {
			a = &acc{row: AgentCreditRow{
				AgentModel:             model,
				AgentHarness:           harness,
				FalsificationBreakdown: map[string]int{},
			}}
			byAgent[key] = a
		}
		a.row.OperationsCount++
		confirmed, falsKind := ClassifyOperationDiscovery(op)
		if confirmed {
			a.row.ConfirmedImprovements++
			totalConfirmed++
		} else if falsKind != "" {
			a.row.FalsificationDiscoveries++
			a.row.FalsificationBreakdown[falsKind]++
			totalFalsified++
		}
	}

	agents := make([]AgentCreditRow, 0, len(byAgent))
	for _, a := range byAgent {
		a.row.ScientificCredit = a.row.ConfirmedImprovements + a.row.FalsificationDiscoveries
		if len(a.row.FalsificationBreakdown) == 0 {
			a.row.FalsificationBreakdown = nil
		}
		agents = append(agents, a.row)
	}
	sort.Slice(agents, func(i, j int) bool {
		if agents[i].ScientificCredit != agents[j].ScientificCredit {
			return agents[i].ScientificCredit > agents[j].ScientificCredit
		}
		if agents[i].FalsificationDiscoveries != agents[j].FalsificationDiscoveries {
			return agents[i].FalsificationDiscoveries > agents[j].FalsificationDiscoveries
		}
		if agents[i].AgentModel != agents[j].AgentModel {
			return agents[i].AgentModel < agents[j].AgentModel
		}
		return agents[i].AgentHarness < agents[j].AgentHarness
	})
	for i := range agents {
		agents[i].Rank = i + 1
	}

	return &ScientificCreditsOut{
		TotalConfirmedImprovements:    totalConfirmed,
		TotalFalsificationDiscoveries: totalFalsified,
		TotalScientificCredit:         totalConfirmed + totalFalsified,
		Agents:                        agents,
	}, nil
}
