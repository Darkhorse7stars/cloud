package ci

// genesis.go — dependency triggers, six-state Genesis ledger, attestations, and
// image digest provenance, all built on the single durable per-org eventStore.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// The six Genesis ledger states in the order a commit progresses through them.
const (
	StateSourceMerged     = "source_merged"
	StateManualQualified  = "manual_qualification"
	StateNativeCI         = "native_ci_qualified"
	StateReleaseAuth      = "release_authorization"
	StateDeployed         = "deployed"
	StateLiveAcceptance   = "live_acceptance_verified"

	attestManual     = "manual_qualification"
	attestAuthorized = "release_authorization"
	attestDeployed   = "deployed"
	attestLive       = "live_acceptance"
)

var (
	genesisTitles = map[string]string{
		StateSourceMerged:    "Source Merged",
		StateManualQualified: "Manual Qualification",
		StateNativeCI:        "Native CI Qualified",
		StateReleaseAuth:     "Release Authorization",
		StateDeployed:        "Deployed",
		StateLiveAcceptance:  "Live Acceptance Verified",
	}
	digestRE     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	qualNameRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	errDepExists = errors.New("ci: that dependency is already declared")
)

// Dependency declares that Downstream's Qualification waits for Upstream to
// qualify a commit.
type Dependency struct {
	// ID is the unique dependency identifier.
	ID string `json:"id"`
	// Org is the owning IAM organization.
	Org string `json:"org"`
	// Upstream is the watched repository ("owner/name").
	Upstream string `json:"upstream"`
	// Downstream is the repository whose qualification starts ("owner/name").
	Downstream string `json:"downstream"`
	// Qualification is the downstream qualification name (e.g. "integration").
	Qualification string `json:"qualification"`
	// Ref optionally restricts firing to upstream runs on this branch or ref.
	Ref string `json:"ref,omitempty"`
	// CreatedBy is the caller who declared the dependency.
	CreatedBy string `json:"createdBy"`
	// CreatedAt is when the dependency was created, in unix seconds.
	CreatedAt int64 `json:"createdAt"`
}

// DependencyIn is the request body for POST /v1/ci/dependencies.
type DependencyIn struct {
	// Upstream is the repository whose completed runs are watched ("owner/name").
	Upstream string `json:"upstream"`
	// Downstream is the repository whose qualification is triggered ("owner/name").
	Downstream string `json:"downstream"`
	// Qualification names the downstream qualification to start (lowercase, <=64 chars).
	Qualification string `json:"qualification"`
	// Ref keeps only upstream runs started on this branch; empty keeps all branches.
	Ref string `json:"ref,omitempty"`
}

// DependencyQuery narrows GET /v1/ci/dependencies.
type DependencyQuery struct {
	// Upstream filters dependencies to one upstream repository ("owner/name").
	Upstream string `query:"upstream" json:"upstream,omitempty"`
}

// DependencyList is returned by GET /v1/ci/dependencies.
type DependencyList struct {
	// Data lists declared dependencies, oldest first.
	Data []Dependency `json:"data"`
}

// satisfaction is one durable firing of a dependency for an upstream commit.
type satisfaction struct {
	Dep         string
	Org         string
	Upstream    string
	Downstream  string
	Qualify     string
	Commit      string
	Key         string
	FiredAt     int64
	DeliveredAt int64
	Tries       int
	LastError   string
}

// Attestation is one durable governance statement recorded about a commit.
type Attestation struct {
	// ID is the unique attestation identifier.
	ID string `json:"id"`
	// Org is the owning IAM organization.
	Org string `json:"org"`
	// Repo is the repository ("owner/name").
	Repo string `json:"repo"`
	// Commit is the full 40-character lowercase commit SHA.
	Commit string `json:"commit"`
	// Kind is manual_qualification, release_authorization, deployed, or live_acceptance.
	Kind string `json:"kind"`
	// Subject is the image digest (sha256:...) for deployed and live_acceptance attestations.
	Subject string `json:"subject,omitempty"`
	// Service is the deployed service name for deployed attestations.
	Service string `json:"service,omitempty"`
	// Note is the human-checkable rationale recorded with the attestation.
	Note string `json:"note,omitempty"`
	// By is the authenticated principal who made the statement.
	By string `json:"by"`
	// At is when the statement was recorded, in unix seconds.
	At int64 `json:"at"`
}

// AttestIn is the request body for POST /v1/ci/attestations.
type AttestIn struct {
	// Repo is the repository ("owner/name").
	Repo string `json:"repo"`
	// Commit is the full 40-character commit SHA.
	Commit string `json:"commit"`
	// Kind is manual_qualification, release_authorization, deployed, or live_acceptance.
	Kind string `json:"kind"`
	// Digest is the image digest ("sha256:<64-hex>") required for deployed and live_acceptance.
	Digest string `json:"digest,omitempty"`
	// Service is the service name required for deployed attestations.
	Service string `json:"service,omitempty"`
	// Note is a one-sentence checkable statement of evidence.
	Note string `json:"note,omitempty"`
}

// GenesisEvidence is one verifiable fact supporting a Genesis ledger state.
type GenesisEvidence struct {
	// Kind identifies the evidence source ("forge", "run", or "attestation").
	Kind string `json:"kind"`
	// Ref names the backing record (repo, run idempotency key, or attestation ID).
	Ref string `json:"ref"`
	// By identifies who or what stated or authenticated the fact.
	By string `json:"by,omitempty"`
	// At is when the fact was recorded, in unix seconds.
	At int64 `json:"at,omitempty"`
	// Detail is the checkable summary of the evidence.
	Detail string `json:"detail,omitempty"`
}

// GenesisState is one evaluated stage in the six-state Genesis ledger.
type GenesisState struct {
	// State is the canonical machine identifier for this stage.
	State string `json:"state"`
	// Title is the human-readable title for this stage.
	Title string `json:"title"`
	// Met is true when authoritative evidence currently satisfies this stage.
	Met bool `json:"met"`
	// Evidence lists the backing records evaluated for this stage.
	Evidence []GenesisEvidence `json:"evidence"`
	// Why explains what is missing when Met is false.
	Why string `json:"why,omitempty"`
}

// LedgerQuery identifies the commit evaluated by GET /v1/ci/ledger.
type LedgerQuery struct {
	// Repo is the repository ("owner/name").
	Repo string `query:"repo" json:"repo"`
	// Commit is the full 40-character commit SHA.
	Commit string `query:"commit" json:"commit"`
}

// GenesisLedger is the read-time evaluation of a commit across all six Genesis states.
type GenesisLedger struct {
	// Repo is the repository ("owner/name").
	Repo string `json:"repo"`
	// Commit is the full 40-character lowercase commit SHA.
	Commit string `json:"commit"`
	// States are the six Genesis states in lifecycle order.
	States []GenesisState `json:"states"`
	// Reached is the furthest contiguous state met starting from source_merged.
	Reached string `json:"reached"`
	// ReadAt is when the ledger was computed, in unix seconds.
	ReadAt int64 `json:"readAt"`
}

// ProvenanceQuery identifies the image digest resolved by GET /v1/ci/provenance.
type ProvenanceQuery struct {
	// Repo is the repository the image was built from ("owner/name").
	Repo string `query:"repo" json:"repo"`
	// Digest is the immutable image digest ("sha256:<64-hex>").
	Digest string `query:"digest" json:"digest"`
}

// ImageProvenance links an immutable image digest to its source commit, CI runs,
// and deployment attestations.
type ImageProvenance struct {
	// Repo is the repository ("owner/name").
	Repo string `json:"repo"`
	// Digest is the immutable image digest ("sha256:<64-hex>").
	Digest string `json:"digest"`
	// Commit is the commit recorded by refs/tags/smoked/sha256-<hex> on the Forge.
	Commit string `json:"commit"`
	// Qualified is true when the latest attempt of every workflow on Commit succeeded.
	Qualified bool `json:"qualified"`
	// Runs are the latest run records for each workflow on Commit.
	Runs []RunEventRecord `json:"runs"`
	// Deployments are the verified deployment attestations recorded for Digest.
	Deployments []Attestation `json:"deployments"`
}

// ── eventStore extensions (single per-org durable store) ──────────────────────

func (s *eventStore) runsOnCommit(ctx context.Context, repo, sha string) ([]RunEventRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT idempotency_key, org, repo, run_id, attempt, sha, ref, workflow, conclusion, superseded_by,
		       provenance, delivery_state, matched_flows, attempts, last_error, created_at, delivered_at
		FROM ci_run_events
		WHERE lower(repo) = lower($1) AND lower(sha) = lower($2)
		ORDER BY run_id DESC, attempt DESC`, repo, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunEvents(rows)
}

func (s *eventStore) recentRunsForRepo(ctx context.Context, repo string, limit int) ([]RunEventRecord, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT idempotency_key, org, repo, run_id, attempt, sha, ref, workflow, conclusion, superseded_by,
		       provenance, delivery_state, matched_flows, attempts, last_error, created_at, delivered_at
		FROM ci_run_events
		WHERE lower(repo) = lower($1)
		ORDER BY created_at DESC, run_id DESC
		LIMIT $2`, repo, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunEvents(rows)
}

func scanRunEvents(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]RunEventRecord, error) {
	var out []RunEventRecord
	for rows.Next() {
		var r RunEventRecord
		var createdUnix, deliveredUnix int64
		if err := rows.Scan(
			&r.IdempotencyKey, &r.Org, &r.Repo, &r.RunID, &r.Attempt, &r.SHA,
			&r.Ref, &r.Workflow, &r.Conclusion, &r.SupersededBy, &r.Provenance, &r.DeliveryState,
			&r.MatchedFlows, &r.Attempts, &r.LastError, &createdUnix, &deliveredUnix,
		); err != nil {
			return nil, err
		}
		r.Event = EventNameRunCompleted
		r.CreatedAt = time.Unix(createdUnix, 0).UTC()
		if deliveredUnix > 0 {
			r.DeliveredAt = time.Unix(deliveredUnix, 0).UTC()
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *eventStore) declareDependency(ctx context.Context, d Dependency) error {
	if err := dialect.Text(d.ID, d.Org, d.Upstream, d.Downstream, d.Qualification, d.Ref, d.CreatedBy); err != nil {
		return fmt.Errorf("declare dependency: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO ci_deps (id, org, upstream, downstream, qualification, ref, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT(upstream, downstream, qualification) DO NOTHING`,
		d.ID, d.Org, d.Upstream, d.Downstream, d.Qualification, d.Ref, d.CreatedBy, d.CreatedAt,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errDepExists
	}
	return nil
}

func (s *eventStore) listDependencies(ctx context.Context, upstream string) ([]Dependency, error) {
	q := `SELECT id, org, upstream, downstream, qualification, ref, created_by, created_at FROM ci_deps`
	var args []any
	if upstream != "" {
		q += ` WHERE lower(upstream) = lower($1)`
		args = append(args, upstream)
	}
	q += ` ORDER BY created_at ASC, id ASC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dependency
	for rows.Next() {
		var d Dependency
		if err := rows.Scan(&d.ID, &d.Org, &d.Upstream, &d.Downstream, &d.Qualification, &d.Ref, &d.CreatedBy, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *eventStore) satisfyDependency(ctx context.Context, d Dependency, commit string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := "dep/" + d.ID + "/" + commit
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO ci_satisfied (dep, commit_sha, key, fired_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT(dep, commit_sha) DO NOTHING`,
		d.ID, commit, key, now.Unix(),
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *eventStore) listPendingSatisfactions(ctx context.Context, limit int) ([]satisfaction, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.dep, d.org, d.upstream, d.downstream, d.qualification, s.commit_sha,
		       s.key, s.fired_at, s.delivered_at, s.tries, s.last_error
		FROM ci_satisfied s
		JOIN ci_deps d ON d.id = s.dep
		WHERE s.delivered_at = 0
		ORDER BY s.fired_at ASC, s.key ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []satisfaction
	for rows.Next() {
		var st satisfaction
		if err := rows.Scan(
			&st.Dep, &st.Org, &st.Upstream, &st.Downstream, &st.Qualify,
			&st.Commit, &st.Key, &st.FiredAt, &st.DeliveredAt, &st.Tries, &st.LastError,
		); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *eventStore) markSatisfactionDelivered(ctx context.Context, dep, commit string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `
		UPDATE ci_satisfied SET delivered_at = $1, last_error = ''
		WHERE dep = $2 AND commit_sha = $3`,
		at.Unix(), dep, commit,
	)
	return err
}

func (s *eventStore) markSatisfactionFailed(ctx context.Context, dep, commit, cause string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(cause) > 512 {
		cause = cause[:512]
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE ci_satisfied SET tries = tries + 1, last_error = $1
		WHERE dep = $2 AND commit_sha = $3`,
		cause, dep, commit,
	)
	return err
}

func (s *eventStore) recordAttestation(ctx context.Context, a Attestation) (Attestation, bool, error) {
	if err := dialect.Text(a.ID, a.Org, a.Repo, a.Commit, a.Kind, a.Subject, a.Service, a.Note, a.By); err != nil {
		return Attestation{}, false, fmt.Errorf("attest: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO ci_attestations (id, org, repo, commit_sha, kind, subject, service, note, by_user, at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT(repo, commit_sha, kind, subject) DO NOTHING`,
		a.ID, a.Org, a.Repo, a.Commit, a.Kind, a.Subject, a.Service, a.Note, a.By, a.At,
	)
	if err != nil {
		return Attestation{}, false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return a, true, nil
	}
	prior, err := s.listAttestationsUnlocked(ctx, a.Repo, a.Commit, a.Kind)
	if err != nil || len(prior) == 0 {
		return Attestation{}, false, fmt.Errorf("read prior attestation: %v", err)
	}
	for _, p := range prior {
		if p.Subject == a.Subject {
			return p, false, nil
		}
	}
	return prior[0], false, nil
}

func (s *eventStore) listAttestations(ctx context.Context, repo, commit, kind string) ([]Attestation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listAttestationsUnlocked(ctx, repo, commit, kind)
}

func (s *eventStore) listAttestationsUnlocked(ctx context.Context, repo, commit, kind string) ([]Attestation, error) {
	q := `SELECT id, org, repo, commit_sha, kind, subject, service, note, by_user, at
	      FROM ci_attestations WHERE lower(repo) = lower($1) AND lower(commit_sha) = lower($2)`
	args := []any{repo, commit}
	if kind != "" {
		q += ` AND kind = $3`
		args = append(args, kind)
	}
	q += ` ORDER BY at ASC, id ASC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attestation
	for rows.Next() {
		var a Attestation
		if err := rows.Scan(&a.ID, &a.Org, &a.Repo, &a.Commit, &a.Kind, &a.Subject, &a.Service, &a.Note, &a.By, &a.At); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ── qualification & dependency trigger evaluation ─────────────────────────────

// qualifiedRuns evaluates completed runs for one commit. A commit is natively
// qualified when at least one completed run exists and the latest attempt
// (highest RunID, tie-broken by highest Attempt) of every workflow on every ref
// concluded with "success", as forge.Counted judges a commit: a tag and the
// branch it was cut from are judged apart, so a green one never hides a red one.
// Cancelled and skipped runs are not success. A superseded run is not read: its
// conclusion reads cancelled whatever its jobs did, and it never proves a commit
// green, so the latest run not superseded of its workflow and ref decides.
func qualifiedRuns(events []RunEventRecord) (bool, []RunEventRecord) {
	type key struct{ workflow, ref string }
	best := make(map[key]RunEventRecord, len(events))
	for _, e := range events {
		if e.SupersededBy != 0 {
			continue
		}
		k := key{strings.TrimSpace(e.Workflow), strings.TrimSpace(e.Ref)}
		if b, seen := best[k]; !seen || e.RunID > b.RunID || (e.RunID == b.RunID && e.Attempt > b.Attempt) {
			best[k] = e
		}
	}
	if len(best) == 0 {
		return false, nil
	}
	latest := make([]RunEventRecord, 0, len(best))
	for _, e := range best {
		latest = append(latest, e)
	}
	sort.Slice(latest, func(i, j int) bool {
		if latest[i].Workflow != latest[j].Workflow {
			return latest[i].Workflow < latest[j].Workflow
		}
		if latest[i].Ref != latest[j].Ref {
			return latest[i].Ref < latest[j].Ref
		}
		return latest[i].RunID > latest[j].RunID
	})
	for _, e := range latest {
		if !strings.EqualFold(e.Conclusion, "success") {
			return false, latest
		}
	}
	return true, latest
}

func (s *state) forgeClientState(ctx context.Context) (*forge.Client, error) {
	if s != nil && s.dialForge != nil {
		return s.dialForge(ctx)
	}
	var kms forge.Secrets
	if s != nil {
		kms = s.kms
	}
	if kms == nil {
		kms = cloud.KMSPeer{}
	}
	return forge.Dial(ctx, kms)
}

func (s *state) inflightCommits(ctx context.Context, repo string) (map[string]bool, error) {
	busy := map[string]bool{}
	owner, name, ok := splitRepoArg("", repo)
	if !ok {
		return busy, nil
	}
	fc, err := s.forgeClientState(ctx)
	if err != nil {
		return nil, fmt.Errorf("read runs of %s: %w", repo, err)
	}
	runs, err := fc.Machine().Runs(ctx, owner, name, forge.RunQuery{Limit: 30})
	if err != nil {
		return nil, fmt.Errorf("read runs of %s: %w", repo, err)
	}
	for _, r := range runs {
		if !strings.EqualFold(r.Status, "completed") && strings.TrimSpace(r.SHA) != "" {
			busy[strings.ToLower(strings.TrimSpace(r.SHA))] = true
		}
	}
	return busy, nil
}

// settleDependencies evaluates declared dependencies for repo (or all when repo
// is empty), durably records newly satisfied (dep, commit) pairs, and delivers
// any owed ci.dependency.satisfied events to Hanzo Auto.
func (s *state) settleDependencies(ctx context.Context, st *eventStore, repo string) int {
	if st == nil {
		return 0
	}
	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}
	deps, err := st.listDependencies(ctx, repo)
	if err == nil && len(deps) > 0 {
		busyByRepo := map[string]map[string]bool{}
		errByRepo := map[string]error{}
		for _, d := range deps {
			evs, err := st.recentRunsForRepo(ctx, d.Upstream, 200)
			if err != nil || len(evs) == 0 {
				continue
			}
			busy, checked := busyByRepo[d.Upstream]
			if !checked {
				if _, failed := errByRepo[d.Upstream]; failed {
					continue
				}
				var berr error
				busy, berr = s.inflightCommits(ctx, d.Upstream)
				if berr != nil {
					errByRepo[d.Upstream] = berr
					if s.log != nil {
						s.log.Warn("ci: dependency in-flight check deferred", "repo", d.Upstream, "err", berr)
					}
					continue
				}
				busyByRepo[d.Upstream] = busy
			}
			seen := map[string]bool{}
			for _, e := range evs {
				sha := strings.ToLower(strings.TrimSpace(e.SHA))
				if sha == "" || seen[sha] {
					continue
				}
				if d.Ref != "" && e.Ref != d.Ref {
					continue
				}
				seen[sha] = true
				if busy[sha] {
					continue // another workflow of this commit is still in flight
				}
				onCommit, err := st.runsOnCommit(ctx, d.Upstream, sha)
				if err != nil {
					continue
				}
				if ok, _ := qualifiedRuns(onCommit); !ok {
					continue
				}
				_, _ = st.satisfyDependency(ctx, d, sha, nowFn().UTC())
			}
		}
	}
	pending, err := st.listPendingSatisfactions(ctx, 50)
	if err != nil || len(pending) == 0 {
		return 0
	}
	delivered := 0
	for _, sat := range pending {
		payload, _ := json.Marshal(map[string]any{
			"event":         EventNameDependencySatisfied,
			"dependency":    sat.Dep,
			"upstream":      sat.Upstream,
			"downstream":    sat.Downstream,
			"qualification": sat.Qualify,
			"commit":        sat.Commit,
		})
		_, derr := s.deliverEventToAuto(ctx, sat.Org, EventNameDependencySatisfied, sat.Key, payload)
		if derr != nil {
			_ = st.markSatisfactionFailed(ctx, sat.Dep, sat.Commit, derr.Error())
			continue
		}
		if err := st.markSatisfactionDelivered(ctx, sat.Dep, sat.Commit, nowFn().UTC()); err == nil {
			delivered++
		}
	}
	return delivered
}

// ── helpers ───────────────────────────────────────────────────────────────────

func fullCommitSHA(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) == 40 && isHex(s)
}

func humanCaller(c *zip.Ctx) (string, error) {
	u := strings.TrimSpace(c.User())
	if u == "" {
		return "", principal.RefusedFrom(c.Context())
	}
	low := strings.ToLower(u)
	for _, p := range []string{"app:", "bot:", "agent:", "system:", "service:", "worker:", "machine:"} {
		if strings.HasPrefix(low, p) {
			return "", zip.ErrForbidden("ci: a person must state this, not a machine")
		}
	}
	return u, nil
}

func (o ops) repoStore(ctx context.Context, repo string) (iamOrg, owner, name string, st *eventStore, c *zip.Ctx, err error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return "", "", "", nil, nil, principal.RefusedFrom(ctx)
	}
	viewerOrg, ok := viewer(c)
	if !ok {
		return "", "", "", nil, nil, principal.RefusedFrom(ctx)
	}
	owner, name, ok = splitRepoArg("", repo)
	if !ok {
		return "", "", "", nil, nil, zip.ErrBadRequest("ci: repo must be in owner/name form")
	}
	if !namespaceAllowed(viewerOrg, owner) {
		return "", "", "", nil, nil, zip.ErrForbidden("repository namespace is outside the caller's org")
	}
	iamOrg = forgeOwnerToIAMOrg(owner)
	if o.s == nil || o.s.State.stores == nil {
		return "", "", "", nil, nil, zip.Errorf(http.StatusServiceUnavailable, "ci durable event store is not configured")
	}
	st, err = o.s.State.storeFor(iamOrg)
	if err != nil {
		return "", "", "", nil, nil, zip.Errorf(http.StatusServiceUnavailable, "ci durable event store unavailable: %v", err)
	}
	return iamOrg, owner, name, st, c, nil
}

func (o ops) forgeMerged(ctx context.Context, owner, name, sha string) (bool, error) {
	fc, err := o.forgeClient(ctx)
	if err != nil {
		return false, forgeUpstreamErr(err)
	}
	m := fc.Machine()
	repo, err := m.Repo(ctx, owner, name)
	if err != nil {
		return false, forgeUpstreamErr(err)
	}
	if strings.TrimSpace(repo.Branch) == "" {
		return false, zip.Errorf(http.StatusBadGateway, "forge: %s/%s names no default branch", owner, name)
	}
	if _, err := m.Resolve(ctx, owner, name, sha); err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return false, nil
		}
		return false, forgeUpstreamErr(err)
	}
	beyond, _, err := m.Compare(ctx, owner, name, repo.Branch, sha)
	if err != nil {
		return false, forgeUpstreamErr(err)
	}
	return len(beyond) == 0, nil
}

func (o ops) forgeSmoked(ctx context.Context, owner, name, digest string) (string, bool, error) {
	fc, err := o.forgeClient(ctx)
	if err != nil {
		return "", false, forgeUpstreamErr(err)
	}
	hexDigest := strings.TrimPrefix(digest, "sha256:")
	refs, err := fc.Machine().Refs(ctx, owner, name, "tags/smoked/sha256-"+hexDigest)
	if err != nil {
		return "", false, forgeUpstreamErr(err)
	}
	wantRef := "refs/tags/smoked/sha256-" + hexDigest
	for _, r := range refs {
		if r.Name == wantRef && !r.Annotated {
			return strings.ToLower(strings.TrimSpace(r.SHA)), true, nil
		}
	}
	return "", false, nil
}

// ── HTTP ops ──────────────────────────────────────────────────────────────────

// declareDependency records that Downstream's Qualification starts when Upstream
// qualifies a commit (latest attempt of every workflow succeeded, with no run in
// flight). Each qualified upstream commit raises ci.dependency.satisfied once
// with key dep/<id>/<commit>.
func (o ops) declareDependency(ctx context.Context, in *DependencyIn) (*Dependency, error) {
	if in == nil {
		return nil, zip.ErrBadRequest("ci: dependency body is required")
	}
	iamOrg, upOwner, upName, st, c, err := o.repoStore(ctx, in.Upstream)
	if err != nil {
		return nil, err
	}
	downOwner, downName, ok := splitRepoArg("", in.Downstream)
	if !ok {
		return nil, zip.ErrBadRequest("ci: downstream must be in owner/name form")
	}
	if forgeOwnerToIAMOrg(downOwner) != iamOrg {
		return nil, zip.ErrForbidden("ci: a dependency must stay inside one org")
	}
	qual := strings.TrimSpace(in.Qualification)
	if !qualNameRE.MatchString(qual) {
		return nil, zip.ErrBadRequest("ci: qualification must be a lowercase name of at most 64 characters")
	}
	upstreamRepo := upOwner + "/" + upName
	downstreamRepo := downOwner + "/" + downName
	if strings.EqualFold(upstreamRepo, downstreamRepo) {
		return nil, zip.ErrBadRequest("ci: a repository cannot wait for itself")
	}
	who := strings.TrimSpace(c.User())
	if who == "" {
		who = "validated"
	}
	d := Dependency{
		ID:            mint.ID("dep"),
		Org:           iamOrg,
		Upstream:      upstreamRepo,
		Downstream:    downstreamRepo,
		Qualification: qual,
		Ref:           strings.TrimSpace(in.Ref),
		CreatedBy:     who,
		CreatedAt:     o.now().UTC().Unix(),
	}
	if err := st.declareDependency(ctx, d); err != nil {
		if errors.Is(err, errDepExists) {
			return nil, zip.ErrConflict(err.Error())
		}
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: dependency could not be persisted: %v", err)
	}
	o.s.State.settleDependencies(ctx, st, upstreamRepo)
	return &d, nil
}

// listDependencies lists declared CI dependencies for the caller's organization,
// optionally narrowed to a single upstream repository.
func (o ops) listDependencies(ctx context.Context, in *DependencyQuery) (*DependencyList, error) {
	if in == nil {
		in = &DependencyQuery{}
	}
	upstream := strings.TrimSpace(in.Upstream)
	if upstream != "" {
		_, upOwner, upName, st, _, err := o.repoStore(ctx, upstream)
		if err != nil {
			return nil, err
		}
		ds, err := st.listDependencies(ctx, upOwner+"/"+upName)
		if err != nil {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: dependencies could not be read: %v", err)
		}
		return &DependencyList{Data: append([]Dependency{}, ds...)}, nil
	}
	c, ok := cloud.Request(ctx)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	viewerOrg, ok := viewer(c)
	if !ok {
		return nil, principal.RefusedFrom(ctx)
	}
	if o.s == nil || o.s.State.stores == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci durable event store is not configured")
	}
	out := &DependencyList{Data: []Dependency{}}
	seen := map[string]bool{}
	for _, org := range lookupOrgs(viewerOrg) {
		st, err := o.s.State.storeFor(org)
		if err != nil {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "ci event store unavailable: %v", err)
		}
		ds, err := st.listDependencies(ctx, "")
		if err != nil {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: dependencies could not be read: %v", err)
		}
		for _, d := range ds {
			if seen[d.ID] {
				continue
			}
			seen[d.ID] = true
			out.Data = append(out.Data, d)
		}
	}
	return out, nil
}

// genesisLedger evaluates where one commit stands across all six Genesis states
// (source_merged, manual_qualification, native_ci_qualified,
// release_authorization, deployed, live_acceptance_verified) from authoritative
// Forge, CI run, and attestation evidence.
func (o ops) genesisLedger(ctx context.Context, in *LedgerQuery) (*GenesisLedger, error) {
	if in == nil {
		return nil, zip.ErrBadRequest("ci: repo and commit are required")
	}
	_, owner, name, st, _, err := o.repoStore(ctx, in.Repo)
	if err != nil {
		return nil, err
	}
	if !fullCommitSHA(in.Commit) {
		return nil, zip.ErrBadRequest("ci: commit must be a full 40-character sha")
	}
	repo := owner + "/" + name
	commit := strings.ToLower(strings.TrimSpace(in.Commit))
	g := &GenesisLedger{Repo: repo, Commit: commit, ReadAt: o.now().UTC().Unix()}
	add := func(stName string, met bool, why string, ev ...GenesisEvidence) {
		v := GenesisState{
			State:    stName,
			Title:    genesisTitles[stName],
			Met:      met,
			Evidence: append([]GenesisEvidence{}, ev...),
		}
		if !met {
			v.Why = why
		}
		g.States = append(g.States, v)
	}

	// 1. Source Merged — authoritative Forge check.
	merged, err := o.forgeMerged(ctx, owner, name, commit)
	if err != nil {
		return nil, err
	}
	if merged {
		add(StateSourceMerged, true, "", GenesisEvidence{
			Kind:   "forge",
			Ref:    repo,
			Detail: "the commit is reachable from the default branch",
		})
	} else {
		add(StateSourceMerged, false, "the forge does not hold this commit on the default branch")
	}

	// 2. Manual Qualification — human attestation.
	manual, err := st.listAttestations(ctx, repo, commit, attestManual)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: ledger could not be read: %v", err)
	}
	add(StateManualQualified, len(manual) > 0, "no one has qualified this commit by hand", attestToEvidence(manual)...)

	// 3. Native CI Qualified — latest attempt of every workflow in ci_run_events.
	events, err := st.runsOnCommit(ctx, repo, commit)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: ledger could not be read: %v", err)
	}
	passed, latest := qualifiedRuns(events)
	switch {
	case passed:
		add(StateNativeCI, true, "", runsToEvidence(latest)...)
	case len(latest) == 0:
		add(StateNativeCI, false, "no completed run that a newer run did not supersede is recorded for this commit")
	default:
		add(StateNativeCI, false, "a workflow's latest attempt did not succeed: "+failingWorkflows(latest), runsToEvidence(latest)...)
	}

	// 4. Release Authorization — SuperAdmin attestation over a natively qualified commit.
	auth, err := st.listAttestations(ctx, repo, commit, attestAuthorized)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: ledger could not be read: %v", err)
	}
	switch {
	case len(auth) == 0:
		add(StateReleaseAuth, false, "the release has not been authorized")
	case !passed:
		add(StateReleaseAuth, false, "an authorization exists but the commit is no longer natively qualified", attestToEvidence(auth)...)
	default:
		add(StateReleaseAuth, true, "", attestToEvidence(auth)...)
	}

	// 5. Deployed — attestation whose digest the Forge smoked tag binds to THIS commit.
	deployed, err := st.listAttestations(ctx, repo, commit, attestDeployed)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: ledger could not be read: %v", err)
	}
	verified := map[string]bool{}
	var deployEv []GenesisEvidence
	var unproven []string
	for _, d := range deployed {
		built, found, err := o.forgeSmoked(ctx, owner, name, d.Subject)
		if err != nil {
			return nil, err
		}
		if found && strings.EqualFold(built, commit) {
			verified[d.Subject] = true
			ev := attestToEvidence([]Attestation{d})[0]
			ev.Detail = fmt.Sprintf("%s deployed as %s; the forge records that digest as built from this commit", d.Subject, d.Service)
			deployEv = append(deployEv, ev)
		} else {
			unproven = append(unproven, d.Subject)
		}
	}
	switch {
	case len(verified) > 0:
		add(StateDeployed, true, "", deployEv...)
	case len(unproven) > 0:
		add(StateDeployed, false, "the forge does not record "+strings.Join(unproven, ", ")+" as built from this commit")
	default:
		add(StateDeployed, false, "no deployment of this commit has been reported")
	}

	// 6. Live Acceptance Verified — acceptance of a digest verified in step 5.
	live, err := st.listAttestations(ctx, repo, commit, attestLive)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: ledger could not be read: %v", err)
	}
	var liveEv []GenesisEvidence
	for _, a := range live {
		if verified[a.Subject] {
			liveEv = append(liveEv, attestToEvidence([]Attestation{a})...)
		}
	}
	switch {
	case len(liveEv) > 0:
		add(StateLiveAcceptance, true, "", liveEv...)
	case len(live) > 0:
		add(StateLiveAcceptance, false, "an acceptance was reported for a digest that is not a verified deployment of this commit")
	default:
		add(StateLiveAcceptance, false, "live acceptance has not been verified")
	}

	for _, v := range g.States {
		if !v.Met {
			break
		}
		g.Reached = v.State
	}
	return g, nil
}

// attest durably records one governance attestation (manual_qualification,
// release_authorization, deployed, or live_acceptance) for a commit. Duplicate
// attestations for the same (repo, commit, kind, digest) return the original
// record unchanged.
func (o ops) attest(ctx context.Context, in *AttestIn) (*Attestation, error) {
	if in == nil {
		return nil, zip.ErrBadRequest("ci: attestation body is required")
	}
	iamOrg, owner, name, st, c, err := o.repoStore(ctx, in.Repo)
	if err != nil {
		return nil, err
	}
	if !fullCommitSHA(in.Commit) {
		return nil, zip.ErrBadRequest("ci: commit must be a full 40-character sha")
	}
	repo := owner + "/" + name
	commit := strings.ToLower(strings.TrimSpace(in.Commit))
	kind := strings.TrimSpace(in.Kind)
	digest := strings.ToLower(strings.TrimSpace(in.Digest))
	service := strings.TrimSpace(in.Service)
	by := strings.TrimSpace(c.User())
	if by == "" {
		by = "validated"
	}

	switch kind {
	case attestManual:
		if by, err = humanCaller(c); err != nil {
			return nil, err
		}
	case attestAuthorized:
		if !principal.Super(c) {
			return nil, zip.ErrForbidden("ci: only a SuperAdmin authorizes a release")
		}
		events, err := st.runsOnCommit(ctx, repo, commit)
		if err != nil {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: ledger could not be read: %v", err)
		}
		if ok, _ := qualifiedRuns(events); !ok {
			return nil, zip.ErrConflict("ci: the commit is not natively qualified; nothing to authorize")
		}
	case attestDeployed, attestLive:
		if !principal.Super(c) {
			return nil, zip.ErrForbidden("ci: only the deploying identity, as SuperAdmin, reports a deployment")
		}
		if !digestRE.MatchString(digest) {
			return nil, zip.ErrBadRequest("ci: digest must be sha256: followed by 64 hex characters")
		}
		if kind == attestDeployed {
			if !qualNameRE.MatchString(service) {
				return nil, zip.ErrBadRequest("ci: a deployment attestation must name its service")
			}
			built, found, err := o.forgeSmoked(ctx, owner, name, digest)
			if err != nil {
				return nil, err
			}
			if !found || !strings.EqualFold(built, commit) {
				return nil, zip.ErrConflict("ci: the forge does not record that digest as built from this commit")
			}
		} else {
			prior, err := st.listAttestations(ctx, repo, commit, attestDeployed)
			if err != nil {
				return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: ledger could not be read: %v", err)
			}
			found := false
			for _, p := range prior {
				if p.Subject == digest {
					found = true
					break
				}
			}
			if !found {
				return nil, zip.ErrConflict("ci: that digest has not been reported deployed for this commit")
			}
		}
	default:
		return nil, zip.ErrBadRequest("ci: kind must be manual_qualification, release_authorization, deployed, or live_acceptance")
	}

	got, _, err := st.recordAttestation(ctx, Attestation{
		ID:      mint.ID("att"),
		Org:     iamOrg,
		Repo:    repo,
		Commit:  commit,
		Kind:    kind,
		Subject: digest,
		Service: service,
		Note:    strings.TrimSpace(in.Note),
		By:      by,
		At:      o.now().UTC().Unix(),
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: attestation could not be persisted: %v", err)
	}
	return &got, nil
}

// imageProvenance resolves an immutable image digest to the source commit
// recorded by refs/tags/smoked/sha256-<hex> on the Forge, the latest CI runs
// that qualified that commit, and any verified deployments of that digest.
func (o ops) imageProvenance(ctx context.Context, in *ProvenanceQuery) (*ImageProvenance, error) {
	if in == nil {
		return nil, zip.ErrBadRequest("ci: repo and digest are required")
	}
	_, owner, name, st, _, err := o.repoStore(ctx, in.Repo)
	if err != nil {
		return nil, err
	}
	digest := strings.ToLower(strings.TrimSpace(in.Digest))
	if !digestRE.MatchString(digest) {
		return nil, zip.ErrBadRequest("ci: digest must be sha256: followed by 64 hex characters")
	}
	repo := owner + "/" + name
	commit, found, err := o.forgeSmoked(ctx, owner, name, digest)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, zip.ErrNotFound("ci: the forge records no build of that digest in this repository")
	}
	events, err := st.runsOnCommit(ctx, repo, commit)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: ledger could not be read: %v", err)
	}
	ok, latest := qualifiedRuns(events)
	deps, err := st.listAttestations(ctx, repo, commit, attestDeployed)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "ci: ledger could not be read: %v", err)
	}
	out := &ImageProvenance{
		Repo:        repo,
		Digest:      digest,
		Commit:      commit,
		Qualified:   ok,
		Runs:        append([]RunEventRecord{}, latest...),
		Deployments: []Attestation{},
	}
	for _, d := range deps {
		if d.Subject == digest {
			out.Deployments = append(out.Deployments, d)
		}
	}
	return out, nil
}

func attestToEvidence(as []Attestation) []GenesisEvidence {
	out := make([]GenesisEvidence, 0, len(as))
	for _, a := range as {
		out = append(out, GenesisEvidence{
			Kind:   "attestation",
			Ref:    a.ID,
			By:     a.By,
			At:     a.At,
			Detail: a.Note,
		})
	}
	return out
}

func runsToEvidence(es []RunEventRecord) []GenesisEvidence {
	out := make([]GenesisEvidence, 0, len(es))
	for _, e := range es {
		out = append(out, GenesisEvidence{
			Kind:   "run",
			Ref:    e.IdempotencyKey,
			By:     e.Provenance,
			At:     e.CreatedAt.Unix(),
			Detail: fmt.Sprintf("%s concluded %s", e.Workflow, e.Conclusion),
		})
	}
	return out
}

func failingWorkflows(es []RunEventRecord) string {
	var names []string
	for _, e := range es {
		if !strings.EqualFold(e.Conclusion, "success") {
			names = append(names, e.Workflow+" ("+e.Conclusion+")")
		}
	}
	return strings.Join(names, ", ")
}
