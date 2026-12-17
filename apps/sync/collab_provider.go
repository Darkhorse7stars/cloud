package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// collab_provider.go registers two orthogonal sync providers on the existing
// engine (engine.go):
//
//   - "collab": 3-way bidirectional sync of Issues, Pull/Merge Requests,
//     Issue/PR & Review Discussion Thread Comments, and CI/CD Commit Statuses
//     across GitHub ⇆ Hanzo Forge ⇆ GitLab.
//   - "ci":     CI/CD Commit Statuses only (same status reconciler, zero duplication).
//
// Loop prevention relies on three layered invariants:
//   1. Durable collab_link rows in sync.db storing the last reconciled content_hash.
//   2. Embedded HTML provenance markers (<!-- hanzo-sync:origin=... -->) on mirrored
//      issue/PR/comment bodies so mirrors never echo back to their origin or duplicate
//      across a 3-way hub/triangle even on a cold DB.
//   3. Origin-tagged CI status contexts ("<context> [sync:<origin>]") so statuses
//      converge in 1 hop across all 3 forges with zero infinite loops.

const (
	kindCollab = "collab"
	kindCI     = "ci"

	provenancePrefix = "<!-- hanzo-sync:origin="
	provenanceSuffix = " -->"
	threadPrefix     = "<!-- hanzo-sync:thread="
	threadSuffix     = " -->"
	ciSummaryPrefix  = "<!-- hanzo-sync:ci-summary:"
	ciSummarySuffix  = " -->"
)

// collabFactoryMu guards collabFactoryOverride for isolated tests; nil in
// production, falling through to defaultCollabClient.
var (
	collabFactoryMu       sync.RWMutex
	collabFactoryOverride collabClientFactory
)

func setCollabClientFactory(fn collabClientFactory) {
	collabFactoryMu.Lock()
	collabFactoryOverride = fn
	collabFactoryMu.Unlock()
}

func resolveCollabClient(ctx context.Context, org string, ep Endpoint, ev Event) (collabClient, collabRepo, error) {
	collabFactoryMu.RLock()
	fn := collabFactoryOverride
	collabFactoryMu.RUnlock()
	if fn != nil {
		return fn(ctx, org, ep, ev)
	}
	return defaultCollabClient(ctx, org, ep, ev)
}

// refuse records on the sync's row why side's endpoint was refused, in the fixed
// words of [refusal], so a link the engine will not reach says why on GET
// /v1/sync rather than standing declared and idle. It returns err whole, for the
// log.
func refuse(ctx context.Context, st *store, sy Sync, side string, err error) error {
	err = fmt.Errorf("collab %s client: %w", side, err)
	if serr := st.SetRefused(ctx, sy.Org, sy.ID, side+": "+refusal(err)); serr != nil {
		return errors.Join(err, serr)
	}
	return err
}

type collabProvider struct{}

func (collabProvider) Kind() string { return kindCollab }

func (collabProvider) Reconcile(ctx context.Context, sy Sync, ev Event) (bool, error) {
	return reconcileCollab(ctx, sy, ev, false)
}

type ciProvider struct{}

func (ciProvider) Kind() string { return kindCI }

func (ciProvider) Reconcile(ctx context.Context, sy Sync, ev Event) (bool, error) {
	return reconcileCollab(ctx, sy, ev, true)
}

func isCollabKind(kind string) bool {
	return kind == kindCollab || kind == kindCI
}

// ── Provenance, attribution, and hashing ─────────────────────────────────────

type collabOrigin struct {
	Provider string
	Locator  string
	Kind     string // "issue" | "pr" | "comment"
	ID       string
}

func (o collabOrigin) Key() string {
	return o.Provider + ":" + o.Locator + ":" + o.Kind + ":" + o.ID
}

func formatProvenance(o collabOrigin) string {
	return provenancePrefix + o.Key() + provenanceSuffix
}

func parseProvenance(body string) (collabOrigin, bool) {
	idx := strings.LastIndex(body, provenancePrefix)
	if idx < 0 {
		return collabOrigin{}, false
	}
	rest := body[idx+len(provenancePrefix):]
	end := strings.Index(rest, provenanceSuffix)
	if end < 0 {
		return collabOrigin{}, false
	}
	parts := strings.SplitN(strings.TrimSpace(rest[:end]), ":", 4)
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return collabOrigin{}, false
	}
	return collabOrigin{
		Provider: canonicalCollabProvider(parts[0]),
		Locator:  parts[1],
		Kind:     parts[2],
		ID:       parts[3],
	}, true
}

func formatThreadTag(threadKey string) string {
	if strings.TrimSpace(threadKey) == "" {
		return ""
	}
	return threadPrefix + strings.TrimSpace(threadKey) + threadSuffix
}

func parseThreadTag(body string) (string, bool) {
	idx := strings.LastIndex(body, threadPrefix)
	if idx < 0 {
		return "", false
	}
	rest := body[idx+len(threadPrefix):]
	end := strings.Index(rest, threadSuffix)
	if end < 0 {
		return "", false
	}
	val := strings.TrimSpace(rest[:end])
	return val, val != ""
}

// stripSyncMarkers removes embedded hanzo-sync provenance and thread comments.
func stripSyncMarkers(body string) string {
	out := body
	for _, pair := range [][2]string{
		{provenancePrefix, provenanceSuffix},
		{threadPrefix, threadSuffix},
	} {
		for {
			i := strings.Index(out, pair[0])
			if i < 0 {
				break
			}
			j := strings.Index(out[i+len(pair[0]):], pair[1])
			if j < 0 {
				break
			}
			end := i + len(pair[0]) + j + len(pair[1])
			out = out[:i] + out[end:]
		}
	}
	return strings.TrimSpace(out)
}

func appendSyncMarkers(body string, orig collabOrigin, threadTag string) string {
	clean := strings.TrimSpace(body)
	var markers []string
	if threadTag != "" {
		markers = append(markers, formatThreadTag(threadTag))
	}
	markers = append(markers, formatProvenance(orig))
	if clean == "" {
		return strings.Join(markers, "\n")
	}
	return clean + "\n\n" + strings.Join(markers, "\n")
}

// canonicalCommentBody strips sync markers AND the generated single-line author
// attribution header (ONLY when a provenance marker is present), so the origin
// comment and every downstream mirror hash to the exact same value.
func canonicalCommentBody(body string) string {
	_, hasProv := parseProvenance(body)
	clean := stripSyncMarkers(body)
	if !hasProv {
		return clean
	}
	if first, rest, ok := strings.Cut(clean, "\n\n"); ok {
		if (strings.HasPrefix(first, "**@") || strings.HasPrefix(first, "Synced from ")) && strings.HasSuffix(strings.TrimSpace(first), ":") {
			return strings.TrimSpace(rest)
		}
	}
	return clean
}

// renderMirrorComment formats a comment for a destination forge while preserving
// the original author handle, source link, optional diff location, and provenance.
// If the source comment is already a mirror (carries provenance), its existing
// attribution header is preserved verbatim so 3-way hops never double-wrap.
func renderMirrorComment(src collabComment, srcProv string, orig collabOrigin, threadTag string) string {
	if _, alreadyMirrored := parseProvenance(src.Body); alreadyMirrored {
		// Preserve original attribution line, re-attach canonical markers cleanly.
		return appendSyncMarkers(stripSyncMarkers(src.Body), orig, threadTag)
	}
	label := collabProviderLabel(srcProv)
	var meta []string
	if src.Path != "" {
		if src.Line > 0 {
			meta = append(meta, fmt.Sprintf("`%s:%d`", src.Path, src.Line))
		} else {
			meta = append(meta, fmt.Sprintf("`%s`", src.Path))
		}
	}
	if src.URL != "" {
		meta = append(meta, fmt.Sprintf("[source](%s)", src.URL))
	}
	var header string
	if src.Author != "" {
		header = fmt.Sprintf("**@%s** on %s", src.Author, label)
	} else {
		header = fmt.Sprintf("Synced from %s", label)
	}
	if len(meta) > 0 {
		header += " (" + strings.Join(meta, ", ") + ")"
	}
	header += ":"
	content := strings.TrimSpace(src.Body)
	combined := header + "\n\n" + content
	return appendSyncMarkers(combined, orig, threadTag)
}

func sha256Fields(fields ...string) string {
	h := sha256.New()
	for i, f := range fields {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func issueHash(it collabIssue) string {
	return sha256Fields(strings.TrimSpace(it.Title), stripSyncMarkers(it.Body), normalizeIssueState(it.State))
}

func prHash(pr collabPR) string {
	return sha256Fields(strings.TrimSpace(pr.Title), stripSyncMarkers(pr.Body), normalizePRState(pr.State, false))
}

func commentHash(cm collabComment) string {
	return sha256Fields(canonicalCommentBody(cm.Body))
}

func statusHash(st collabStatus) string {
	return sha256Fields(normalizeCIState(st.State), strings.TrimSpace(st.Description), strings.TrimSpace(st.TargetURL))
}

// ── CI status context provenance tag ("<context> [sync:<origin>]") ───────────

func parseSyncStatusContext(ctxName string) (base, originProv string, tagged bool) {
	trimmed := strings.TrimSpace(ctxName)
	const marker = " [sync:"
	i := strings.LastIndex(trimmed, marker)
	if i <= 0 || !strings.HasSuffix(trimmed, "]") {
		return trimmed, "", false
	}
	prov := canonicalCollabProvider(trimmed[i+len(marker) : len(trimmed)-1])
	if !validCollabProvider(prov) {
		return trimmed, "", false
	}
	return strings.TrimSpace(trimmed[:i]), prov, true
}

func formatSyncStatusContext(base, originProv string) string {
	return strings.TrimSpace(base) + " [sync:" + canonicalCollabProvider(originProv) + "]"
}

// ── Core reconciliation orchestration ────────────────────────────────────────

type collabEndpoint struct {
	ep     Endpoint
	prov   string
	client collabClient
	repo   collabRepo
}

func collabRepoMatches(sy Sync, ev Event) bool {
	if ev.Manual {
		return true
	}
	if ev.Locator == "" && ev.Repo == "" {
		return true
	}
	if ev.Locator != "" {
		if strings.EqualFold(strings.TrimSuffix(ev.Locator, ".git"), strings.TrimSuffix(sy.Source.Locator, ".git")) ||
			strings.EqualFold(strings.TrimSuffix(ev.Locator, ".git"), strings.TrimSuffix(sy.Target.Locator, ".git")) {
			return true
		}
	}
	want := fold(ev.Repo)
	if want == "" {
		want = repoNameFromLocator(ev.Locator)
	}
	if want == "" {
		return false
	}
	return want == repoNameFromLocator(sy.Source.Locator) || want == repoNameFromLocator(sy.Target.Locator)
}

func reconcileCollab(ctx context.Context, sy Sync, ev Event, statusOnly bool) (bool, error) {
	if sy.Direction == dirOff {
		return false, nil
	}
	if !collabRepoMatches(sy, ev) {
		return false, nil
	}
	s := mounted.Load()
	if s == nil {
		return false, fmt.Errorf("sync not mounted")
	}
	st, err := storeFor(s, sy.Org)
	if err != nil {
		return false, err
	}

	cSrc, rSrc, err := resolveCollabClient(ctx, sy.Org, sy.Source, ev)
	if err != nil {
		return false, refuse(ctx, st, sy, "source", err)
	}
	cTgt, rTgt, err := resolveCollabClient(ctx, sy.Org, sy.Target, ev)
	if err != nil {
		return false, refuse(ctx, st, sy, "target", err)
	}
	if sy.Refused != "" {
		if err := st.SetRefused(ctx, sy.Org, sy.ID, ""); err != nil {
			return false, err
		}
	}

	epSrc := collabEndpoint{ep: sy.Source, prov: canonicalCollabProvider(sy.Source.Provider), client: cSrc, repo: rSrc}
	epTgt := collabEndpoint{ep: sy.Target, prov: canonicalCollabProvider(sy.Target.Provider), client: cTgt, repo: rTgt}

	type dirPass struct {
		from collabEndpoint
		to   collabEndpoint
	}
	var passes []dirPass
	evProv := canonicalCollabProvider(ev.Provider)
	// Run the event's originating side first so edits from either side win cleanly.
	if evProv == epTgt.prov && dirPushes(sy.Direction) {
		passes = append(passes, dirPass{from: epTgt, to: epSrc})
		if dirPulls(sy.Direction) {
			passes = append(passes, dirPass{from: epSrc, to: epTgt})
		}
	} else {
		if dirPulls(sy.Direction) {
			passes = append(passes, dirPass{from: epSrc, to: epTgt})
		}
		if dirPushes(sy.Direction) {
			passes = append(passes, dirPass{from: epTgt, to: epSrc})
		}
	}

	now := time.Now().Unix()
	changed := false
	shaSet := map[string]bool{}
	if strings.TrimSpace(ev.After) != "" {
		shaSet[strings.TrimSpace(ev.After)] = true
	}

	if !statusOnly {
		for _, p := range passes {
			ch, err := syncIssuesDirection(ctx, st, sy.ID, p.from, p.to, now)
			if err != nil {
				return changed, err
			}
			changed = changed || ch

			ch, shas, err := syncPRsDirection(ctx, st, sy.ID, p.from, p.to, now)
			if err != nil {
				return changed, err
			}
			changed = changed || ch
			for _, sha := range shas {
				if sha != "" {
					shaSet[sha] = true
				}
			}
		}

		// Sync comments on all linked issues and PRs.
		for _, p := range passes {
			ch, err := syncCommentsForKind(ctx, st, sy.ID, "issue", p.from, p.to, now)
			if err != nil {
				return changed, err
			}
			changed = changed || ch

			ch, err = syncCommentsForKind(ctx, st, sy.ID, "pr", p.from, p.to, now)
			if err != nil {
				return changed, err
			}
			changed = changed || ch
		}
	} else if len(shaSet) == 0 {
		// Status-only poll/manual run without an explicit SHA: discover active PR head SHAs.
		for _, ep := range []collabEndpoint{epSrc, epTgt} {
			if prs, err := ep.client.ListPRs(ctx, ep.repo); err == nil {
				for _, pr := range prs {
					if pr.HeadSHA != "" {
						shaSet[pr.HeadSHA] = true
					}
				}
			}
		}
	}

	if len(shaSet) > 0 {
		shas := make([]string, 0, len(shaSet))
		for sha := range shaSet {
			shas = append(shas, sha)
		}
		sort.Strings(shas)
		for _, p := range passes {
			ch, err := syncStatusesDirection(ctx, st, sy.ID, p.from, p.to, shas, now)
			if err != nil {
				return changed, err
			}
			changed = changed || ch
		}
		ch, err := syncPRCISummaries(ctx, st, sy.ID, epSrc, epTgt, now)
		if err != nil {
			return changed, err
		}
		changed = changed || ch
	}

	return changed, nil
}

// ── Issues sync ──────────────────────────────────────────────────────────────

func syncIssuesDirection(ctx context.Context, st *store, syncID string, src, dst collabEndpoint, now int64) (bool, error) {
	srcIssues, err := src.client.ListIssues(ctx, src.repo)
	if err != nil {
		return false, fmt.Errorf("list %s issues: %w", src.prov, err)
	}
	dstIssues, err := dst.client.ListIssues(ctx, dst.repo)
	if err != nil {
		return false, fmt.Errorf("list %s issues: %w", dst.prov, err)
	}
	dstByID := make(map[string]collabIssue, len(dstIssues))
	dstByOrigin := make(map[string]collabIssue, len(dstIssues))
	for _, it := range dstIssues {
		dstByID[it.ID] = it
		if orig, ok := parseProvenance(it.Body); ok {
			dstByOrigin[orig.Key()] = it
		}
	}

	changed := false
	for _, it := range srcIssues {
		h := issueHash(it)
		orig, hasProv := parseProvenance(it.Body)
		if !hasProv {
			orig = collabOrigin{Provider: src.prov, Locator: src.repo.Slug(), Kind: "issue", ID: it.ID}
		}

		link, found, err := st.GetCollabLink(ctx, syncID, "issue", src.prov, it.ID, dst.prov)
		if err != nil {
			return changed, err
		}
		if found {
			if link.ContentHash == h {
				continue // unchanged — zero-write no-op
			}
			// Content changed on src: update dst in place.
			body := stripSyncMarkers(it.Body)
			if !(orig.Provider == dst.prov && orig.Locator == dst.repo.Slug()) {
				body = appendSyncMarkers(body, orig, "")
			}
			upd := collabIssue{Title: it.Title, Body: body, State: it.State, Labels: it.Labels}
			if _, err := dst.client.UpdateIssue(ctx, dst.repo, link.DstID, upd); err != nil {
				return changed, fmt.Errorf("update %s issue %s: %w", dst.prov, link.DstID, err)
			}
			if err := upsertBiLink(ctx, st, syncID, "issue", src.prov, it.ID, dst.prov, link.DstID, h, now); err != nil {
				return changed, err
			}
			changed = true
			continue
		}

		// No collab_link yet: guard against echoing back to the item's own origin.
		if hasProv && orig.Provider == dst.prov && orig.Locator == dst.repo.Slug() {
			if existing, ok := dstByID[orig.ID]; ok {
				if err := upsertBiLink(ctx, st, syncID, "issue", src.prov, it.ID, dst.prov, existing.ID, issueHash(existing), now); err != nil {
					return changed, err
				}
			}
			continue
		}

		// Guard against duplicates arriving via another path in a 3-way mesh.
		if existing, ok := dstByOrigin[orig.Key()]; ok {
			if err := upsertBiLink(ctx, st, syncID, "issue", src.prov, it.ID, dst.prov, existing.ID, issueHash(existing), now); err != nil {
				return changed, err
			}
			continue
		}

		// Create new mirrored issue on dst with canonical provenance marker.
		mirror := collabIssue{
			Title:  it.Title,
			Body:   appendSyncMarkers(stripSyncMarkers(it.Body), orig, ""),
			State:  it.State,
			Labels: it.Labels,
		}
		created, err := dst.client.CreateIssue(ctx, dst.repo, mirror)
		if err != nil {
			return changed, fmt.Errorf("create %s issue: %w", dst.prov, err)
		}
		if err := upsertBiLink(ctx, st, syncID, "issue", src.prov, it.ID, dst.prov, created.ID, h, now); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// ── Pull / Merge Requests sync ───────────────────────────────────────────────

func syncPRsDirection(ctx context.Context, st *store, syncID string, src, dst collabEndpoint, now int64) (bool, []string, error) {
	srcPRs, err := src.client.ListPRs(ctx, src.repo)
	if err != nil {
		return false, nil, fmt.Errorf("list %s PRs: %w", src.prov, err)
	}
	dstPRs, err := dst.client.ListPRs(ctx, dst.repo)
	if err != nil {
		return false, nil, fmt.Errorf("list %s PRs: %w", dst.prov, err)
	}
	dstByID := make(map[string]collabPR, len(dstPRs))
	dstByOrigin := make(map[string]collabPR, len(dstPRs))
	var shas []string
	for _, pr := range dstPRs {
		dstByID[pr.ID] = pr
		if pr.HeadSHA != "" {
			shas = append(shas, pr.HeadSHA)
		}
		if orig, ok := parseProvenance(pr.Body); ok {
			dstByOrigin[orig.Key()] = pr
		}
	}

	changed := false
	for _, pr := range srcPRs {
		if pr.HeadSHA != "" {
			shas = append(shas, pr.HeadSHA)
		}
		h := prHash(pr)
		orig, hasProv := parseProvenance(pr.Body)
		if !hasProv {
			orig = collabOrigin{Provider: src.prov, Locator: src.repo.Slug(), Kind: "pr", ID: pr.ID}
		}

		link, found, err := st.GetCollabLink(ctx, syncID, "pr", src.prov, pr.ID, dst.prov)
		if err != nil {
			return changed, shas, err
		}
		if found {
			if link.ContentHash == h {
				continue
			}
			body := stripSyncMarkers(pr.Body)
			if !(orig.Provider == dst.prov && orig.Locator == dst.repo.Slug()) {
				body = appendSyncMarkers(body, orig, "")
			}
			upd := collabPR{
				Title:      pr.Title,
				Body:       body,
				State:      pr.State,
				HeadBranch: pr.HeadBranch,
				BaseBranch: pr.BaseBranch,
			}
			if _, err := dst.client.UpdatePR(ctx, dst.repo, link.DstID, upd); err != nil {
				return changed, shas, fmt.Errorf("update %s PR %s: %w", dst.prov, link.DstID, err)
			}
			if err := upsertBiLink(ctx, st, syncID, "pr", src.prov, pr.ID, dst.prov, link.DstID, h, now); err != nil {
				return changed, shas, err
			}
			changed = true
			continue
		}

		if hasProv && orig.Provider == dst.prov && orig.Locator == dst.repo.Slug() {
			if existing, ok := dstByID[orig.ID]; ok {
				if err := upsertBiLink(ctx, st, syncID, "pr", src.prov, pr.ID, dst.prov, existing.ID, prHash(existing), now); err != nil {
					return changed, shas, err
				}
			}
			continue
		}

		if existing, ok := dstByOrigin[orig.Key()]; ok {
			if err := upsertBiLink(ctx, st, syncID, "pr", src.prov, pr.ID, dst.prov, existing.ID, prHash(existing), now); err != nil {
				return changed, shas, err
			}
			continue
		}

		mirror := collabPR{
			Title:      pr.Title,
			Body:       appendSyncMarkers(stripSyncMarkers(pr.Body), orig, ""),
			State:      pr.State,
			HeadBranch: pr.HeadBranch,
			BaseBranch: pr.BaseBranch,
			HeadSHA:    pr.HeadSHA,
		}
		created, err := dst.client.CreatePR(ctx, dst.repo, mirror)
		if err != nil {
			return changed, shas, fmt.Errorf("create %s PR: %w", dst.prov, err)
		}
		if err := upsertBiLink(ctx, st, syncID, "pr", src.prov, pr.ID, dst.prov, created.ID, h, now); err != nil {
			return changed, shas, err
		}
		changed = true
	}
	return changed, shas, nil
}

// ── Comments & PR Review Discussion Threads sync ─────────────────────────────

func syncCommentsForKind(ctx context.Context, st *store, syncID, parentKind string, src, dst collabEndpoint, now int64) (bool, error) {
	parentLinks, err := st.ListCollabLinks(ctx, syncID, parentKind, src.prov, dst.prov)
	if err != nil {
		return false, err
	}
	changed := false
	for _, pl := range parentLinks {
		ch, err := syncParentComments(ctx, st, syncID, parentKind, pl.SrcID, pl.DstID, src, dst, now)
		if err != nil {
			return changed, err
		}
		changed = changed || ch
	}
	return changed, nil
}

func syncParentComments(ctx context.Context, st *store, syncID, parentKind, srcParentID, dstParentID string, src, dst collabEndpoint, now int64) (bool, error) {
	srcComments, err := src.client.ListComments(ctx, src.repo, parentKind, srcParentID)
	if err != nil {
		return false, fmt.Errorf("list %s %s %s comments: %w", src.prov, parentKind, srcParentID, err)
	}
	dstComments, err := dst.client.ListComments(ctx, dst.repo, parentKind, dstParentID)
	if err != nil {
		return false, fmt.Errorf("list %s %s %s comments: %w", dst.prov, parentKind, dstParentID, err)
	}
	dstByID := make(map[string]collabComment, len(dstComments))
	dstByOrigin := make(map[string]collabComment, len(dstComments))
	for _, cm := range dstComments {
		dstByID[cm.ID] = cm
		if orig, ok := parseProvenance(cm.Body); ok {
			dstByOrigin[orig.Key()] = cm
		}
	}

	changed := false
	for _, cm := range srcComments {
		if isCISummaryComment(cm.Body) {
			continue // CI summary comments are rendered per-forge by syncPRCISummaries
		}
		h := commentHash(cm)
		orig, hasProv := parseProvenance(cm.Body)
		if !hasProv {
			orig = collabOrigin{Provider: src.prov, Locator: src.repo.Slug(), Kind: "comment", ID: cm.ID}
		}

		// Determine logical thread key for PR review discussions so replies map
		// cleanly across GitHub review threads ⇆ Forge ⇆ GitLab MR discussions.
		srcThreadKey := ""
		if taggedThread, ok := parseThreadTag(cm.Body); ok {
			srcThreadKey = taggedThread
		} else if cm.ThreadID != "" {
			srcThreadKey = src.prov + ":" + cm.ThreadID
		}

		srcKey := parentKind + ":" + srcParentID + ":" + cm.ID
		link, found, err := st.GetCollabLink(ctx, syncID, "comment", src.prov, srcKey, dst.prov)
		if err != nil {
			return changed, err
		}
		if found {
			if link.ContentHash == h {
				continue
			}
			// Comment edited on src: update linked dst comment in place.
			var body string
			if orig.Provider == dst.prov && orig.Locator == dst.repo.Slug() {
				body = canonicalCommentBody(cm.Body)
			} else {
				body = renderMirrorComment(cm, src.prov, orig, srcThreadKey)
			}
			if err := dst.client.UpdateComment(ctx, dst.repo, parentKind, dstParentID, link.DstID, body); err != nil {
				return changed, fmt.Errorf("update %s comment %s: %w", dst.prov, link.DstID, err)
			}
			dstKey := parentKind + ":" + dstParentID + ":" + link.DstID
			if err := upsertBiCommentLink(ctx, st, syncID, src.prov, srcKey, dst.prov, link.DstID, dstKey, cm.ID, h, now); err != nil {
				return changed, err
			}
			changed = true
			continue
		}

		if hasProv && orig.Provider == dst.prov && orig.Locator == dst.repo.Slug() {
			if existing, ok := dstByID[orig.ID]; ok {
				dstKey := parentKind + ":" + dstParentID + ":" + existing.ID
				if err := upsertBiCommentLink(ctx, st, syncID, src.prov, srcKey, dst.prov, existing.ID, dstKey, cm.ID, commentHash(existing), now); err != nil {
					return changed, err
				}
			}
			continue
		}

		if existing, ok := dstByOrigin[orig.Key()]; ok {
			dstKey := parentKind + ":" + dstParentID + ":" + existing.ID
			if err := upsertBiCommentLink(ctx, st, syncID, src.prov, srcKey, dst.prov, existing.ID, dstKey, cm.ID, commentHash(existing), now); err != nil {
				return changed, err
			}
			continue
		}

		// Resolve destination thread/discussion ID if this comment belongs to a thread.
		dstThreadID := ""
		threadTag := srcThreadKey
		if parentKind == "pr" && srcThreadKey != "" {
			if tl, ok, err := st.GetCollabLink(ctx, syncID, "thread", src.prov, srcParentID+":"+srcThreadKey, dst.prov); err == nil && ok {
				dstThreadID = tl.DstID
				if dst.prov == provForge && dstThreadID != "" {
					// Preserve the hub's canonical thread key so downstream hops resolve
					// replies straight into the peer forge's native discussion/review thread.
					threadTag = dstThreadID
				}
			}
		}

		req := collabComment{
			ParentKind: parentKind,
			ParentID:   dstParentID,
			ThreadID:   dstThreadID,
			Path:       cm.Path,
			Line:       cm.Line,
			CommitID:   cm.CommitID,
			Body:       renderMirrorComment(cm, src.prov, orig, threadTag),
		}
		created, err := dst.client.CreateComment(ctx, dst.repo, req)
		if err != nil {
			return changed, fmt.Errorf("create %s comment on %s %s: %w", dst.prov, parentKind, dstParentID, err)
		}
		dstKey := parentKind + ":" + dstParentID + ":" + created.ID
		if err := upsertBiCommentLink(ctx, st, syncID, src.prov, srcKey, dst.prov, created.ID, dstKey, cm.ID, h, now); err != nil {
			return changed, err
		}

		// Persist bidirectional thread mapping so replies on dst land in src's thread.
		if parentKind == "pr" && srcThreadKey != "" {
			if created.ThreadID != "" {
				dstThreadKey := dst.prov + ":" + created.ThreadID
				// Forward: src thread -> dst native thread ID (used by dst.CreateComment).
				_ = st.UpsertCollabLink(ctx, CollabLink{
					SyncID: syncID, Kind: "thread",
					SrcProvider: src.prov, SrcID: srcParentID + ":" + srcThreadKey,
					DstProvider: dst.prov, DstID: created.ThreadID,
					UpdatedAt: now,
				})
				// Reverse: dst native thread -> src native thread ID (or canonical tag if src is forge hub).
				srcReplyTarget := cm.ThreadID
				if srcReplyTarget == "" {
					srcReplyTarget = srcThreadKey
				}
				_ = st.UpsertCollabLink(ctx, CollabLink{
					SyncID: syncID, Kind: "thread",
					SrcProvider: dst.prov, SrcID: dstParentID + ":" + dstThreadKey,
					DstProvider: src.prov, DstID: srcReplyTarget,
					UpdatedAt: now,
				})
				// Also index dst by canonical srcThreadKey so hub relays match either key.
				_ = st.UpsertCollabLink(ctx, CollabLink{
					SyncID: syncID, Kind: "thread",
					SrcProvider: dst.prov, SrcID: dstParentID + ":" + srcThreadKey,
					DstProvider: src.prov, DstID: srcReplyTarget,
					UpdatedAt: now,
				})
			} else if dst.prov == provForge {
				// Forge hub carries the canonical thread tag in comment body; bind reverse
				// lookup so replies forwarded from Forge back to src hit src's native thread.
				srcReplyTarget := cm.ThreadID
				if srcReplyTarget == "" {
					srcReplyTarget = srcThreadKey
				}
				_ = st.UpsertCollabLink(ctx, CollabLink{
					SyncID: syncID, Kind: "thread",
					SrcProvider: dst.prov, SrcID: dstParentID + ":" + srcThreadKey,
					DstProvider: src.prov, DstID: srcReplyTarget,
					UpdatedAt: now,
				})
			}
		}
		changed = true
	}
	return changed, nil
}

// ── CI/CD Commit Statuses sync ───────────────────────────────────────────────

func syncStatusesDirection(ctx context.Context, st *store, syncID string, src, dst collabEndpoint, shas []string, now int64) (bool, error) {
	changed := false
	for _, sha := range shas {
		srcStatuses, err := src.client.ListCommitStatuses(ctx, src.repo, sha)
		if err != nil {
			return changed, fmt.Errorf("list %s statuses for %s: %w", src.prov, sha, err)
		}
		dstStatuses, err := dst.client.ListCommitStatuses(ctx, dst.repo, sha)
		if err != nil {
			return changed, fmt.Errorf("list %s statuses for %s: %w", dst.prov, sha, err)
		}
		dstByCtx := make(map[string]collabStatus, len(dstStatuses))
		for _, ds := range dstStatuses {
			dstByCtx[ds.Context] = ds
		}

		for _, cs := range srcStatuses {
			if strings.TrimSpace(cs.Context) == "" {
				continue
			}
			baseCtx, originProv, tagged := parseSyncStatusContext(cs.Context)
			if !tagged {
				originProv = src.prov
			}
			// Loop guard: never mirror a status back to its origin forge.
			if originProv == dst.prov {
				continue
			}

			targetCtx := formatSyncStatusContext(baseCtx, originProv)
			h := statusHash(cs)
			srcID := sha + ":" + baseCtx
			dstID := sha + ":" + targetCtx

			link, found, err := st.GetCollabLink(ctx, syncID, "status", originProv, srcID, dst.prov)
			if err != nil {
				return changed, err
			}
			if found && link.ContentHash == h {
				continue // already mirrored with identical (state, description, target_url)
			}

			// Destination already matches (e.g. cold DB or 3-way triangle convergence):
			// bind collab_link without issuing a redundant status write.
			if existing, ok := dstByCtx[targetCtx]; ok &&
				mapCIStateForProvider(dst.prov, existing.State) == mapCIStateForProvider(dst.prov, cs.State) &&
				strings.TrimSpace(existing.Description) == strings.TrimSpace(cs.Description) &&
				strings.TrimSpace(existing.TargetURL) == strings.TrimSpace(cs.TargetURL) {
				if err := st.UpsertCollabLink(ctx, CollabLink{
					SyncID: syncID, Kind: "status",
					SrcProvider: originProv, SrcID: srcID,
					DstProvider: dst.prov, DstID: dstID,
					ContentHash: h, UpdatedAt: now,
				}); err != nil {
					return changed, err
				}
				continue
			}

			mirror := collabStatus{
				SHA:         sha,
				Context:     targetCtx,
				State:       cs.State,
				Description: cs.Description,
				TargetURL:   cs.TargetURL,
			}
			if err := dst.client.SetCommitStatus(ctx, dst.repo, mirror); err != nil {
				return changed, fmt.Errorf("set %s status %s on %s: %w", dst.prov, targetCtx, sha, err)
			}
			if err := st.UpsertCollabLink(ctx, CollabLink{
				SyncID: syncID, Kind: "status",
				SrcProvider: originProv, SrcID: srcID,
				DstProvider: dst.prov, DstID: dstID,
				ContentHash: h, UpdatedAt: now,
			}); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	return changed, nil
}

// ── Bidirectional collab_link helpers ────────────────────────────────────────

func upsertBiLink(ctx context.Context, st *store, syncID, kind, srcProv, srcID, dstProv, dstID, hash string, now int64) error {
	if err := st.UpsertCollabLink(ctx, CollabLink{
		SyncID: syncID, Kind: kind,
		SrcProvider: srcProv, SrcID: srcID,
		DstProvider: dstProv, DstID: dstID,
		ContentHash: hash, UpdatedAt: now,
	}); err != nil {
		return err
	}
	return st.UpsertCollabLink(ctx, CollabLink{
		SyncID: syncID, Kind: kind,
		SrcProvider: dstProv, SrcID: dstID,
		DstProvider: srcProv, DstID: srcID,
		ContentHash: hash, UpdatedAt: now,
	})
}

func upsertBiCommentLink(ctx context.Context, st *store, syncID, srcProv, srcKey, dstProv, dstRawID, dstKey, srcRawID, hash string, now int64) error {
	if err := st.UpsertCollabLink(ctx, CollabLink{
		SyncID: syncID, Kind: "comment",
		SrcProvider: srcProv, SrcID: srcKey,
		DstProvider: dstProv, DstID: dstRawID,
		ContentHash: hash, UpdatedAt: now,
	}); err != nil {
		return err
	}
	return st.UpsertCollabLink(ctx, CollabLink{
		SyncID: syncID, Kind: "comment",
		SrcProvider: dstProv, SrcID: dstKey,
		DstProvider: srcProv, DstID: srcRawID,
		ContentHash: hash, UpdatedAt: now,
	})
}

// ── PR/MR CI/CD Status Summary Comments ──────────────────────────────────────

func isCISummaryComment(body string) bool {
	return strings.Contains(body, ciSummaryPrefix)
}

func formatCISummaryMarker(prKey string) string {
	return ciSummaryPrefix + prKey + ciSummarySuffix
}

func ciStateIcon(state string) string {
	switch normalizeCIState(state) {
	case "success":
		return "✅"
	case "failure", "error", "canceled":
		return "❌"
	default:
		return "⏳"
	}
}

func escapeMarkdownCell(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "|", `\|`)
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

type ciSummaryRow struct {
	originProv  string
	baseCtx     string
	state       string
	description string
	targetURL   string
	native      bool
}

// renderCISummaryComment produces one deterministic Markdown status table for
// an open PR/MR head SHA across all 3 forges, ending with the idempotent
// <!-- hanzo-sync:ci-summary:<pr-key> --> marker.
func renderCISummaryComment(prKey, sha, epProv string, statuses []collabStatus) string {
	dedup := make(map[string]ciSummaryRow, len(statuses))
	for _, st := range statuses {
		if strings.TrimSpace(st.Context) == "" {
			continue
		}
		baseCtx, originProv, tagged := parseSyncStatusContext(st.Context)
		if !tagged {
			originProv = epProv
		}
		key := originProv + "\x00" + baseCtx
		row := ciSummaryRow{
			originProv:  originProv,
			baseCtx:     baseCtx,
			state:       normalizeCIState(st.State),
			description: strings.TrimSpace(st.Description),
			targetURL:   strings.TrimSpace(st.TargetURL),
			native:      !tagged,
		}
		if prev, exists := dedup[key]; !exists || (row.native && !prev.native) {
			dedup[key] = row
		}
	}
	rows := make([]ciSummaryRow, 0, len(dedup))
	for _, r := range dedup {
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].originProv != rows[j].originProv {
			return rows[i].originProv < rows[j].originProv
		}
		return rows[i].baseCtx < rows[j].baseCtx
	})

	shortSHA := sha
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}

	var b strings.Builder
	fmt.Fprintf(&b, "### CI/CD Status (`%s`)\n\n", shortSHA)
	b.WriteString("| Check | Source | State | Details | Logs |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, r := range rows {
		desc := "—"
		if r.description != "" {
			desc = escapeMarkdownCell(r.description)
		}
		logs := "—"
		if r.targetURL != "" {
			logs = fmt.Sprintf("[logs](%s)", r.targetURL)
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s %s | %s | %s |\n",
			escapeMarkdownCell(r.baseCtx),
			collabProviderLabel(r.originProv),
			ciStateIcon(r.state),
			r.state,
			desc,
			logs,
		)
	}
	b.WriteString("\n")
	b.WriteString(formatCISummaryMarker(prKey))
	return b.String()
}

// syncPRCISummaries upserts ONE idempotent CI/CD status summary comment on each
// open PR/MR across both endpoints whenever commit statuses exist on its head
// SHA. Comments are keyed by <!-- hanzo-sync:ci-summary:<pr-key> --> and
// content_hash in collab_link so status transitions update in place and never
// duplicate or echo-loop across GitHub, GitLab, and Forge.
func syncPRCISummaries(ctx context.Context, st *store, syncID string, epSrc, epTgt collabEndpoint, now int64) (bool, error) {
	srcPRs, err := epSrc.client.ListPRs(ctx, epSrc.repo)
	if err != nil {
		return false, fmt.Errorf("list %s PRs for ci summary: %w", epSrc.prov, err)
	}
	tgtPRs, err := epTgt.client.ListPRs(ctx, epTgt.repo)
	if err != nil {
		return false, fmt.Errorf("list %s PRs for ci summary: %w", epTgt.prov, err)
	}

	srcByID := make(map[string]*collabPR, len(srcPRs))
	for i := range srcPRs {
		srcByID[srcPRs[i].ID] = &srcPRs[i]
	}
	tgtByID := make(map[string]*collabPR, len(tgtPRs))
	for i := range tgtPRs {
		tgtByID[tgtPRs[i].ID] = &tgtPRs[i]
	}

	// Cross-populate missing HeadSHA across linked PR/MR pairs so mirrored PRs
	// whose branch SHA wasn't echoed back still receive the CI status summary.
	if links, err := st.ListCollabLinks(ctx, syncID, "pr", epSrc.prov, epTgt.prov); err == nil {
		for _, l := range links {
			sp, okS := srcByID[l.SrcID]
			tp, okT := tgtByID[l.DstID]
			if okS && okT {
				if sp.HeadSHA == "" && tp.HeadSHA != "" {
					sp.HeadSHA = tp.HeadSHA
				} else if tp.HeadSHA == "" && sp.HeadSHA != "" {
					tp.HeadSHA = sp.HeadSHA
				}
			}
		}
	}

	type epPRs struct {
		ep  collabEndpoint
		prs []collabPR
	}
	changed := false
	for _, group := range []epPRs{{epSrc, srcPRs}, {epTgt, tgtPRs}} {
		ep := group.ep
		for _, pr := range group.prs {
			if normalizePRState(pr.State, false) != "open" || strings.TrimSpace(pr.HeadSHA) == "" {
				continue
			}
			statuses, err := ep.client.ListCommitStatuses(ctx, ep.repo, pr.HeadSHA)
			if err != nil {
				return changed, fmt.Errorf("list %s statuses for PR %s (%s): %w", ep.prov, pr.ID, pr.HeadSHA, err)
			}
			if len(statuses) == 0 {
				continue
			}

			prKey := ep.repo.Slug() + "#" + pr.ID
			marker := formatCISummaryMarker(prKey)
			body := renderCISummaryComment(prKey, pr.HeadSHA, ep.prov, statuses)
			wantHash := sha256Fields(body)

			link, found, err := st.GetCollabLink(ctx, syncID, "ci_summary", ep.prov, pr.ID, ep.prov)
			if err != nil {
				return changed, err
			}
			if found && link.ContentHash == wantHash {
				continue // already up-to-date — zero API calls
			}

			comments, err := ep.client.ListComments(ctx, ep.repo, "pr", pr.ID)
			if err != nil {
				return changed, fmt.Errorf("list %s PR %s comments for ci summary: %w", ep.prov, pr.ID, err)
			}
			var existing *collabComment
			for i := range comments {
				if strings.Contains(comments[i].Body, marker) {
					existing = &comments[i]
					break
				}
			}

			if existing != nil {
				if sha256Fields(existing.Body) == wantHash {
					// Another sync sharing this hub endpoint already updated the comment:
					// bind our collab_link to it with zero API writes.
					if err := st.UpsertCollabLink(ctx, CollabLink{
						SyncID: syncID, Kind: "ci_summary",
						SrcProvider: ep.prov, SrcID: pr.ID,
						DstProvider: ep.prov, DstID: existing.ID,
						ContentHash: wantHash, UpdatedAt: now,
					}); err != nil {
						return changed, err
					}
					continue
				}
				if err := ep.client.UpdateComment(ctx, ep.repo, "pr", pr.ID, existing.ID, body); err != nil {
					return changed, fmt.Errorf("update %s PR %s ci summary %s: %w", ep.prov, pr.ID, existing.ID, err)
				}
				if err := st.UpsertCollabLink(ctx, CollabLink{
					SyncID: syncID, Kind: "ci_summary",
					SrcProvider: ep.prov, SrcID: pr.ID,
					DstProvider: ep.prov, DstID: existing.ID,
					ContentHash: wantHash, UpdatedAt: now,
				}); err != nil {
					return changed, err
				}
				changed = true
				continue
			}

			if found && link.DstID != "" {
				if err := ep.client.UpdateComment(ctx, ep.repo, "pr", pr.ID, link.DstID, body); err != nil {
					return changed, fmt.Errorf("update %s PR %s ci summary %s: %w", ep.prov, pr.ID, link.DstID, err)
				}
				if err := st.UpsertCollabLink(ctx, CollabLink{
					SyncID: syncID, Kind: "ci_summary",
					SrcProvider: ep.prov, SrcID: pr.ID,
					DstProvider: ep.prov, DstID: link.DstID,
					ContentHash: wantHash, UpdatedAt: now,
				}); err != nil {
					return changed, err
				}
				changed = true
				continue
			}

			created, err := ep.client.CreateComment(ctx, ep.repo, collabComment{
				ParentKind: "pr",
				ParentID:   pr.ID,
				Body:       body,
			})
			if err != nil {
				return changed, fmt.Errorf("create %s PR %s ci summary: %w", ep.prov, pr.ID, err)
			}
			if err := st.UpsertCollabLink(ctx, CollabLink{
				SyncID: syncID, Kind: "ci_summary",
				SrcProvider: ep.prov, SrcID: pr.ID,
				DstProvider: ep.prov, DstID: created.ID,
				ContentHash: wantHash, UpdatedAt: now,
			}); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	return changed, nil
}
