package ci

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/authz"
	upstream "hanzo.ai/ci"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// state is the mounted CI capability state. The upstream pollers and durable
// event recovery worker are started by build and stopped by Shutdown.
type state struct {
	h      http.Handler
	stores *cloud.OrgStore[*eventStore]
	kms    forge.Secrets
	log    *slog.Logger
	now    func() time.Time

	// dialForge overrides forge.Dial in tests.
	dialForge func(ctx context.Context) (*forge.Client, error)
	// emitEvent overrides client/auto.AutoEventDeliver in tests.
	emitEvent eventEmitter
	// fetchReleases overrides client/deploy.DeployReleases in tests.
	fetchReleases releaseFetcher
	// webhookSecret overrides KMS forge.WebhookRef lookup in tests.
	webhookSecret func(ctx context.Context) (string, error)
}

// stop ends the pollers and durable recovery goroutine. Package-level because
// the host calls Shutdown holding the Plugin, not the state.
var (
	stopMu sync.Mutex
	stop   context.CancelFunc
)

// Shutdown stops the pollers and durable event workers. Registered as this
// app's teardown in plugin/ci/main.go.
func Shutdown() error {
	stopMu.Lock()
	cancel := stop
	stop = nil
	stopMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// Use mounts the capability at /v1/ci — the canonical CI plane beside
// /v1/git and /v1/deploy as HIP-0139 requires.
func Use(app cloud.Router, deps cloud.Deps) error {
	return cloud.Use(app, deps, "ci", build, routes)
}

// build starts the dashboard's pollers, initializes the per-org durable event
// store, and launches the background completion observer + recovery loop.
//
// FAIL-CLOSED, NOT FAIL-TO-MOUNT: when upstream configuration does not resolve
// the subsystem still mounts and unconfigured read paths answer 503 honestly.
func build(b cloud.Base) (state, error) {
	ctx, cancel := context.WithCancel(context.Background())
	st := state{
		kms:           cloud.KMSPeer{},
		log:           slog.Default(),
		now:           time.Now,
		emitEvent:     defaultEmitEvent,
		fetchReleases: defaultFetchReleases,
	}
	if b.DataDir != "" || b.Durable != nil {
		st.stores = cloud.NewOrgStore[*eventStore](b, "ci", openEventStore)
	}
	h, err := upstream.ServeFromEnv(ctx, slog.Default())
	if err != nil {
		st.h = unconfigured(err)
		if b.Log != nil {
			b.Log.Warn("ci is not configured; /v1/ci will fail closed", "err", err)
		}
		if st.stores != nil {
			go st.runEventLoop(ctx)
			stopMu.Lock()
			stop = cancel
			stopMu.Unlock()
		} else {
			cancel()
		}
		return st, nil
	}
	st.h = h
	if st.stores != nil {
		go st.runEventLoop(ctx)
	}
	stopMu.Lock()
	stop = cancel
	stopMu.Unlock()
	return st, nil
}

// unconfigured answers every path with the reason, so a caller learns what is
// missing rather than that the address does not exist.
func unconfigured(cause error) http.Handler {
	body, err := json.Marshal(map[string]any{
		"status": http.StatusServiceUnavailable,
		"title":  "Service Unavailable",
		"detail": "ci is not configured: " + cause.Error(),
	})
	if err != nil {
		body = []byte(`{"status":503,"title":"Service Unavailable"}`)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write(body)
	})
}

// routes declares the complete canonical /v1/ci surface as TYPED ops so every
// projection (REST, OpenAPI, MCP, SDK, CLI) publishes the exact same contract.
func routes(app cloud.Router, s *cloud.Service[state]) {
	o := ops{s: s}
	g := app.Group("/v1/ci")
	g.Get("/runs", o.runs)
	g.Get("/runs/:id", o.getRun)
	g.Get("/runs/:id/jobs", o.runJobs)
	g.Get("/runs/:id/logs", o.runLogs)
	g.Get("/runs/:id/artifacts", o.runArtifacts)
	g.Get("/runners", o.runners)
	g.Get("/releases", o.releases)
	g.Get("/events", o.listEvents)
	g.Post("/events/run-completed", o.ingestRunCompleted)
	g.Post("/dependencies", o.declareDependency)
	g.Get("/dependencies", o.listDependencies)
	g.Get("/ledger", o.genesisLedger)
	g.Post("/attestations", o.attest)
	g.Get("/provenance", o.imageProvenance)
}

type ops struct{ s *cloud.Service[state] }

//go:generate go run zap-proto.io/zip/cmd/zipdoc

// estateNamespaces maps an estate IAM org to the forge namespaces it owns on
// git.hanzo.ai (mirrors forge/workspace.go owners). A non-estate org owns only
// its own namespace verbatim.
var estateNamespaces = map[string][]string{
	"hanzo": {"hanzo", "hanzoai", "hanzo-inc"},
	"lux":   {"lux", "luxfi"},
	"zoo":   {"zoo", "zooai"},
}

// coldWait bounds how long a first request after lazy plugin startup waits for
// the background poller's initial fetch to populate the run cache.
const coldWait = 8 * time.Second

// RunsQuery narrows GET /v1/ci/runs.
type RunsQuery struct {
	// Org filters runs to a single forge organization within the caller's scope.
	Org string `json:"org,omitempty"`
	// Repo filters runs to a repository ("owner/name" or "name" when Org is set).
	Repo string `json:"repo,omitempty"`
	// Ref filters runs to a branch or tag ref name.
	Ref string `json:"ref,omitempty"`
	// SHA filters runs to a commit SHA (full SHA or prefix).
	SHA string `json:"sha,omitempty"`
	// Status filters runs by lifecycle status (queued, waiting, in_progress, completed).
	Status string `json:"status,omitempty"`
	// Conclusion filters completed runs by conclusion (success, failure, cancelled, skipped).
	Conclusion string `json:"conclusion,omitempty"`
	// Limit caps the number of returned runs (0 keeps the default window, max 200).
	Limit int `json:"limit,omitempty"`
}

// runs lists recent builds across the caller's authorized namespaces, newest
// first, with optional org, repo, ref, sha, status, conclusion, and limit
// filters. Upstream Forge failures propagate explicitly as 502/503 instead of
// returning a misleading empty list.
func (o ops) runs(ctx context.Context, in *RunsQuery) (*upstream.Executions, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	org, ok := viewer(c)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	if in == nil {
		in = &RunsQuery{}
	}
	wantOrg := strings.TrimSpace(in.Org)
	if wantOrg == "" {
		wantOrg = strings.TrimSpace(c.Fiber().Query("org"))
	}
	wantRepo := strings.TrimSpace(in.Repo)
	wantRef := strings.TrimSpace(in.Ref)
	wantSHA := strings.TrimSpace(in.SHA)
	wantStatus := strings.ToLower(strings.TrimSpace(in.Status))
	wantConclusion := strings.ToLower(strings.TrimSpace(in.Conclusion))
	limit := in.Limit
	if limit > 200 {
		limit = 200
	}

	// Direct repository query against the Forge when a specific owner/repo is named.
	if owner, repoName, hasRepo := splitRepoArg(wantOrg, wantRepo); hasRepo {
		if !namespaceAllowed(org, owner) {
			return nil, zip.ErrForbidden("repository namespace is outside the caller's org")
		}
		if fc, err := o.forgeClient(ctx); err == nil {
			q := forge.RunQuery{Limit: limit}
			if len(wantSHA) == 40 && isHex(wantSHA) {
				q.SHA = wantSHA
			} else if wantRef != "" {
				q.Branch = wantRef
			}
			runs, err := fc.Machine().Runs(ctx, owner, repoName, q)
			if err != nil {
				return nil, forgeUpstreamErr(err)
			}
			out := &upstream.Executions{
				Executions: make([]upstream.Execution, 0, len(runs)),
				Repos:      1,
				Orgs:       []string{owner},
				FetchedAt:  o.now().UTC(),
			}
			for _, r := range runs {
				ex := executionFromForge(owner, repoName, r)
				if !matchesRunFilter(ex, "", "", wantRef, wantSHA, wantStatus, wantConclusion) {
					continue
				}
				out.Executions = append(out.Executions, ex)
			}
			sortExecutions(out.Executions)
			if limit > 0 && len(out.Executions) > limit {
				out.Executions = out.Executions[:limit]
			}
			return out, nil
		} else if o.s.State.dialForge != nil {
			// A test or configured forge failed explicitly; never silently fall through to empty.
			return nil, forgeUpstreamErr(err)
		}
	}

	namespaces := allowedNamespaces(org)
	if org != authz.AdminOrg && wantOrg != "" {
		if !slices.Contains(namespaces, wantOrg) {
			return nil, zip.ErrForbidden("requested org is outside the caller's scope")
		}
		namespaces = []string{wantOrg}
	}

	deadline := time.Now().Add(coldWait)
	for {
		var merged *upstream.Executions
		seen := map[string]bool{}
		orgSet := map[string]bool{}
		var sourceErr string
		for _, ns := range namespaces {
			q := wantOrg
			if org != authz.AdminOrg {
				q = ""
			}
			part, err := callAs[upstream.Executions](ctx, o.s.State.h, "/v1/ci/runs", ns, q)
			if err != nil {
				return nil, err
			}
			if merged == nil {
				merged = &upstream.Executions{
					Executions: []upstream.Execution{},
					Repos:      part.Repos,
					FetchedAt:  part.FetchedAt,
					Stale:      part.Stale,
				}
			} else {
				if part.Repos > merged.Repos {
					merged.Repos = part.Repos
				}
				if part.FetchedAt.After(merged.FetchedAt) {
					merged.FetchedAt = part.FetchedAt
				}
				merged.Stale = merged.Stale || part.Stale
			}
			if part.SourceErr != "" && sourceErr == "" {
				sourceErr = part.SourceErr
			}
			for _, oName := range part.Orgs {
				if oName != "" {
					orgSet[oName] = true
				}
			}
			for _, ex := range part.Executions {
				key := fmt.Sprintf("%s/%s#%d", ex.Org, ex.Repo, ex.ID)
				if !seen[key] {
					seen[key] = true
					if matchesRunFilter(ex, wantOrg, wantRepo, wantRef, wantSHA, wantStatus, wantConclusion) {
						merged.Executions = append(merged.Executions, ex)
					}
					if ex.Org != "" {
						orgSet[ex.Org] = true
					}
				}
			}
		}

		// Explicit upstream error propagation: NEVER return a false empty [] when
		// the upstream Forge poller failed (403/5xx/unreachable) and has no runs.
		if sourceErr != "" && (merged == nil || len(merged.Executions) == 0) {
			return nil, upstreamSourceErr(sourceErr)
		}

		if merged != nil && (!merged.FetchedAt.IsZero() || time.Now().After(deadline) || ctx.Err() != nil) {
			if sourceErr != "" {
				merged.SourceErr = sourceErr
				merged.Stale = true
			}
			if len(orgSet) > 0 {
				orgs := make([]string, 0, len(orgSet))
				for k := range orgSet {
					orgs = append(orgs, k)
				}
				sort.Strings(orgs)
				merged.Orgs = orgs
			}
			sortExecutions(merged.Executions)
			if limit > 0 && len(merged.Executions) > limit {
				merged.Executions = merged.Executions[:limit]
			}
			return merged, nil
		}
		select {
		case <-ctx.Done():
			if sourceErr != "" && (merged == nil || len(merged.Executions) == 0) {
				return nil, upstreamSourceErr(sourceErr)
			}
			return merged, nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func sortExecutions(runs []upstream.Execution) {
	sort.Slice(runs, func(i, j int) bool {
		if !runs[i].StartedAt.Equal(runs[j].StartedAt) {
			return runs[i].StartedAt.After(runs[j].StartedAt)
		}
		return runs[i].ID > runs[j].ID
	})
}

func matchesRunFilter(ex upstream.Execution, wantOrg, wantRepo, wantRef, wantSHA, wantStatus, wantConclusion string) bool {
	if wantOrg != "" && !strings.EqualFold(ex.Org, wantOrg) {
		return false
	}
	if wantRepo != "" {
		if strings.Contains(wantRepo, "/") {
			if !strings.EqualFold(ex.Org+"/"+ex.Repo, wantRepo) {
				return false
			}
		} else if !strings.EqualFold(ex.Repo, wantRepo) {
			return false
		}
	}
	if wantRef != "" && ex.Branch != wantRef && strings.TrimPrefix(ex.Branch, "refs/heads/") != strings.TrimPrefix(wantRef, "refs/heads/") {
		return false
	}
	if wantSHA != "" && !strings.HasPrefix(strings.ToLower(ex.SHA), strings.ToLower(wantSHA)) {
		return false
	}
	if wantStatus != "" && !strings.EqualFold(ex.Status, wantStatus) {
		return false
	}
	if wantConclusion != "" && !strings.EqualFold(ex.Conclusion, wantConclusion) {
		return false
	}
	return true
}

func upstreamSourceErr(detail string) error {
	low := strings.ToLower(detail)
	if strings.Contains(low, "not configured") || strings.Contains(low, "no workload identity") || strings.Contains(low, "unreachable") {
		return zip.Errorf(http.StatusServiceUnavailable, "ci upstream forge unavailable: %s", detail)
	}
	return zip.Errorf(http.StatusBadGateway, "ci upstream forge error: %s", detail)
}

// callAs asks the mounted surface its own question as org and decodes the answer.
func callAs[T any](ctx context.Context, h http.Handler, path, org, queryOrg string) (*T, error) {
	if h == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci is not configured")
	}
	req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	req.Header.Set("X-Org-Id", org)
	if queryOrg != "" {
		req.URL.RawQuery = "org=" + url.QueryEscape(queryOrg)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		if detail := unconfiguredDetail(rec.Body.Bytes()); detail != "" {
			return nil, zip.Errorf(rec.Code, "ci: %s answered %d: %s", path, rec.Code, detail)
		}
		status := http.StatusBadGateway
		if rec.Code == http.StatusServiceUnavailable {
			status = http.StatusServiceUnavailable
		}
		return nil, zip.Errorf(status, "ci: %s answered %d", path, rec.Code)
	}
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "ci: decode %s: %v", path, err)
	}
	return &out, nil
}

// viewer is the org this request is answered as: authz.AdminOrg for a
// SuperAdmin, otherwise the validated principal's own org.
func viewer(c *zip.Ctx) (string, bool) {
	if principal.Super(c) {
		return authz.AdminOrg, true
	}
	return principal.Org(c)
}

func allowedNamespaces(viewerOrg string) []string {
	if viewerOrg == authz.AdminOrg {
		return []string{authz.AdminOrg}
	}
	if owned, ok := estateNamespaces[viewerOrg]; ok {
		return owned
	}
	return []string{viewerOrg}
}

func namespaceAllowed(viewerOrg, forgeOwner string) bool {
	if viewerOrg == authz.AdminOrg {
		return true
	}
	for _, ns := range allowedNamespaces(viewerOrg) {
		if strings.EqualFold(ns, forgeOwner) {
			return true
		}
	}
	return false
}

// unconfiguredDetail reads back the sentence unconfigured wrote, and nothing else.
func unconfiguredDetail(body []byte) string {
	var out struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return ""
	}
	return out.Detail
}
