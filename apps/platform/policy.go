package platform

// policy.go — Free OSS vs. Paid Private-Repo build gates, free-tier abuse caps,
// and per-tier microVM resource/deadline bounds.
//
// Free tier ($0) is for public open-source builds only, strictly confined inside
// Kata Cloud Hypervisor microVMs (kata-clh) with tight CPU, RAM, ephemeral disk,
// build timeout, concurrency, hourly/daily rate, and app-count caps. Building
// private repositories (private GitHub repos or private Factory workspaces)
// requires paid standing (402 Payment Required on free; 503 if billing is
// unreachable). Estate staff builds retain full fleet limits.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/account"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/principal"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"zap-proto.io/zip"
)

type buildTier string

const (
	tierFree   buildTier = "free"
	tierPaid   buildTier = "paid"
	tierEstate buildTier = "estate"

	// tierLabelKey marks a build Job with its resolved billing tier so dispatch.go
	// can enforce tighter concurrency for free-tier orgs across replicas.
	tierLabelKey = "hanzo.ai/tier"

	defaultFreeBuildsPerHour      = 5
	defaultFreeBuildsPerDay       = 20
	defaultFreeMaxApps            = 3
	defaultFreeMaxConcurrentBuild = 1
	defaultFreeMaxQueuedBuilds    = 2

	defaultFreeBuildDeadlineSecs   int64 = 10 * 60 // 10 minutes
	defaultPaidBuildDeadlineSecs   int64 = 30 * 60 // 30 minutes
	defaultEstateBuildDeadlineSecs int64 = 60 * 60 // 60 minutes

	freeBuildCacheLimit  = "8Gi"
	freeBuildExportLimit = "4Gi"
)

func platformPayer(org, user string) account.Account {
	if strings.EqualFold(org, account.SignupOrg) && strings.TrimSpace(user) != "" {
		return account.Person(org, strings.TrimSpace(user))
	}
	return account.PayerOf("", org)
}

// paidCheck resolves whether (org, user) holds paid standing. Replaced in tests
// to deterministically verify free/paid/outage branches without a live commerce peer.
var paidCheck = func(ctx context.Context, s *cloud.Service[state], org, user string) (bool, error) {
	payer := platformPayer(org, user)
	if s == nil {
		return cloud.PaidStanding(ctx, nil, payer, "platform_private")
	}
	return cloud.PaidStanding(ctx, s.Bill, payer, "platform_private")
}

// resolveBuildTier classifies a build/deploy caller into estate, paid, or free.
// When billing cannot be verified it fails closed to tierFree with the error so
// paid-only operations refuse (503) and public builds take tight free bounds.
func resolveBuildTier(s *cloud.Service[state], ctx context.Context, l lane, org, user string) (buildTier, error) {
	if l == estate || principal.SuperFrom(ctx) {
		return tierEstate, nil
	}
	paid, err := paidCheck(ctx, s, org, user)
	if err != nil {
		return tierFree, err
	}
	if paid {
		return tierPaid, nil
	}
	return tierFree, nil
}

// requirePaidPrivateBuild refuses private-repository builds on free tier (402)
// and fails closed (503) when billing standing cannot be verified.
func requirePaidPrivateBuild(tier buildTier, tierErr error, what string) error {
	if tier == tierEstate || tier == tierPaid {
		return nil
	}
	if tierErr != nil {
		return zip.Errorf(http.StatusServiceUnavailable, "cannot verify plan for %s: %v", what, tierErr)
	}
	return &zip.HTTPError{
		Status: http.StatusPaymentRequired,
		Code:   "paid_plan_required",
		Msg:    what + " requires a paid plan; free tier supports public OSS repositories only",
	}
}

func platformIntEnv(key string, def int) int {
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

func platformInt64Env(key string, def int64) int64 {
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

func freeMaxConcurrentBuilds() int {
	return platformIntEnv("CLOUD_PLATFORM_FREE_MAX_CONCURRENT_BUILDS", defaultFreeMaxConcurrentBuild)
}

func freeMaxQueuedBuilds() int {
	return platformIntEnv("CLOUD_PLATFORM_FREE_MAX_QUEUED_BUILDS", defaultFreeMaxQueuedBuilds)
}

func buildDeadlineForTier(tier buildTier) int64 {
	switch tier {
	case tierFree:
		return platformInt64Env("CLOUD_PLATFORM_FREE_BUILD_DEADLINE_SECS", defaultFreeBuildDeadlineSecs)
	case tierEstate:
		return platformInt64Env("CLOUD_PLATFORM_ESTATE_BUILD_DEADLINE_SECS", defaultEstateBuildDeadlineSecs)
	default:
		return platformInt64Env("CLOUD_PLATFORM_PAID_BUILD_DEADLINE_SECS", defaultPaidBuildDeadlineSecs)
	}
}

// checkFreeBuildRate bounds hourly and daily build volume per free-tier org so
// throwaway free accounts cannot loop hundreds of builds.
func checkFreeBuildRate(s *cloud.Service[state], ctx context.Context, org string, tier buildTier) error {
	if tier != tierFree || s == nil || s.State.store == nil {
		return nil
	}
	now := time.Now().Unix()
	hourLimit := platformIntEnv("CLOUD_PLATFORM_FREE_BUILDS_PER_HOUR", defaultFreeBuildsPerHour)
	hourly, err := s.State.store.CountBuildsSince(ctx, org, now-3600)
	if err != nil {
		return zip.Errorf(http.StatusServiceUnavailable, "cannot verify free build quota: %v", err)
	}
	if hourly >= hourLimit {
		return &zip.HTTPError{
			Status: http.StatusTooManyRequests,
			Code:   "free_build_rate_limit",
			Msg:    fmt.Sprintf("free tier allows at most %d builds per hour; upgrade for higher limits", hourLimit),
		}
	}
	dayLimit := platformIntEnv("CLOUD_PLATFORM_FREE_BUILDS_PER_DAY", defaultFreeBuildsPerDay)
	daily, err := s.State.store.CountBuildsSince(ctx, org, now-86400)
	if err != nil {
		return zip.Errorf(http.StatusServiceUnavailable, "cannot verify free build quota: %v", err)
	}
	if daily >= dayLimit {
		return &zip.HTTPError{
			Status: http.StatusTooManyRequests,
			Code:   "free_build_rate_limit",
			Msg:    fmt.Sprintf("free tier allows at most %d builds per day; upgrade for higher limits", dayLimit),
		}
	}
	return nil
}

// checkFreeAppLimit caps how many applications a free-tier org may register.
func checkFreeAppLimit(s *cloud.Service[state], ctx context.Context, org string, tier buildTier) error {
	if tier != tierFree || s == nil || s.State.store == nil {
		return nil
	}
	maxApps := platformIntEnv("CLOUD_PLATFORM_FREE_MAX_APPS", defaultFreeMaxApps)
	apps, err := s.State.store.ListAllApplications(ctx, org)
	if err != nil {
		return zip.Errorf(http.StatusServiceUnavailable, "cannot verify free application limit: %v", err)
	}
	if len(apps) >= maxApps {
		return &zip.HTTPError{
			Status: http.StatusPaymentRequired,
			Code:   "paid_plan_required",
			Msg:    fmt.Sprintf("free tier allows at most %d public applications; upgrade for more", maxApps),
		}
	}
	return nil
}

// applyBuildTierBounds stamps the tier label, enforces activeDeadlineSeconds on
// every build Job, and tightens microVM CPU/memory/ephemeral-storage/emptyDir
// ceilings on free-tier builds while preserving Kata CLH isolation.
func applyBuildTierBounds(job *unstructured.Unstructured, tier buildTier) {
	if job == nil {
		return
	}
	labels := job.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[tierLabelKey] = string(tier)
	job.SetLabels(labels)
	_ = unstructured.SetNestedField(job.Object, buildDeadlineForTier(tier), "spec", "activeDeadlineSeconds")

	if tier != tierFree {
		return
	}
	pod := podSpec(job.Object)
	freeRes := map[string]any{
		"requests": map[string]any{"cpu": "500m", "memory": "1Gi", "ephemeral-storage": "2Gi"},
		"limits":   map[string]any{"cpu": "2", "memory": "4Gi", "ephemeral-storage": "8Gi"},
	}
	// Customer builds run BuildKit as initContainers[0]; estate/direct builds run
	// it in containers[0]. Tighten whichever carries the buildkit container.
	for _, field := range []string{"initContainers", "containers"} {
		cs, ok := pod[field].([]any)
		if !ok {
			continue
		}
		for _, raw := range cs {
			cm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if cm["name"] == "buildkit" {
				cm["resources"] = freeRes
			}
		}
	}
	if vols, ok := pod["volumes"].([]any); ok {
		for _, raw := range vols {
			vm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			ed, ok := vm["emptyDir"].(map[string]any)
			if !ok {
				continue
			}
			switch vm["name"] {
			case "buildkitd":
				ed["sizeLimit"] = freeBuildCacheLimit
			case "export":
				ed["sizeLimit"] = freeBuildExportLimit
			}
		}
	}
}
