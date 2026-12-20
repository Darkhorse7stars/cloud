package git

// policy.go — Free OSS vs. Paid Private-Repo gates and storage/push abuse quotas.
//
// Free tier ($0) is for public open-source work with strict, bounded resource
// ceilings. Private repositories (creating, privatizing, pushing, or running CI
// on them) require a paid plan or funded billing account — failing closed with
// 402 Payment Required on free orgs and 503 when billing cannot be verified.
// Every org, free or paid, is also bounded on repo count, single-push size,
// per-repo size, and total org storage so a hostile push cannot exhaust memory
// or disk.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/account"
	"hanzo.ai/cloud/client"
	commercepeer "hanzo.ai/cloud/client/commerce"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	// Free-tier safe defaults (public OSS only).
	defaultFreeMaxRepos     = 5
	defaultFreeMaxPushBytes = 25 << 20  // 25 MiB per push / pack
	defaultFreeMaxRepoBytes = 100 << 20 // 100 MiB per repository
	defaultFreeMaxOrgBytes  = 500 << 20 // 500 MiB total across org repos

	// Paid-tier defaults (dynamically overridable per user/org/plan/global via
	// /v1/admin/limits in admin.hanzo.ai; zero env-var changes required).
	defaultPaidMaxRepos     = 5000
	defaultPaidMaxPushBytes = 256 << 20 // 256 MiB per push / pack
	defaultPaidMaxRepoBytes = 2 << 30   // 2 GiB per repository
	defaultPaidMaxOrgBytes  = 50 << 30  // 50 GiB total across org repos

	gitLimitCacheTTL  = 15 * time.Second
	gitLimitCacheKept = 10_000
)

var (
	// errPaidRequired refuses private-repo operations and free-tier count caps
	// to callers without an active paid plan or funded billing balance (HTTP 402).
	errPaidRequired = errors.New("git: paid plan required")
	// errBillingUnavailable refuses a gated operation when standing cannot be verified (HTTP 503).
	errBillingUnavailable = errors.New("git: billing unavailable")
	// errPushTooLarge refuses a push or pack exceeding the tier's byte ceiling (HTTP 413).
	errPushTooLarge = errors.New("git: push too large")
	// errRepoTooLarge refuses a push that would exceed the per-repo or per-org storage cap (HTTP 413).
	errRepoTooLarge = errors.New("git: storage quota exceeded")
)

type gitQuota struct {
	paid         bool
	maxRepos     int
	maxPushBytes int64
	maxRepoBytes int64
	maxOrgBytes  int64
}

func payerAccount(org, user string) account.Account {
	if strings.EqualFold(org, account.SignupOrg) && strings.TrimSpace(user) != "" {
		return account.Person(org, strings.TrimSpace(user))
	}
	return account.PayerOf("", org)
}

// paidCheck resolves whether (org, user) holds paid standing. Replaced in tests
// to deterministically verify free/paid/outage branches without a live commerce peer.
var paidCheck = func(ctx context.Context, s *cloud.Service[state], org, user string) (bool, error) {
	payer := payerAccount(org, user)
	if s == nil {
		return cloud.PaidStanding(ctx, nil, payer, "git_private")
	}
	return cloud.PaidStanding(ctx, s.Bill, payer, "git_private")
}

func actorFrom(ctx context.Context) (user string, admin bool) {
	if t, ok := ctx.Value(principalKey{}).(tenant); ok {
		return t.user, t.admin
	}
	caller := zip.CallerOf(ctx)
	return strings.TrimSpace(caller.User), cloud.Admin.Admits(cloud.AuthorityIn(ctx))
}

func isEstateStaff(ctx context.Context, org string, admin bool) bool {
	if principal.SuperFrom(ctx) {
		return true
	}
	if !admin {
		return false
	}
	_, err := forge.Owner(org)
	return err == nil
}

type cachedLimitSheet struct {
	sheet *client.LimitSheet
	at    time.Time
}

type gitLimitCache struct {
	mu sync.Mutex
	m  map[string]cachedLimitSheet
}

var liveGitLimits gitLimitCache

// askGitLimits fetches dynamic limits from Commerce (managed via /v1/admin/limits).
// Overridable in tests so unit tests can exercise dynamic overrides deterministically.
var askGitLimits = func(ctx context.Context, org, user string) (*client.LimitSheet, error) {
	return commercepeer.BillingLimits(cloud.For(ctx, org), &client.LimitsIn{User: strings.TrimSpace(user)})
}

func (c *gitLimitCache) get(ctx context.Context, org, user string) *client.LimitSheet {
	if strings.TrimSpace(org) == "" {
		return nil
	}
	key := org + "\x00" + strings.TrimSpace(user)
	now := time.Now()
	c.mu.Lock()
	entry, ok := c.m[key]
	c.mu.Unlock()
	if ok && now.Sub(entry.at) < gitLimitCacheTTL {
		return entry.sheet
	}
	sheet, err := askGitLimits(ctx, org, user)
	if err != nil || sheet == nil {
		if ok {
			return entry.sheet
		}
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]cachedLimitSheet)
	}
	if len(c.m) >= gitLimitCacheKept {
		for k, v := range c.m {
			if now.Sub(v.at) >= gitLimitCacheTTL {
				delete(c.m, k)
			}
		}
	}
	c.m[key] = cachedLimitSheet{sheet: sheet, at: now}
	return sheet
}

func (c *gitLimitCache) clear() {
	c.mu.Lock()
	c.m = nil
	c.mu.Unlock()
}

func applyDynamicLimits(q gitQuota, sheet *client.LimitSheet) gitQuota {
	if sheet == nil {
		return q
	}
	for _, v := range sheet.Values {
		if v.Source == client.LimitDefault {
			// Only override when staff set an explicit user/org/plan/global limit,
			// so registry defaults match the tier's own free vs paid defaults.
			continue
		}
		switch v.Key {
		case client.LimitGitRepos:
			if q.paid {
				q.maxRepos = int(v.Value)
			}
		case client.LimitGitReposFree:
			if !q.paid {
				q.maxRepos = int(v.Value)
			}
		case client.LimitGitPushBytes:
			if q.paid && v.Value > 0 {
				q.maxPushBytes = v.Value
			}
		case client.LimitGitRepoBytes:
			if q.paid {
				q.maxRepoBytes = v.Value
			}
		case client.LimitGitOrgBytes:
			if q.paid {
				q.maxOrgBytes = v.Value
			}
		}
	}
	return q
}

// resolveQuota resolves the caller's tier and effective repository/push quotas.
// Dynamic overrides from /v1/admin/limits (user > org > plan > global) apply on
// top of defaults via a 15s TTL cache, degrading safely to defaults if Commerce
// is temporarily unreachable.
func resolveQuota(s *cloud.Service[state], ctx context.Context, org, user string, admin bool) (gitQuota, error) {
	sheet := liveGitLimits.get(ctx, org, user)
	if isEstateStaff(ctx, org, admin) {
		return applyDynamicLimits(paidQuota(), sheet), nil
	}
	paid, err := paidCheck(ctx, s, org, user)
	if err != nil {
		return applyDynamicLimits(freeQuota(), sheet), fmt.Errorf("%w: %v", errBillingUnavailable, err)
	}
	if paid {
		return applyDynamicLimits(paidQuota(), sheet), nil
	}
	return applyDynamicLimits(freeQuota(), sheet), nil
}

func freeQuota() gitQuota {
	return gitQuota{
		paid:         false,
		maxRepos:     intEnv("CLOUD_GIT_FREE_MAX_REPOS", defaultFreeMaxRepos),
		maxPushBytes: int64Env("CLOUD_GIT_FREE_MAX_PUSH_BYTES", defaultFreeMaxPushBytes),
		maxRepoBytes: int64Env("CLOUD_GIT_FREE_MAX_REPO_BYTES", defaultFreeMaxRepoBytes),
		maxOrgBytes:  int64Env("CLOUD_GIT_FREE_MAX_ORG_BYTES", defaultFreeMaxOrgBytes),
	}
}

func paidQuota() gitQuota {
	return gitQuota{
		paid:         true,
		maxRepos:     intEnv("CLOUD_GIT_PAID_MAX_REPOS", defaultPaidMaxRepos),
		maxPushBytes: int64Env("CLOUD_GIT_PAID_MAX_PUSH_BYTES", defaultPaidMaxPushBytes),
		maxRepoBytes: int64Env("CLOUD_GIT_PAID_MAX_REPO_BYTES", defaultPaidMaxRepoBytes),
		maxOrgBytes:  int64Env("CLOUD_GIT_PAID_MAX_ORG_BYTES", defaultPaidMaxOrgBytes),
	}
}

func intEnv(key string, def int) int {
	raw := strings.TrimSpace(env.Or(key, ""))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func int64Env(key string, def int64) int64 {
	raw := strings.TrimSpace(env.Or(key, ""))
	if raw == "" {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// requirePaidPrivate enforces that private repository operations require paid
// standing. Public repositories are always permitted on the free tier.
func requirePaidPrivate(q gitQuota, qerr error, action string) error {
	if qerr != nil {
		return fmt.Errorf("%w: cannot verify plan for %s", errBillingUnavailable, action)
	}
	if !q.paid {
		return fmt.Errorf("%w: %s requires a paid plan; free tier supports public OSS repositories only", errPaidRequired, action)
	}
	return nil
}

// checkRepoCount verifies the org has not reached its repository count limit
// before creating another repository. A negative limit (-1) means unlimited.
func checkRepoCount(ctx context.Context, store *Store, org string, q gitQuota) error {
	if q.maxRepos < 0 {
		return nil
	}
	rows, err := store.ListOrg(ctx, org)
	if err != nil {
		return fmt.Errorf("count repos: %w", err)
	}
	if len(rows) >= q.maxRepos {
		if !q.paid {
			return fmt.Errorf("%w: free tier allows at most %d public repositories; upgrade for more", errPaidRequired, q.maxRepos)
		}
		return badInput("repository limit reached (max %d repositories per org)", q.maxRepos)
	}
	return nil
}

// checkPushSize verifies an inbound push/pack fits within the tier's single-push,
// per-repository, and per-org storage ceilings before objects are unpacked.
// Negative repo/org ceilings (-1) mean unlimited.
func checkPushSize(ctx context.Context, store *Store, r Repo, incomingBytes int64, q gitQuota) error {
	if q.maxPushBytes > 0 && incomingBytes > q.maxPushBytes {
		return fmt.Errorf("%w: push of %s exceeds %s limit", errPushTooLarge, formatBytes(incomingBytes), formatBytes(q.maxPushBytes))
	}
	if q.maxRepoBytes >= 0 && r.SizeBytes+incomingBytes > q.maxRepoBytes {
		return fmt.Errorf("%w: repository size would exceed %s limit (currently %s)", errRepoTooLarge, formatBytes(q.maxRepoBytes), formatBytes(r.SizeBytes))
	}
	if q.maxOrgBytes < 0 {
		return nil
	}
	rows, err := store.ListOrg(ctx, r.Org)
	if err != nil {
		return fmt.Errorf("measure org storage: %w", err)
	}
	var total int64
	for _, row := range rows {
		total += row.SizeBytes
	}
	if total+incomingBytes > q.maxOrgBytes {
		return fmt.Errorf("%w: organization git storage would exceed %s limit (currently %s)", errRepoTooLarge, formatBytes(q.maxOrgBytes), formatBytes(total))
	}
	return nil
}

// policyHTTPError maps git policy sentinels onto canonical HTTP errors.
func policyHTTPError(err error) error {
	switch {
	case errors.Is(err, errPaidRequired):
		return &zip.HTTPError{
			Status: http.StatusPaymentRequired,
			Code:   "paid_plan_required",
			Msg:    strings.TrimPrefix(err.Error(), "git: paid plan required: "),
		}
	case errors.Is(err, errBillingUnavailable):
		return zip.Errorf(http.StatusServiceUnavailable, "%s", strings.TrimPrefix(err.Error(), "git: billing unavailable: "))
	case errors.Is(err, errPushTooLarge):
		return zip.Errorf(http.StatusRequestEntityTooLarge, "%s", strings.TrimPrefix(err.Error(), "git: push too large: "))
	case errors.Is(err, errRepoTooLarge):
		return zip.Errorf(http.StatusRequestEntityTooLarge, "%s", strings.TrimPrefix(err.Error(), "git: storage quota exceeded: "))
	default:
		return nil
	}
}

func formatBytes(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
