package research

// dispatch.go — narrowly authorized managed Science dispatch through the
// Hanzo Science scheduler and Science Ledger (POST /v1/research/dispatch,
// GET /v1/research/dispatch/:id, POST /v1/research/dispatch/:id/cancel,
// POST /v1/research/dispatch/:id/resume).
//
// Confined autonomous science credentials may reach /v1/research/dispatch*
// ONLY when they hold BOTH `research` AND `workflow:gpu` (sdk/confined.go),
// while raw CI/runner/training routes (/v1/platform/runner, /v1/git/*/runs,
// /v1/train/*) remain strictly 403. Every dispatched build, test, train, or
// bench job enforces server-side budget ($0.50/task, $5.00/month), timeout
// (900s max), concurrency (1 active run), and idempotency, receives a durable
// scheduler_id, and atomically records an attributable Science Ledger receipt.

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/orm"
	ormdb "hanzo.ai/orm/db"
	"zap-proto.io/zip"
)

const (
	kindDispatch        = "research-dispatch"
	kindDispatchReceipt = "research-dispatch-receipt"

	// DispatchMaxTaskBudgetMicroUSD caps one autonomous science dispatch at $0.50.
	DispatchMaxTaskBudgetMicroUSD int64 = 500_000
	// DispatchMaxMonthlyBudgetMicroUSD caps one principal/org's monthly autonomous science spend at $5.00.
	DispatchMaxMonthlyBudgetMicroUSD int64 = 5_000_000
	// DispatchMaxTimeoutSeconds caps one autonomous science dispatch at 900 seconds.
	DispatchMaxTimeoutSeconds = 900
	// DispatchMaxConcurrentRuns caps active concurrent dispatches per principal/org at 1.
	DispatchMaxConcurrentRuns = 1
)

var validDispatchKinds = map[string]bool{
	"build": true,
	"test":  true,
	"train": true,
	"bench": true,
}

func init() {
	orm.Register[dispatchRecord](kindDispatch)
	orm.Register[dispatchReceiptRecord](kindDispatchReceipt)
}

var dispatchNow = time.Now

// DispatchRequest is the JSON wire contract for POST /v1/research/dispatch.
type DispatchRequest struct {
	// Kind classifies the managed science workload: build, test, train, or bench.
	Kind string `json:"kind"`
	// Repo names the target repository slug or clone address for this workload.
	Repo string `json:"repo"`
	// Ref names the git branch, tag, or commit SHA to execute against. Optional.
	Ref string `json:"ref,omitempty"`
	// Command is the workload command executed by the managed scheduler.
	Command string `json:"command"`
	// StudyID links this dispatch to a Hanzo Research study record. Optional.
	StudyID string `json:"study_id,omitempty"`
	// ExperimentID links this dispatch to a specific experiment stable id. Optional.
	ExperimentID string `json:"experiment_id,omitempty"`
	// BudgetMicroUSD caps this job's spending in micro-USD (1 USD = 1_000_000 micro-USD).
	// Unset defaults to 500_000 ($0.50); values above 500_000 are refused server-side.
	BudgetMicroUSD int64 `json:"budget_micro_usd,omitempty"`
	// TimeoutSeconds caps wall-clock execution time in seconds. Unset defaults to 900;
	// values above 900 are refused server-side.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// IdempotencyKey makes duplicate submissions return the original job without
	// double-charging budgets or launching a second scheduler job. Also read from the
	// Idempotency-Key HTTP header.
	IdempotencyKey string `json:"idempotency_key,omitempty" header:"Idempotency-Key"`
}

// DispatchResponse is the JSON wire contract returned by managed science dispatch endpoints.
type DispatchResponse struct {
	// ID is the durable dispatch job identifier assigned by the server.
	ID string `json:"id"`
	// SchedulerID is the durable identifier issued by the managed scheduler for this job.
	SchedulerID string `json:"scheduler_id"`
	// LedgerReceiptID is the unique identifier of the attributable Science Ledger receipt.
	LedgerReceiptID string `json:"ledger_receipt_id"`
	// LedgerReceiptSHA256 is the server-computed SHA-256 hex digest of the canonical Science Ledger receipt.
	LedgerReceiptSHA256 string `json:"ledger_receipt_sha256"`
	// Status is the job's current lifecycle state: queued, running, completed, cancelled, or failed.
	Status string `json:"status"`
	// BudgetMicroUSD is the server-enforced per-task spending cap in micro-USD.
	BudgetMicroUSD int64 `json:"budget_micro_usd"`
	// TimeoutSeconds is the server-enforced execution timeout cap in seconds.
	TimeoutSeconds int `json:"timeout_seconds"`
	// Deduplicated is true when this response returned an already-recorded dispatch rather
	// than creating or re-launching a new job.
	Deduplicated bool `json:"deduplicated"`
}

// dispatchIDIn identifies one managed science dispatch job from the path.
type dispatchIDIn struct {
	// ID is the dispatch job identifier from the URL path.
	ID string `json:"id"`
}

// dispatchResumeIn identifies a dispatch job to resume after a worker failure.
type dispatchResumeIn struct {
	// ID is the dispatch job identifier from the URL path.
	ID string `json:"id"`
	// WorkerID optionally names the successor worker taking over the job.
	WorkerID string `json:"worker_id,omitempty"`
}

type dispatchRecord struct {
	ID                  string `json:"id"`
	Org                 string `json:"org"`
	Project             string `json:"project"`
	Principal           string `json:"principal"`
	Kind                string `json:"kind"`
	Repo                string `json:"repo"`
	Ref                 string `json:"ref,omitempty"`
	Command             string `json:"command"`
	StudyID             string `json:"study_id,omitempty"`
	ExperimentID        string `json:"experiment_id,omitempty"`
	BudgetMicroUSD      int64  `json:"budget_micro_usd"`
	SpentMicroUSD       int64  `json:"spent_micro_usd"`
	HasMetered          bool   `json:"has_metered,omitempty"`
	TimeoutSeconds      int    `json:"timeout_seconds"`
	IdempotencyKey      string `json:"idempotency_key,omitempty"`
	Fingerprint         string `json:"fingerprint"`
	SchedulerID         string `json:"scheduler_id"`
	LedgerReceiptID     string `json:"ledger_receipt_id"`
	LedgerReceiptSHA256 string `json:"ledger_receipt_sha256"`
	Status              string `json:"status"`
	Month               string `json:"month"`
	WorkerID            string `json:"worker_id,omitempty"`
	Attempt             int    `json:"attempt"`
	CreatedAt           int64  `json:"created_at"`
	UpdatedAt           int64  `json:"updated_at"`
}

func (r dispatchRecord) wire(dedup bool) *DispatchResponse {
	return &DispatchResponse{
		ID:                  r.ID,
		SchedulerID:         r.SchedulerID,
		LedgerReceiptID:     r.LedgerReceiptID,
		LedgerReceiptSHA256: r.LedgerReceiptSHA256,
		Status:              r.Status,
		BudgetMicroUSD:      r.BudgetMicroUSD,
		TimeoutSeconds:      r.TimeoutSeconds,
		Deduplicated:        dedup,
	}
}

// dispatchReceiptRecord is the immutable, content-addressed Science Ledger receipt
// persisted atomically alongside every managed dispatch job.
type dispatchReceiptRecord struct {
	ReceiptID      string `json:"receipt_id"`
	DispatchID     string `json:"dispatch_id"`
	SchedulerID    string `json:"scheduler_id"`
	Org            string `json:"org"`
	Project        string `json:"project"`
	Principal      string `json:"principal"`
	Kind           string `json:"kind"`
	Repo           string `json:"repo"`
	Ref            string `json:"ref,omitempty"`
	Command        string `json:"command"`
	StudyID        string `json:"study_id,omitempty"`
	ExperimentID   string `json:"experiment_id,omitempty"`
	BudgetMicroUSD int64  `json:"budget_micro_usd"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	CreatedAt      int64  `json:"created_at"`
	SHA256         string `json:"sha256"`
}

func computeDispatchReceiptSHA(r dispatchReceiptRecord) (string, error) {
	r.SHA256 = ""
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// DispatchScheduler abstracts the managed scheduler backing /v1/research/dispatch.
type DispatchScheduler interface {
	Schedule(ctx context.Context, org string, job *dispatchRecord) (schedulerID string, err error)
	Cancel(ctx context.Context, org string, job *dispatchRecord) error
	Resume(ctx context.Context, org string, job *dispatchRecord) (schedulerID string, err error)
}

type localDispatchScheduler struct {
	mu      sync.Mutex
	cancels map[string][]func()
	pgids   map[string]int
}

func newLocalDispatchScheduler() *localDispatchScheduler {
	return &localDispatchScheduler{
		cancels: map[string][]func(){},
		pgids:   map[string]int{},
	}
}

func (s *localDispatchScheduler) Schedule(_ context.Context, _ string, job *dispatchRecord) (string, error) {
	if strings.TrimSpace(job.SchedulerID) != "" {
		return job.SchedulerID, nil
	}
	return "sched_" + randomDispatchHex(12), nil
}

func (s *localDispatchScheduler) Resume(_ context.Context, _ string, job *dispatchRecord) (string, error) {
	if strings.TrimSpace(job.SchedulerID) != "" {
		return job.SchedulerID, nil
	}
	return "sched_" + randomDispatchHex(12), nil
}

func (s *localDispatchScheduler) RegisterCancel(dispatchID string, fn func()) {
	if fn == nil || strings.TrimSpace(dispatchID) == "" {
		return
	}
	s.mu.Lock()
	s.cancels[dispatchID] = append(s.cancels[dispatchID], fn)
	s.mu.Unlock()
}

func (s *localDispatchScheduler) RegisterProcessGroup(dispatchID string, pgid int) {
	if pgid <= 0 || strings.TrimSpace(dispatchID) == "" {
		return
	}
	s.mu.Lock()
	s.pgids[dispatchID] = pgid
	s.mu.Unlock()
}

func (s *localDispatchScheduler) Cancel(_ context.Context, _ string, job *dispatchRecord) error {
	s.mu.Lock()
	hooks := append([]func(){}, s.cancels[job.ID]...)
	delete(s.cancels, job.ID)
	pgid := s.pgids[job.ID]
	delete(s.pgids, job.ID)
	s.mu.Unlock()

	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	for _, fn := range hooks {
		fn()
	}
	return nil
}

type dispatchManager struct {
	mu        sync.Mutex
	orgLocks  map[string]*sync.Mutex
	scheduler DispatchScheduler
	local     *localDispatchScheduler
}

func newDispatchManager(sched DispatchScheduler) *dispatchManager {
	local := newLocalDispatchScheduler()
	if sched == nil {
		sched = local
	}
	return &dispatchManager{
		orgLocks:  map[string]*sync.Mutex{},
		scheduler: sched,
		local:     local,
	}
}

func (m *dispatchManager) lockOrg(org string) func() {
	m.mu.Lock()
	l := m.orgLocks[org]
	if l == nil {
		l = &sync.Mutex{}
		m.orgLocks[org] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func dispatchRoutes(app cloud.Router, o ops) {
	g := app.Group("/v1/research")
	g.Post("/dispatch", o.postDispatch)
	g.Get("/dispatch/:id", o.getDispatch)
	g.Post("/dispatch/:id/cancel", o.cancelDispatch)
	g.Post("/dispatch/:id/resume", o.resumeDispatch)
}

func dispatchFingerprint(in DispatchRequest, budget int64, timeout int) string {
	b, _ := json.Marshal(struct {
		Kind           string `json:"kind"`
		Repo           string `json:"repo"`
		Ref            string `json:"ref"`
		Command        string `json:"command"`
		StudyID        string `json:"study_id"`
		ExperimentID   string `json:"experiment_id"`
		BudgetMicroUSD int64  `json:"budget_micro_usd"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}{
		Kind:           strings.ToLower(strings.TrimSpace(in.Kind)),
		Repo:           strings.TrimSpace(in.Repo),
		Ref:            strings.TrimSpace(in.Ref),
		Command:        strings.TrimSpace(in.Command),
		StudyID:        strings.TrimSpace(in.StudyID),
		ExperimentID:   strings.TrimSpace(in.ExperimentID),
		BudgetMicroUSD: budget,
		TimeoutSeconds: timeout,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func randomDispatchHex(nbytes int) string {
	b := make([]byte, nbytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (o ops) dispatchMgr() *dispatchManager {
	if o.s.State.disp == nil {
		o.s.State.disp = newDispatchManager(nil)
	}
	return o.s.State.disp
}

// DispatchScienceJob schedules a narrowly authorized build, test, train, or bench
// workload through the managed scheduler while enforcing server-side per-task
// ($0.50), monthly ($5.00), timeout (900s), concurrency (1 active run), and
// idempotency caps, and atomically records an attributable Science Ledger receipt.
func (o ops) postDispatch(ctx context.Context, in *DispatchRequest) (*DispatchResponse, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if !validDispatchKinds[kind] {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "kind must be one of build, test, train, bench")
	}
	repo := strings.TrimSpace(in.Repo)
	if repo == "" {
		return nil, zip.ErrBadRequest("repo is required")
	}
	cmd := strings.TrimSpace(in.Command)
	if cmd == "" {
		return nil, zip.ErrBadRequest("command is required")
	}
	if in.BudgetMicroUSD < 0 {
		return nil, zip.ErrBadRequest("budget_micro_usd must be non-negative")
	}
	budget := in.BudgetMicroUSD
	if budget == 0 {
		budget = DispatchMaxTaskBudgetMicroUSD
	}
	if budget > DispatchMaxTaskBudgetMicroUSD {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"budget_micro_usd %d exceeds autonomous science per-task cap of %d ($0.50)",
			budget, DispatchMaxTaskBudgetMicroUSD)
	}
	if in.TimeoutSeconds < 0 {
		return nil, zip.ErrBadRequest("timeout_seconds must be non-negative")
	}
	timeout := in.TimeoutSeconds
	if timeout == 0 {
		timeout = DispatchMaxTimeoutSeconds
	}
	if timeout > DispatchMaxTimeoutSeconds {
		return nil, zip.Errorf(http.StatusUnprocessableEntity,
			"timeout_seconds %d exceeds autonomous science timeout cap of %d seconds",
			timeout, DispatchMaxTimeoutSeconds)
	}

	actor := cmp.Or(by(ctx), org)
	proj := project(ctx)
	idemKey := strings.TrimSpace(in.IdempotencyKey)
	fp := dispatchFingerprint(*in, budget, timeout)

	mgr := o.dispatchMgr()
	unlock := mgr.lockOrg(org)
	defer unlock()

	all, err := loadAll[dispatchRecord](ctx, st, kindDispatch)
	if err != nil {
		o.s.Log.Error("research dispatch read failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "research dispatch read failed")
	}

	nowTS := dispatchNow().UTC()
	month := nowTS.Format("2006-01")
	activeCount := 0
	var monthlyUsed int64

	for _, rec := range all {
		if rec.Principal != actor {
			continue
		}
		if idemKey != "" && rec.IdempotencyKey == idemKey {
			if rec.Fingerprint != fp {
				return nil, zip.Errorf(http.StatusUnprocessableEntity, "idempotency_key reused with a different dispatch payload")
			}
			return rec.wire(true), nil
		}
		switch rec.Status {
		case "queued", "running":
			activeCount++
			if rec.Month == month {
				monthlyUsed += rec.BudgetMicroUSD
			}
		case "completed":
			if rec.Month == month {
				if rec.HasMetered {
					monthlyUsed += rec.SpentMicroUSD
				} else {
					monthlyUsed += rec.BudgetMicroUSD
				}
			}
		case "cancelled", "failed":
			if rec.Month == month {
				monthlyUsed += rec.SpentMicroUSD
			}
		}
	}

	if activeCount >= DispatchMaxConcurrentRuns {
		return nil, zip.Errorf(http.StatusTooManyRequests,
			"autonomous science concurrency limit of %d active run reached", DispatchMaxConcurrentRuns)
	}
	if monthlyUsed+budget > DispatchMaxMonthlyBudgetMicroUSD {
		return nil, zip.Errorf(http.StatusPaymentRequired,
			"autonomous science monthly spending cap of %d micro-USD ($5.00) exceeded (used=%d, requested=%d)",
			DispatchMaxMonthlyBudgetMicroUSD, monthlyUsed, budget)
	}

	rec := dispatchRecord{
		ID:              "dsp_" + randomDispatchHex(12),
		Org:             org,
		Project:         proj,
		Principal:       actor,
		Kind:            kind,
		Repo:            repo,
		Ref:             strings.TrimSpace(in.Ref),
		Command:         cmd,
		StudyID:         strings.TrimSpace(in.StudyID),
		ExperimentID:    strings.TrimSpace(in.ExperimentID),
		BudgetMicroUSD:  budget,
		TimeoutSeconds:  timeout,
		IdempotencyKey:  idemKey,
		Fingerprint:     fp,
		LedgerReceiptID: "rcpt_" + randomDispatchHex(12),
		Status:          "queued",
		Month:           month,
		Attempt:         1,
		CreatedAt:       nowTS.Unix(),
		UpdatedAt:       nowTS.Unix(),
	}

	schedID, err := mgr.scheduler.Schedule(ctx, org, &rec)
	if err != nil || strings.TrimSpace(schedID) == "" {
		o.s.Log.Error("research dispatch schedule failed", "org", org, "err", err)
		return nil, zip.Errorf(http.StatusServiceUnavailable, "managed scheduler could not admit dispatch")
	}
	rec.SchedulerID = strings.TrimSpace(schedID)

	receipt := dispatchReceiptRecord{
		ReceiptID:      rec.LedgerReceiptID,
		DispatchID:     rec.ID,
		SchedulerID:    rec.SchedulerID,
		Org:            rec.Org,
		Project:        rec.Project,
		Principal:      rec.Principal,
		Kind:           rec.Kind,
		Repo:           rec.Repo,
		Ref:            rec.Ref,
		Command:        rec.Command,
		StudyID:        rec.StudyID,
		ExperimentID:   rec.ExperimentID,
		BudgetMicroUSD: rec.BudgetMicroUSD,
		TimeoutSeconds: rec.TimeoutSeconds,
		IdempotencyKey: rec.IdempotencyKey,
		CreatedAt:      rec.CreatedAt,
	}
	sha, err := computeDispatchReceiptSHA(receipt)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "could not seal Science Ledger receipt")
	}
	receipt.SHA256 = sha
	rec.LedgerReceiptSHA256 = sha

	if err := st.putDispatchAndReceipt(ctx, rec, receipt); err != nil {
		_ = mgr.scheduler.Cancel(context.WithoutCancel(ctx), org, &rec)
		o.s.Log.Error("research dispatch persist failed", "org", org, "id", rec.ID, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "research dispatch persist failed")
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	return rec.wire(false), nil
}

// GetScienceDispatch returns the durable state, scheduler_id, and Science Ledger
// receipt for one managed science dispatch job.
func (o ops) getDispatch(ctx context.Context, in *dispatchIDIn) (*DispatchResponse, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("dispatch id is required")
	}
	rec, ok, err := st.getDispatch(ctx, id)
	if err != nil {
		o.s.Log.Error("research dispatch lookup failed", "org", org, "id", id, "err", err)
		return nil, zip.Errorf(http.StatusInternalServerError, "research dispatch lookup failed")
	}
	if !ok {
		return nil, zip.ErrNotFound("dispatch job not found")
	}
	return rec.wire(false), nil
}

// CancelScienceDispatch cancels a queued or running science dispatch job,
// terminates its child process group / cancel hook, and releases its concurrency
// slot and unspent monthly budget reservation.
func (o ops) cancelDispatch(ctx context.Context, in *dispatchIDIn) (*DispatchResponse, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("dispatch id is required")
	}

	mgr := o.dispatchMgr()
	unlock := mgr.lockOrg(org)
	defer unlock()

	rec, ok, err := st.getDispatch(ctx, id)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research dispatch lookup failed")
	}
	if !ok {
		return nil, zip.ErrNotFound("dispatch job not found")
	}
	if rec.Status == "cancelled" {
		return rec.wire(false), nil
	}
	if rec.Status == "completed" {
		return nil, zip.ErrConflict("completed dispatch job cannot be cancelled")
	}

	if err := mgr.scheduler.Cancel(ctx, org, &rec); err != nil {
		o.s.Log.Warn("research dispatch scheduler cancel failed", "org", org, "id", id, "err", err)
	}
	rec.Status = "cancelled"
	rec.UpdatedAt = dispatchNow().UTC().Unix()
	if err := st.saveDispatch(ctx, rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research dispatch cancel persist failed")
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	return rec.wire(false), nil
}

// ResumeScienceDispatch resumes an interrupted in-flight science dispatch job
// after worker failure from durable state without creating a duplicate job or
// re-running already-completed or cancelled experiments.
func (o ops) resumeDispatch(ctx context.Context, in *dispatchResumeIn) (*DispatchResponse, error) {
	st, org, err := o.orgStore(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("dispatch id is required")
	}

	mgr := o.dispatchMgr()
	unlock := mgr.lockOrg(org)
	defer unlock()

	rec, ok, err := st.getDispatch(ctx, id)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research dispatch lookup failed")
	}
	if !ok {
		return nil, zip.ErrNotFound("dispatch job not found")
	}
	if rec.Status == "completed" || rec.Status == "cancelled" {
		return rec.wire(true), nil
	}
	schedID, err := mgr.scheduler.Resume(ctx, org, &rec)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "managed scheduler could not resume dispatch")
	}
	if strings.TrimSpace(schedID) != "" {
		rec.SchedulerID = strings.TrimSpace(schedID)
	}
	rec.Status = "running"
	rec.Attempt++
	if w := strings.TrimSpace(in.WorkerID); w != "" {
		rec.WorkerID = w
	}
	rec.UpdatedAt = dispatchNow().UTC().Unix()
	if err := st.saveDispatch(ctx, rec); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "research dispatch resume persist failed")
	}
	if e := o.shipDurable(org); e != nil {
		return nil, e
	}
	return rec.wire(false), nil
}

// DispatchRecoveryReport summarizes autonomous research dispatch recovery after worker failure.
type DispatchRecoveryReport struct {
	ResumedIDs          []string
	SkippedCompletedIDs []string
}

// RecoverAutonomousDispatches scans durable dispatch records after a worker crash
// or pod restart, resuming only interrupted queued/running jobs in place and never
// duplicating already-completed or cancelled experiments.
func RecoverAutonomousDispatches(ctx context.Context, st *store, org, workerID string, sched DispatchScheduler) (DispatchRecoveryReport, error) {
	if st == nil {
		return DispatchRecoveryReport{}, fmt.Errorf("research dispatch recover: nil store")
	}
	if sched == nil {
		sched = newLocalDispatchScheduler()
	}
	all, err := loadAll[dispatchRecord](ctx, st, kindDispatch)
	if err != nil {
		return DispatchRecoveryReport{}, err
	}
	var rep DispatchRecoveryReport
	for _, rec := range all {
		switch rec.Status {
		case "completed", "cancelled":
			rep.SkippedCompletedIDs = append(rep.SkippedCompletedIDs, rec.ID)
		case "queued", "running":
			schedID, err := sched.Resume(ctx, org, &rec)
			if err != nil {
				return rep, err
			}
			if strings.TrimSpace(schedID) != "" {
				rec.SchedulerID = strings.TrimSpace(schedID)
			}
			rec.Status = "running"
			rec.Attempt++
			rec.WorkerID = strings.TrimSpace(workerID)
			rec.UpdatedAt = dispatchNow().UTC().Unix()
			if err := st.saveDispatch(ctx, rec); err != nil {
				return rep, err
			}
			rep.ResumedIDs = append(rep.ResumedIDs, rec.ID)
		}
	}
	return rep, nil
}

func (s *store) putDispatchAndReceipt(ctx context.Context, rec dispatchRecord, receipt dispatchReceiptRecord) error {
	return s.db.RunInTransaction(ctx, func(tx orm.DB) error {
		dKey := tx.NewKey(kindDispatch, rec.ID, 0, nil)
		if _, err := tx.Put(ctx, dKey, &rec); err != nil {
			return err
		}
		rKey := tx.NewKey(kindDispatchReceipt, receipt.ReceiptID, 0, nil)
		if _, err := tx.Put(ctx, rKey, &receipt); err != nil {
			return err
		}
		return nil
	})
}

func (s *store) getDispatch(ctx context.Context, id string) (dispatchRecord, bool, error) {
	var rec dispatchRecord
	k := s.db.NewKey(kindDispatch, id, 0, nil)
	if err := s.db.Get(ctx, k, &rec); err != nil {
		if errors.Is(err, ormdb.ErrNoSuchEntity) {
			return dispatchRecord{}, false, nil
		}
		return dispatchRecord{}, false, err
	}
	return rec, true, nil
}

func (s *store) getDispatchReceipt(ctx context.Context, receiptID string) (dispatchReceiptRecord, bool, error) {
	var rec dispatchReceiptRecord
	k := s.db.NewKey(kindDispatchReceipt, receiptID, 0, nil)
	if err := s.db.Get(ctx, k, &rec); err != nil {
		if errors.Is(err, ormdb.ErrNoSuchEntity) {
			return dispatchReceiptRecord{}, false, nil
		}
		return dispatchReceiptRecord{}, false, err
	}
	return rec, true, nil
}

func (s *store) saveDispatch(ctx context.Context, rec dispatchRecord) error {
	k := s.db.NewKey(kindDispatch, rec.ID, 0, nil)
	_, err := s.db.Put(ctx, k, &rec)
	return err
}

func (s *store) completeDispatch(ctx context.Context, id string, spentMicroUSD int64, hasMetered bool) (dispatchRecord, error) {
	rec, ok, err := s.getDispatch(ctx, id)
	if err != nil {
		return dispatchRecord{}, err
	}
	if !ok {
		return dispatchRecord{}, fmt.Errorf("dispatch %s not found", id)
	}
	rec.Status = "completed"
	if hasMetered {
		rec.SpentMicroUSD = spentMicroUSD
		rec.HasMetered = true
	}
	rec.UpdatedAt = dispatchNow().UTC().Unix()
	if err := s.saveDispatch(ctx, rec); err != nil {
		return dispatchRecord{}, err
	}
	return rec, nil
}
