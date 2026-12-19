package coding

// science_guard.go — server-side spending, monthly cap, timeout, and
// concurrency enforcement for autonomous science coding sessions and
// per-run budget_micro_usd limits enforced before first inference.

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

const (
	// ScienceMaxTaskBudgetMicroUSD caps any single autonomous science task at $0.50.
	ScienceMaxTaskBudgetMicroUSD int64 = 500_000
	// ScienceMaxMonthlyBudgetMicroUSD caps an org/principal's autonomous science spend at $5.00/month.
	ScienceMaxMonthlyBudgetMicroUSD int64 = 5_000_000
	// ScienceMaxTimeoutSeconds caps any autonomous science session at 900 seconds (15 minutes).
	ScienceMaxTimeoutSeconds = 900
	// ScienceMaxConcurrentRuns caps concurrent active autonomous science runs per principal/org.
	ScienceMaxConcurrentRuns = 1
)

var (
	// ErrBudgetExhausted is returned before inference when a run's budget_micro_usd is spent.
	ErrBudgetExhausted = errors.New("coding: budget_micro_usd exhausted before inference")
	// ErrScienceMonthlyCap is returned when the $5.00/month autonomous science cap is exceeded.
	ErrScienceMonthlyCap = errors.New("coding: autonomous science monthly spending cap exceeded")
	// ErrScienceConcurrency is returned when the 1-concurrent-run autonomous science cap is reached.
	ErrScienceConcurrency = errors.New("coding: autonomous science concurrency limit reached")
)

var scienceNow = time.Now

// isSciencePolicyStart reports whether a Start request falls under the
// autonomous science policy (known science repo or explicit science directives).
func isSciencePolicyStart(in client.CodingStartIn, directOwner, directName, wsOwner, name string) bool {
	if directOwner != "" && directName != "" {
		if isScienceRepo(strings.ToLower(directOwner), strings.ToLower(directName)) {
			return true
		}
	} else if wsOwner != "" && name != "" {
		if isScienceRepo(strings.ToLower(wsOwner), strings.ToLower(name)) {
			return true
		}
	} else if owner, repo := remoteOwnerRepo(in.Repo); isScienceRepo(owner, repo) {
		return true
	}
	return len(scienceScopes(RunRequest{
		Instructions:          in.Instructions,
		DeveloperInstructions: in.DeveloperInstructions,
	})) > 0
}

// scienceQuotaKey scopes monthly spending and concurrency limits per (org, principal).
type scienceQuotaKey struct {
	org, subject string
}

type scienceAccount struct {
	active map[string]*scienceReservation
	spent  map[string]int64 // keyed by "YYYY-MM" UTC month
}

// scienceReservation holds one active run's budget limit, metered spend, and
// (for autonomous science runs) its concurrency slot + monthly budget reservation.
type scienceReservation struct {
	mu          sync.Mutex
	coord       *scienceQuotaCoordinator
	key         scienceQuotaKey
	runID       string
	month       string
	science     bool
	limitMicro  int64
	timeoutSec  int
	spentMicro  int64
	hasMetered  bool
	exhausted   bool
	released    bool
}

func (r *scienceReservation) bindSession(sessionID string) {
	if r == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	r.coord.rebind(r, sessionID)
}

// checkBeforeInference fails closed before executing any model turn when the
// run's budget_micro_usd is exhausted.
func (r *scienceReservation) checkBeforeInference() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.exhausted || (r.limitMicro > 0 && r.spentMicro >= r.limitMicro) {
		return zip.Errorf(http.StatusPaymentRequired, "%v (spent=%d, limit=%d micro-USD)", ErrBudgetExhausted, r.spentMicro, r.limitMicro)
	}
	return nil
}

// recordSpend records metered micro-USD spend against the run's budget.
func (r *scienceReservation) recordSpend(microUSD int64) {
	if r == nil || microUSD <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spentMicro += microUSD
	r.hasMetered = true
	if r.limitMicro > 0 && r.spentMicro >= r.limitMicro {
		r.exhausted = true
	}
}

// recordUsage conservatively converts reported token usage into micro-USD spend
// ($3/M input, $15/M output) so multi-turn loops enforce budget_micro_usd.
func (r *scienceReservation) recordUsage(u Usage) {
	if r == nil || (u.Input <= 0 && u.Output <= 0) {
		return
	}
	uncached := max(u.Input-u.Cached, 0)
	micro := uncached*3 + u.Cached*1 + u.Output*15
	if micro <= 0 && (u.Input > 0 || u.Output > 0) {
		micro = 1
	}
	r.recordSpend(micro)
}

// release frees the concurrency slot and reconciles monthly budget accounting.
// On cancellation (cancelled == true), only actual metered spend stays charged
// and the unused reservation is immediately returned to the monthly quota.
func (r *scienceReservation) release(cancelled bool) {
	if r == nil || r.coord == nil {
		return
	}
	r.coord.release(r, cancelled)
}

type scienceQuotaCoordinator struct {
	mu         sync.Mutex
	accounts   map[scienceQuotaKey]*scienceAccount
	bySession  map[string]*scienceReservation
	seq        uint64
}

func newScienceQuotaCoordinator() *scienceQuotaCoordinator {
	return &scienceQuotaCoordinator{
		accounts:  map[scienceQuotaKey]*scienceAccount{},
		bySession: map[string]*scienceReservation{},
	}
}

var scienceQuotas = newScienceQuotaCoordinator()

func (c *scienceQuotaCoordinator) reset() {
	c.mu.Lock()
	c.accounts = map[scienceQuotaKey]*scienceAccount{}
	c.bySession = map[string]*scienceReservation{}
	c.seq = 0
	c.mu.Unlock()
}

func (c *scienceQuotaCoordinator) rebind(r *scienceReservation, sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.mu.Lock()
	old := r.runID
	if r.released {
		r.mu.Unlock()
		return
	}
	r.runID = sessionID
	r.mu.Unlock()
	if acct := c.accounts[r.key]; acct != nil && old != sessionID {
		if acct.active[old] == r {
			delete(acct.active, old)
			acct.active[sessionID] = r
		}
	}
	if old != "" && c.bySession[old] == r {
		delete(c.bySession, old)
	}
	c.bySession[sessionID] = r
}

func (c *scienceQuotaCoordinator) validateAndReserve(org, subject, sessionID string, budgetMicroUSD int64, timeoutSec int, enforceScience bool) (*scienceReservation, bool, error) {
	if budgetMicroUSD < 0 {
		return nil, false, zip.ErrBadRequest("coding: budget_micro_usd must be non-negative")
	}
	if timeoutSec < 0 {
		return nil, false, zip.ErrBadRequest("coding: timeoutSeconds must be non-negative")
	}
	effBudget := budgetMicroUSD
	effTimeout := timeoutSec
	if enforceScience {
		if effBudget == 0 {
			effBudget = ScienceMaxTaskBudgetMicroUSD
		}
		if effBudget > ScienceMaxTaskBudgetMicroUSD {
			return nil, false, zip.Errorf(http.StatusUnprocessableEntity,
				"coding: budget_micro_usd %d exceeds autonomous science per-task cap of %d ($0.50)",
				effBudget, ScienceMaxTaskBudgetMicroUSD)
		}
		if effTimeout == 0 {
			effTimeout = ScienceMaxTimeoutSeconds
		}
		if effTimeout > ScienceMaxTimeoutSeconds {
			return nil, false, zip.Errorf(http.StatusUnprocessableEntity,
				"coding: timeoutSeconds %d exceeds autonomous science cap of %d seconds",
				effTimeout, ScienceMaxTimeoutSeconds)
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if sid := strings.TrimSpace(sessionID); sid != "" {
		if existing := c.bySession[sid]; existing != nil {
			existing.mu.Lock()
			alive := !existing.released
			existing.mu.Unlock()
			if alive {
				return existing, false, nil
			}
		}
	}

	if !enforceScience {
		if effBudget == 0 {
			return nil, false, nil
		}
		resv := &scienceReservation{
			coord:      c,
			key:        scienceQuotaKey{org: strings.TrimSpace(org), subject: strings.TrimSpace(subject)},
			runID:      strings.TrimSpace(sessionID),
			limitMicro: effBudget,
			timeoutSec: effTimeout,
		}
		if resv.runID != "" {
			c.bySession[resv.runID] = resv
		}
		return resv, true, nil
	}

	key := scienceQuotaKey{org: strings.TrimSpace(org), subject: cmp.Or(strings.TrimSpace(subject), strings.TrimSpace(org))}
	acct := c.accounts[key]
	if acct == nil {
		acct = &scienceAccount{
			active: map[string]*scienceReservation{},
			spent:  map[string]int64{},
		}
		c.accounts[key] = acct
	}
	if len(acct.active) >= ScienceMaxConcurrentRuns {
		return nil, false, zip.Errorf(http.StatusTooManyRequests,
			"%v: limit is %d active run per principal/org", ErrScienceConcurrency, ScienceMaxConcurrentRuns)
	}
	month := scienceNow().UTC().Format("2006-01")
	monthlyUsed := acct.spent[month]
	for _, act := range acct.active {
		if act.month == month {
			monthlyUsed += act.limitMicro
		}
	}
	if monthlyUsed+effBudget > ScienceMaxMonthlyBudgetMicroUSD {
		return nil, false, zip.Errorf(http.StatusPaymentRequired,
			"%v: %d + %d exceeds monthly cap of %d micro-USD ($5.00)",
			ErrScienceMonthlyCap, monthlyUsed, effBudget, ScienceMaxMonthlyBudgetMicroUSD)
	}
	runID := strings.TrimSpace(sessionID)
	if runID == "" {
		c.seq++
		runID = fmt.Sprintf("pending_%d", c.seq)
	}
	resv := &scienceReservation{
		coord:      c,
		key:        key,
		runID:      runID,
		month:      month,
		science:    true,
		limitMicro: effBudget,
		timeoutSec: effTimeout,
	}
	acct.active[runID] = resv
	if strings.TrimSpace(sessionID) != "" {
		c.bySession[runID] = resv
	}
	return resv, true, nil
}

func (c *scienceQuotaCoordinator) release(r *scienceReservation, cancelled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.mu.Lock()
	if r.released {
		r.mu.Unlock()
		return
	}
	r.released = true
	runID := r.runID
	spent := r.spentMicro
	hasMetered := r.hasMetered
	limit := r.limitMicro
	month := r.month
	isScience := r.science
	r.mu.Unlock()

	if c.bySession[runID] == r {
		delete(c.bySession, runID)
	}
	if !isScience {
		return
	}
	acct := c.accounts[r.key]
	if acct == nil {
		return
	}
	if acct.active[runID] == r {
		delete(acct.active, runID)
	}
	charge := spent
	if !cancelled && !hasMetered {
		charge = limit
	}
	if charge > limit && limit > 0 {
		charge = limit
	}
	if charge > 0 {
		acct.spent[month] += charge
	}
}

func (c *scienceQuotaCoordinator) snapshot(org, subject string) (active int, monthlyUsed int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := scienceQuotaKey{org: strings.TrimSpace(org), subject: cmp.Or(strings.TrimSpace(subject), strings.TrimSpace(org))}
	acct := c.accounts[key]
	if acct == nil {
		return 0, 0
	}
	month := scienceNow().UTC().Format("2006-01")
	used := acct.spent[month]
	for _, r := range acct.active {
		if r.month == month {
			used += r.limitMicro
		}
	}
	return len(acct.active), used
}
