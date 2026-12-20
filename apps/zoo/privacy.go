package zoo

import (
	"context"
	"os"
	"regexp"
	"strings"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

// defaultPublicOrg resolves the organization whose visibility=="public"
// research records populate the public Zoo surface.
func defaultPublicOrg() string {
	if v := strings.TrimSpace(os.Getenv("ZOO_PUBLIC_ORG")); v != "" {
		return v
	}
	return "hanzo"
}

// authorizeScope enforces strict visibility isolation:
//   - Public requests (includePrivate=false) always receive public-only data.
//   - includePrivate=true requires a validated platform SuperAdmin
//     (owner == "admin") OR an authenticated caller acting in the target org.
//   - Any unauthenticated or cross-org private request fails closed with 403.
func authorizeScope(ctx context.Context, requestedOrg string, includePrivate bool) (org string, allowPrivate bool, err error) {
	reqOrg := strings.TrimSpace(requestedOrg)
	if !includePrivate {
		if reqOrg == "" {
			reqOrg = defaultPublicOrg()
		}
		return reqOrg, false, nil
	}

	isSuper := principal.SuperFrom(ctx)
	callerOrg, hasOrg := principal.OrgFrom(ctx)
	callerOrg = strings.TrimSpace(callerOrg)

	if !isSuper && (!hasOrg || callerOrg == "") {
		return "", false, zip.ErrForbidden("include_private requires an authenticated organization or SuperAdmin caller")
	}
	if !isSuper && reqOrg != "" && !strings.EqualFold(reqOrg, callerOrg) {
		return "", false, zip.ErrForbidden("cannot read private zoo data for another organization")
	}
	if reqOrg != "" {
		return reqOrg, true, nil
	}
	if hasOrg && callerOrg != "" {
		return callerOrg, true, nil
	}
	return defaultPublicOrg(), true, nil
}

// baseModelPattern matches internal base-model names that must never be leaked
// on public Zoo responses, matching apps/research/served.go.
var baseModelPattern = regexp.MustCompile(`(^|[^a-z])(qwen|kimi|glm|alibaba|moonshot|zhipu|laya)`)

func isRedactedBaseModel(s string) bool {
	return baseModelPattern.MatchString(strings.ToLower(s))
}

var (
	privateIPPattern      = regexp.MustCompile(`\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}|127\.0\.0\.\d{1,3})(?::\d{1,5})?\b`)
	internalHostPattern   = regexp.MustCompile(`\b[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*\.(?:local|svc|svc\.cluster\.local|internal|lan)(?::\d{1,5})?\b`)
	secretTokenPattern    = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|hk-[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|xox[baprs]-[A-Za-z0-9-]{10,}|Bearer\s+[A-Za-z0-9._-]{16,})\b`)
	pemBlockPattern       = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----[\s\S]*?-----END [A-Z0-9 ]+-----`)
	emailPattern          = regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`)
	privateLabNodePattern = regexp.MustCompile(`(?i)\b(?:dgx|spark-gb10|halo-node|gpu-lab-\d+|hanzo-runner-\d+)\b`)
)

// sanitizePublicText removes private LAN IPs, internal hostnames, secrets,
// PEM blocks, email addresses, and internal cluster node names from text
// returned to public callers.
func sanitizePublicText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = pemBlockPattern.ReplaceAllString(s, "[redacted]")
	s = secretTokenPattern.ReplaceAllString(s, "[redacted]")
	s = privateIPPattern.ReplaceAllString(s, "[redacted]")
	s = internalHostPattern.ReplaceAllString(s, "[redacted]")
	s = privateLabNodePattern.ReplaceAllString(s, "[redacted]")
	s = emailPattern.ReplaceAllString(s, "[redacted]")
	return s
}

// sanitizePublicCreator normalizes scientist / creator identifiers on public
// responses so external engineer names, emails, or internal usernames are never
// leaked publicly while preserving canonical public lab/commons attribution.
func sanitizePublicCreator(raw string, fallback string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return fallback
	}
	low := strings.ToLower(v)
	switch {
	case strings.Contains(low, "hanzo"):
		return "hanzo-research"
	case strings.Contains(low, "zoo"):
		return "zoo-labs"
	case strings.Contains(low, "zen"):
		return "zen-lm"
	case strings.Contains(low, "satori"):
		return "hanzo-research"
	case strings.Contains(low, "ci") || strings.Contains(low, "harness") || strings.Contains(low, "bot") || strings.Contains(low, "fleet"):
		return "hanzo-research"
	default:
		// Never leak personal/external engineer names or emails on public reads.
		return fallback
	}
}

// filterPublicResearch applies defense-in-depth visibility filtering inside
// apps/zoo even if a test or upstream returns mixed records.
func filterPublicResearch(in ResearchData) ResearchData {
	out := ResearchData{
		Org:        in.Org,
		PublicOnly: true,
	}
	pubStudyIDs := map[string]bool{}
	pubBenchIDs := map[string]bool{}
	for _, r := range in.Runs {
		if r.Visibility != "public" {
			continue
		}
		if isRedactedBaseModel(r.System) || isRedactedBaseModel(r.ID) || isRedactedBaseModel(r.Benchmark) {
			continue
		}
		r.By = sanitizePublicCreator(r.By, "hanzo-research")
		r.Notes = sanitizePublicText(r.Notes)
		out.Runs = append(out.Runs, r)
		if r.Study != "" {
			pubStudyIDs[r.Study] = true
		}
		if r.Benchmark != "" {
			pubBenchIDs[r.Benchmark] = true
		}
	}
	for _, e := range in.Experiments {
		if e.Visibility != "public" {
			continue
		}
		if isRedactedBaseModel(e.Subject) || isRedactedBaseModel(e.Task) || isRedactedBaseModel(e.ID) {
			continue
		}
		out.Experiments = append(out.Experiments, e)
	}
	for _, st := range in.Studies {
		if !pubStudyIDs[st.ID] {
			continue
		}
		st.Title = sanitizePublicText(st.Title)
		st.Question = sanitizePublicText(st.Question)
		st.Finding = sanitizePublicText(st.Finding)
		out.Studies = append(out.Studies, st)
	}
	for _, b := range in.Benchmarks {
		if !pubBenchIDs[b.ID] {
			continue
		}
		b.Notes = sanitizePublicText(b.Notes)
		out.Benchmarks = append(out.Benchmarks, b)
	}
	for _, a := range in.Artifacts {
		if a.Visibility != "public" {
			continue
		}
		out.Artifacts = append(out.Artifacts, a)
	}
	return out
}
