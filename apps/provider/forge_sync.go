package provider

// forge_sync.go implements bidirectional Issues, Pull Requests, and Comments
// synchronization between GitHub and Hanzo Factory (factory.hanzo.ai).
//
// Loop prevention is enforced at three independent layers:
//   1. A hidden HTML sync marker (`<!-- hanzo-sync:v1 ... -->`) stamped on every
//      synced issue/PR body and comment, carrying origin, paired IDs, and the
//      canonical content+state hash.
//   2. The durable `forge_sync_links` table (forge_sync_store.go) recording
//      1:1 (github_id <-> factory_id) pairs and `last_hash`, so echoed or
//      replayed webhooks perform zero writes.
//   3. Per-item serialization (`flight.lock`) so concurrent deliveries for the
//      same issue or pull request cannot race into duplicate creations.
//
// Privacy is fail-closed: a private repository's issues, PRs, or comments are
// NEVER mirrored to a public target, and `hanzo-inc` is never mirrored to a
// public GitHub repository.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

const (
	syncOriginGitHub  = "github"
	syncOriginFactory = "factory"

	syncKindIssue   = "issue"
	syncKindPR      = "pr"
	syncKindComment = "comment"
)

var (
	errSyncPrivacyRefused = errors.New("forge sync: refusing to mirror private repository to public target")

	syncMarkerRE = regexp.MustCompile(`(?m)\r?\n?<!--\s*hanzo-sync:v1\s+([^>]+?)\s*-->[ \t]*$`)
	ghTitleNumRE = regexp.MustCompile(`^GitHub #(\d+):\s*(.*)$`)
)

// syncMarker is the structured metadata carried in the hidden HTML marker.
type syncMarker struct {
	Origin  string
	Repo    string
	Kind    string
	GH      int64
	Factory int64
	Hash    string
}

func formatSyncMarker(m syncMarker) string {
	var parts []string
	if m.Origin != "" {
		parts = append(parts, "origin="+m.Origin)
	}
	if m.Repo != "" {
		parts = append(parts, "repo="+strings.ToLower(m.Repo))
	}
	if m.Kind != "" {
		parts = append(parts, "kind="+m.Kind)
	}
	if m.GH > 0 {
		parts = append(parts, "gh="+strconv.FormatInt(m.GH, 10))
	}
	if m.Factory > 0 {
		parts = append(parts, "factory="+strconv.FormatInt(m.Factory, 10))
	}
	if m.Hash != "" {
		parts = append(parts, "hash="+m.Hash)
	}
	return "<!-- hanzo-sync:v1 " + strings.Join(parts, " ") + " -->"
}

func parseSyncMarker(body string) (syncMarker, bool) {
	matches := syncMarkerRE.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return syncMarker{}, false
	}
	var m syncMarker
	for _, field := range strings.Fields(matches[len(matches)-1][1]) {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch k {
		case "origin":
			m.Origin = strings.ToLower(v)
		case "repo":
			m.Repo = strings.ToLower(v)
		case "kind":
			m.Kind = strings.ToLower(v)
		case "gh":
			m.GH, _ = strconv.ParseInt(v, 10, 64)
		case "factory":
			m.Factory, _ = strconv.ParseInt(v, 10, 64)
		case "hash":
			m.Hash = strings.ToLower(v)
		}
	}
	if m.Origin == "" && m.GH == 0 && m.Factory == 0 && m.Hash == "" {
		return syncMarker{}, false
	}
	return m, true
}

func stripSyncMarker(body string) string {
	clean := syncMarkerRE.ReplaceAllString(body, "")
	return strings.TrimRight(clean, " \t\r\n")
}

func stampSyncMarker(body string, m syncMarker) string {
	clean := stripSyncMarker(body)
	tag := formatSyncMarker(m)
	if clean == "" {
		return tag
	}
	return clean + "\n\n" + tag
}

// canonicalSyncTitle removes any legacy "GitHub #N: " bridge prefix so hashes
// and mirrored titles stay identical across both platforms.
func canonicalSyncTitle(title string) string {
	title = strings.TrimSpace(title)
	if m := ghTitleNumRE.FindStringSubmatch(title); len(m) == 3 {
		return strings.TrimSpace(m[2])
	}
	return title
}

func gitHubNumberFromTitle(title string) (int64, bool) {
	m := ghTitleNumRE.FindStringSubmatch(strings.TrimSpace(title))
	if len(m) != 3 {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func normalizeSyncLabels(labels []string) []string {
	if len(labels) == 0 {
		return nil
	}
	out := make([]string, 0, len(labels))
	seen := make(map[string]bool, len(labels))
	for _, l := range labels {
		n := strings.TrimSpace(l)
		if n == "" {
			continue
		}
		k := strings.ToLower(n)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b string) int {
		return cmp.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	return out
}

func normalizeSyncState(state string, merged bool) string {
	if merged {
		return "closed"
	}
	s := strings.ToLower(strings.TrimSpace(state))
	if s == "merged" {
		return "closed"
	}
	if s == "" {
		return "open"
	}
	return s
}

func syncContentHash(kind, title, body, state, base string, labels []string) string {
	h := sha256.New()
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	write(strings.ToLower(strings.TrimSpace(kind)))
	write(canonicalSyncTitle(title))
	write(strings.ReplaceAll(stripSyncMarker(body), "\r\n", "\n"))
	write(normalizeSyncState(state, false))
	write(strings.TrimSpace(base))
	for _, l := range normalizeSyncLabels(labels) {
		write(strings.ToLower(l))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// syncPrivacyAllowed enforces fail-closed visibility parity: a private source
// repository may NEVER be mirrored to a public target, and hanzo-inc is never
// mirrored to a public GitHub repository.
func syncPrivacyAllowed(owner string, srcPrivate, dstPrivate, toGitHub bool) error {
	if srcPrivate && !dstPrivate {
		return fmt.Errorf("%w: %s (source private, target public)", errSyncPrivacyRefused, owner)
	}
	if toGitHub && strings.EqualFold(strings.TrimSpace(owner), "hanzo-inc") && !dstPrivate {
		return fmt.Errorf("%w: %s is private-only on GitHub", errSyncPrivacyRefused, owner)
	}
	return nil
}

var syncWG sync.WaitGroup

// syncRun runs f asynchronously for any verified estate namespace (orgs or
// estateAccounts), preserving closed-table tenant isolation.
func syncRun(s *cloud.Service[state], owner, what string, f func(context.Context) error) {
	org, err := forge.AccountOrg(owner)
	if err != nil {
		return
	}
	syncWG.Add(1)
	go func() {
		defer syncWG.Done()
		ctx, cancel := context.WithTimeout(cloud.For(context.Background(), org), gateBudget)
		defer cancel()
		if err := f(ctx); err != nil && s != nil && s.Log != nil {
			s.Log.Warn("forge sync: "+what+" failed", "owner", owner, "err", err)
		}
	}()
}

func syncLock(s *cloud.Service[state], key string) func() {
	if s == nil || s.State.flight == nil {
		return func() {}
	}
	return s.State.flight.lock(key)
}

func syncStore(s *cloud.Service[state]) *Store {
	if s == nil {
		return nil
	}
	return s.State.store
}

// ── GitHub → Factory: Pull Requests ──────────────────────────────────────────

// ghPullSync is the normalized GitHub pull request payload for Factory sync.
type ghPullSync struct {
	Number      int64
	Title       string
	Body        string
	State       string
	Merged      bool
	Head        string
	HeadSHA     string
	HeadRepo    string
	Base        string
	Labels      []string
	RepoPrivate bool
	Action      string
}

func (p ghPullSync) isFork(owner, repo string) bool {
	return p.HeadRepo == "" || !strings.EqualFold(p.HeadRepo, owner+"/"+repo)
}

// syncGitHubPullToFactory propagates a GitHub pull_request event to Factory:
//   - closed/merged: closes ALL matching open Factory PRs (by link table,
//     sync marker, legacy "GitHub #N:" title, or head branch across all pages)
//   - opened/reopened/synchronize/edited/labeled/unlabeled: opens or updates
//     the linked Factory PR with loop-safe markers and content-hash dedupe.
func syncGitHubPullToFactory(ctx context.Context, s *cloud.Service[state], owner, repo string, p ghPullSync) error {
	if p.Number <= 0 {
		return nil
	}
	defer syncLock(s, fmt.Sprintf("fsync\x00%s/%s\x00pr\x00gh:%d", strings.ToLower(owner), strings.ToLower(repo), p.Number))()

	fc, err := gateForge(ctx, s)
	if err != nil {
		return err
	}
	r, err := fc.Repo(ctx, owner, repo)
	if err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return nil
		}
		return err
	}
	if err := syncPrivacyAllowed(owner, p.RepoPrivate, r.Private, false); err != nil {
		return err
	}

	st := syncStore(s)
	state := normalizeSyncState(p.State, p.Merged || p.Action == "closed")
	labels := normalizeSyncLabels(p.Labels)
	hash := syncContentHash(syncKindPR, p.Title, p.Body, state, p.Base, labels)

	// Loop prevention: if this GitHub event echoes a write we just pushed from
	// Factory with the same canonical content+state hash, do nothing.
	if m, ok := parseSyncMarker(p.Body); ok && m.Origin == syncOriginFactory && m.Hash == hash && m.Factory > 0 {
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindPR,
			GitHubID: p.Number, FactoryID: m.Factory,
			LastHash: hash, LastOrigin: syncOriginFactory,
		})
		return nil
	}
	if link, found, err := st.SyncLinkByGitHub(ctx, owner, repo, syncKindPR, p.Number); err == nil && found && link.LastHash == hash {
		return nil
	}

	if state == "closed" {
		return closeFactoryPullsForGitHub(ctx, st, fc, owner, repo, p, hash)
	}

	// Fork security: never open a fork PR on Factory (keeps workflows & org secrets safe).
	if p.isFork(owner, repo) {
		if r.Mirror || r.Actions == nil || !*r.Actions || !fullSHA.MatchString(p.HeadSHA) {
			return nil
		}
		tok, err := gateToken(ctx, owner, repo)
		if err != nil {
			return err
		}
		return gateWrite(ctx, tok, owner, repo, p.HeadSHA, gateError, "a fork's pull request is not run on the forge", "")
	}

	if r.Mirror {
		return nil
	}

	// Find any existing linked Factory PR first (link table -> marker -> legacy title -> open head branch).
	existing, found, err := findFactoryPullForGitHub(ctx, st, fc, owner, repo, p.Number, p.Base, p.Head)
	if err != nil {
		return err
	}

	factoryTitle := fmt.Sprintf("GitHub #%d: %s", p.Number, canonicalSyncTitle(p.Title))
	if found && existing.Number > 0 {
		// If the Factory PR was previously opened as a native Factory PR (not
		// prefixed), keep its clean title instead of prepending "GitHub #N:".
		if !strings.HasPrefix(existing.Title, fmt.Sprintf("GitHub #%d:", p.Number)) {
			factoryTitle = canonicalSyncTitle(p.Title)
		}
		body := stampSyncMarker(p.Body, syncMarker{
			Origin: syncOriginGitHub, Repo: owner + "/" + repo, Kind: syncKindPR,
			GH: p.Number, Factory: existing.Number, Hash: hash,
		})
		patch := forge.PullPatch{Title: &factoryTitle, Body: &body}
		if p.Base != "" && p.Base != existing.Base {
			b := p.Base
			patch.Base = &b
		}
		if existing.State != "open" && p.Action == "reopened" {
			open := "open"
			patch.State = &open
		}
		if existing.State == "open" || p.Action == "reopened" {
			if err := fc.EditPull(ctx, owner, repo, existing.Number, patch); err != nil {
				return err
			}
			if len(labels) > 0 || p.Action == "labeled" || p.Action == "unlabeled" {
				_ = fc.SetLabels(ctx, owner, repo, existing.Number, labels)
			}
			_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
				Owner: owner, Repo: repo, Kind: syncKindPR,
				GitHubID: p.Number, FactoryID: existing.Number,
				LastHash: hash, LastOrigin: syncOriginGitHub,
			})
			return nil
		}
	}

	// No open Factory PR yet. Only open when this action can open/sync a branch
	// and the head commit has already landed on Factory.
	if p.Action == "edited" || p.Action == "labeled" || p.Action == "unlabeled" {
		return nil
	}
	if !fullSHA.MatchString(p.HeadSHA) || !refName.MatchString(p.Head) || !refName.MatchString(p.Base) {
		return nil
	}
	if r.Actions == nil || !*r.Actions {
		return nil
	}
	at, err := fc.Resolve(ctx, owner, repo, p.Head)
	if errors.Is(err, forge.ErrNotFound) || (err == nil && !strings.EqualFold(at, p.HeadSHA)) {
		return nil // head branch has not landed on Factory yet; forgePush will open it when it lands
	}
	if err != nil {
		return err
	}

	stamped := stampSyncMarker(p.Body, syncMarker{
		Origin: syncOriginGitHub, Repo: owner + "/" + repo, Kind: syncKindPR,
		GH: p.Number, Hash: hash,
	})
	opened, err := fc.OpenPull(ctx, owner, repo, p.Base, p.Head, factoryTitle, stamped)
	if err != nil {
		return err
	}
	if opened.Number > 0 {
		if len(labels) > 0 {
			_ = fc.SetLabels(ctx, owner, repo, opened.Number, labels)
		}
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindPR,
			GitHubID: p.Number, FactoryID: opened.Number,
			LastHash: hash, LastOrigin: syncOriginGitHub,
		})
	}
	return nil
}

// closeFactoryPullsForGitHub finds and closes EVERY open Factory PR associated
// with GitHub PR p — via link table, sync marker, legacy "GitHub #N:" title, or
// head branch across ALL open pages — even if the branch was deleted on GitHub.
func closeFactoryPullsForGitHub(ctx context.Context, st *Store, fc *forge.Client, owner, repo string, p ghPullSync, hash string) error {
	toClose := map[int64]forge.Pull{}
	if link, found, err := st.SyncLinkByGitHub(ctx, owner, repo, syncKindPR, p.Number); err == nil && found && link.FactoryID > 0 {
		if fp, perr := fc.Pull(ctx, owner, repo, link.FactoryID); perr == nil && fp.State == "open" {
			toClose[fp.Number] = fp
		}
	}
	openPulls, err := fc.Pulls(ctx, owner, repo, "open", "")
	if err != nil {
		return err
	}
	for _, fp := range openPulls {
		if fp.State == "open" && matchesGitHubPR(fp, owner, repo, p.Number, p.Head) {
			toClose[fp.Number] = fp
		}
	}
	var errs []error
	var closedID int64
	for num := range toClose {
		if err := fc.Withdraw(ctx, owner, repo, num); err != nil {
			errs = append(errs, err)
			continue
		}
		if closedID == 0 || num > closedID {
			closedID = num
		}
	}
	if closedID > 0 {
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindPR,
			GitHubID: p.Number, FactoryID: closedID,
			LastHash: hash, LastOrigin: syncOriginGitHub,
		})
	}
	return errors.Join(errs...)
}

func matchesGitHubPR(fp forge.Pull, owner, repo string, ghNum int64, head string) bool {
	if m, ok := parseSyncMarker(fp.Body); ok && m.GH == ghNum {
		return true
	}
	if n, ok := gitHubNumberFromTitle(fp.Title); ok && n == ghNum {
		return true
	}
	if head != "" && fp.From(owner, repo, head) {
		return true
	}
	return false
}

func findFactoryPullForGitHub(ctx context.Context, st *Store, fc *forge.Client, owner, repo string, ghNum int64, base, head string) (forge.Pull, bool, error) {
	if link, found, err := st.SyncLinkByGitHub(ctx, owner, repo, syncKindPR, ghNum); err == nil && found && link.FactoryID > 0 {
		if fp, perr := fc.Pull(ctx, owner, repo, link.FactoryID); perr == nil {
			return fp, true, nil
		}
	}
	openPulls, err := fc.Pulls(ctx, owner, repo, "open", "")
	if err != nil {
		return forge.Pull{}, false, err
	}
	for _, fp := range openPulls {
		if fp.State == "open" && matchesGitHubPR(fp, owner, repo, ghNum, head) {
			return fp, true, nil
		}
	}
	if base != "" && head != "" {
		if fp, found, err := fc.PullFor(ctx, owner, repo, base, head); err == nil && found {
			return fp, true, nil
		}
	}
	return forge.Pull{}, false, nil
}

// ── GitHub → Factory: Issues & Comments ──────────────────────────────────────

// syncGitHubIssueToFactory propagates a GitHub `issues` or `issue_comment`
// event (including PR comments) to Factory with strict loop & privacy guards.
func syncGitHubIssueToFactory(ctx context.Context, s *cloud.Service[state], owner, repo string, ev githubIssueEvent) error {
	if ev.Issue.Number <= 0 {
		return nil
	}
	fc, err := gateForge(ctx, s)
	if err != nil {
		return err
	}
	r, err := fc.Repo(ctx, owner, repo)
	if err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return nil
		}
		return err
	}
	if err := syncPrivacyAllowed(owner, ev.Repository.Private, r.Private, false); err != nil {
		return err
	}
	if r.Mirror {
		return nil
	}

	if ev.Comment.ID != 0 {
		return syncGitHubCommentToFactory(ctx, s, fc, owner, repo, ev)
	}
	if ev.Issue.PullRequest != nil {
		return nil
	}
	switch ev.Action {
	case "opened", "edited", "closed", "reopened", "labeled", "unlabeled":
	default:
		return nil
	}

	ghNum := int64(ev.Issue.Number)
	defer syncLock(s, fmt.Sprintf("fsync\x00%s/%s\x00issue\x00gh:%d", strings.ToLower(owner), strings.ToLower(repo), ghNum))()

	st := syncStore(s)
	labels := make([]string, 0, len(ev.Issue.Labels))
	for _, l := range ev.Issue.Labels {
		labels = append(labels, l.Name)
	}
	labels = normalizeSyncLabels(labels)
	state := normalizeSyncState(ev.Issue.State, ev.Action == "closed")
	hash := syncContentHash(syncKindIssue, ev.Issue.Title, ev.Issue.Body, state, "", labels)

	// Loop prevention: marker echo or unchanged hash.
	if m, ok := parseSyncMarker(ev.Issue.Body); ok && m.Origin == syncOriginFactory && m.Factory > 0 {
		if m.Hash == hash {
			_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
				Owner: owner, Repo: repo, Kind: syncKindIssue,
				GitHubID: ghNum, FactoryID: m.Factory,
				LastHash: hash, LastOrigin: syncOriginFactory,
			})
			return nil
		}
		// Unconditional creation-echo guard: GitHub POST /issues always opens
		// in state="open" and fires issues.opened BEFORE PATCH(state="closed")
		// lands. Even though m.Hash (computed for state="closed") differs from
		// the transient open hash, this delivery is our own Factory->GitHub
		// creation echo and must never bounce state="open" back to Factory.
		if ev.Action == "opened" {
			if _, found, err := st.SyncLinkByGitHub(ctx, owner, repo, syncKindIssue, ghNum); err == nil && !found {
				_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
					Owner: owner, Repo: repo, Kind: syncKindIssue,
					GitHubID: ghNum, FactoryID: m.Factory,
					LastHash: cmp.Or(m.Hash, hash), LastOrigin: syncOriginFactory,
				})
			}
			return nil
		}
	}
	if link, found, err := st.SyncLinkByGitHub(ctx, owner, repo, syncKindIssue, ghNum); err == nil && found && link.LastHash == hash {
		return nil
	}

	factoryNum, found, err := findFactoryIssueForGitHub(ctx, st, fc, owner, repo, ghNum, ev.Issue.Body)
	if err != nil {
		return err
	}

	if found && factoryNum > 0 {
		title := canonicalSyncTitle(ev.Issue.Title)
		body := stampSyncMarker(ev.Issue.Body, syncMarker{
			Origin: syncOriginGitHub, Repo: owner + "/" + repo, Kind: syncKindIssue,
			GH: ghNum, Factory: factoryNum, Hash: hash,
		})
		if err := fc.PatchIssue(ctx, owner, repo, factoryNum, forge.IssuePatch{
			Title: &title, Body: &body, State: &state,
		}); err != nil {
			return err
		}
		if len(labels) > 0 || ev.Action == "labeled" || ev.Action == "unlabeled" {
			_ = fc.SetLabels(ctx, owner, repo, factoryNum, labels)
		}
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindIssue,
			GitHubID: ghNum, FactoryID: factoryNum,
			LastHash: hash, LastOrigin: syncOriginGitHub,
		})
		return nil
	}

	body := stampSyncMarker(ev.Issue.Body, syncMarker{
		Origin: syncOriginGitHub, Repo: owner + "/" + repo, Kind: syncKindIssue,
		GH: ghNum, Hash: hash,
	})
	// THE ISSUE IS OPENED WITHOUT ITS LABELS, and they are set afterwards — the
	// same two steps the pull request above takes. The Factory's create endpoint
	// takes label IDS; a label NAME there is refused outright, the issue is never
	// opened, no link is recorded, and the next delivery of the same event tries
	// again and is refused again. Names are what the labels endpoint takes.
	created, err := fc.CreateIssue(ctx, owner, repo, forge.NewIssue{
		Title: canonicalSyncTitle(ev.Issue.Title),
		Body:  body,
	})
	if err != nil {
		return err
	}
	if len(labels) > 0 {
		_ = fc.SetLabels(ctx, owner, repo, created.Number, labels)
	}
	if state == "closed" {
		_ = fc.PatchIssue(ctx, owner, repo, created.Number, forge.IssuePatch{State: &state})
	}
	_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
		Owner: owner, Repo: repo, Kind: syncKindIssue,
		GitHubID: ghNum, FactoryID: created.Number,
		LastHash: hash, LastOrigin: syncOriginGitHub,
	})
	return nil
}

func syncGitHubCommentToFactory(ctx context.Context, s *cloud.Service[state], fc *forge.Client, owner, repo string, ev githubIssueEvent) error {
	if ev.Action != "created" || ev.Comment.ID <= 0 || strings.TrimSpace(ev.Comment.Body) == "" {
		return nil
	}
	// Never bounce back a comment that was itself synced from Factory.
	if m, ok := parseSyncMarker(ev.Comment.Body); ok && (m.Origin == syncOriginFactory || m.Origin == syncOriginGitHub) {
		return nil
	}
	defer syncLock(s, fmt.Sprintf("fsync\x00%s/%s\x00comment\x00gh:%d", strings.ToLower(owner), strings.ToLower(repo), ev.Comment.ID))()

	st := syncStore(s)
	if _, found, err := st.SyncLinkByGitHub(ctx, owner, repo, syncKindComment, ev.Comment.ID); err == nil && found {
		return nil
	}

	ghNum := int64(ev.Issue.Number)
	var factoryNum int64
	if ev.Issue.PullRequest != nil {
		if fp, found, err := findFactoryPullForGitHub(ctx, st, fc, owner, repo, ghNum, "", ""); err == nil && found {
			factoryNum = fp.Number
		}
	} else {
		if n, found, err := findFactoryIssueForGitHub(ctx, st, fc, owner, repo, ghNum, ev.Issue.Body); err == nil && found {
			factoryNum = n
		}
	}
	if factoryNum <= 0 {
		return nil
	}

	author := cmp.Or(ev.Comment.User.Login, ev.Sender.Login, "github-user")
	hash := syncContentHash(syncKindComment, "", ev.Comment.Body, "", "", nil)
	text := formatMirroredComment(syncOriginGitHub, author, ev.Issue.HTMLURL, ev.Comment.Body, syncMarker{
		Origin: syncOriginGitHub, Repo: owner + "/" + repo, Kind: syncKindComment,
		GH: ev.Comment.ID, Hash: hash,
	})
	note, err := fc.CreateComment(ctx, owner, repo, factoryNum, text)
	if err != nil {
		return err
	}
	if note.ID > 0 {
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindComment,
			GitHubID: ev.Comment.ID, FactoryID: note.ID,
			LastHash: hash, LastOrigin: syncOriginGitHub,
		})
	}
	return nil
}

func findFactoryIssueForGitHub(ctx context.Context, st *Store, fc *forge.Client, owner, repo string, ghNum int64, ghBody string) (int64, bool, error) {
	if link, found, err := st.SyncLinkByGitHub(ctx, owner, repo, syncKindIssue, ghNum); err == nil && found && link.FactoryID > 0 {
		return link.FactoryID, true, nil
	}
	if m, ok := parseSyncMarker(ghBody); ok && m.Factory > 0 {
		return m.Factory, true, nil
	}
	issues, err := fc.RepoIssues(ctx, owner, repo, "all")
	if err != nil {
		return 0, false, err
	}
	for _, is := range issues {
		if m, ok := parseSyncMarker(is.Body); ok && m.GH == ghNum {
			return is.Number, true, nil
		}
	}
	return 0, false, nil
}

// ── Factory → GitHub: Webhook Payloads & Handlers ────────────────────────────

type forgeRepoPayload struct {
	Name    string `json:"name"`
	Private bool   `json:"private"`
	Owner   struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	} `json:"owner"`
}

func (r forgeRepoPayload) owner() string {
	return cmp.Or(r.Owner.Login, r.Owner.Username)
}

type forgePullWebhook struct {
	Action      string `json:"action"`
	Number      int64  `json:"number"`
	PullRequest struct {
		Number  int64  `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		State   string `json:"state"`
		Merged  bool   `json:"merged"`
		Draft   bool   `json:"draft"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
		User *struct {
			Login    string `json:"login"`
			Username string `json:"username"`
		} `json:"user"`
		Head struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	} `json:"pull_request"`
	Repository forgeRepoPayload `json:"repository"`
	Sender     *forgeActor      `json:"sender,omitempty"`
}

type forgeActor struct {
	Login    string `json:"login"`
	Username string `json:"username"`
}

func (a *forgeActor) name() string {
	if a == nil {
		return ""
	}
	return strings.TrimSpace(cmp.Or(a.Login, a.Username))
}

func triggerName(event, action string) string {
	action = strings.TrimSpace(action)
	if action == "" {
		return event
	}
	return event + "." + action
}

type forgeIssueWebhook struct {
	Action string `json:"action"`
	Issue  struct {
		Number  int64  `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
		PullRequest *json.RawMessage `json:"pull_request,omitempty"`
		User        *forgeActor      `json:"user"`
	} `json:"issue"`
	PullRequest *struct {
		Number  int64  `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
	} `json:"pull_request,omitempty"`
	Comment struct {
		ID      int64       `json:"id"`
		Body    string      `json:"body"`
		HTMLURL string      `json:"html_url"`
		User    *forgeActor `json:"user"`
	} `json:"comment"`
	IsPull     bool             `json:"is_pull"`
	Repository forgeRepoPayload `json:"repository"`
	Sender     *forgeActor      `json:"sender,omitempty"`
}

func forgeDeliveryKey(c *zip.Ctx, fallback string) string {
	return cmp.Or(
		strings.TrimSpace(c.Header("X-Forgejo-Delivery")),
		strings.TrimSpace(c.Header("X-Gitea-Delivery")),
		strings.TrimSpace(c.Header("X-GitHub-Delivery")),
		fallback,
	)
}

func forgePullEvent(s *cloud.Service[state], c *zip.Ctx, body []byte) error {
	var ev forgePullWebhook
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid pull_request payload")
	}
	owner := ev.Repository.owner()
	if owner == "" || ev.Repository.Name == "" {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "missing repository"})
	}
	org, err := forge.AccountOrg(owner)
	if err != nil {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "forge namespace maps to no org"})
	}
	if ev.PullRequest.Number == 0 {
		ev.PullRequest.Number = ev.Number
	}
	if ev.PullRequest.Number <= 0 {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "missing pull request"})
	}
	syncRun(s, owner, "syncing factory pull request to github", func(ctx context.Context) error {
		return syncFactoryPullToGitHub(ctx, s, owner, ev.Repository.Name, ev)
	})
	actor := ev.Sender.name()
	if actor == "" && ev.PullRequest.User != nil {
		actor = strings.TrimSpace(cmp.Or(ev.PullRequest.User.Login, ev.PullRequest.User.Username))
	}
	if !isBotActor(actor) {
		dedupe := forgeDeliveryKey(c, fmt.Sprintf("pr:%s/%s#%d:%s", owner, ev.Repository.Name, ev.PullRequest.Number, ev.Action))
		fireTrigger(c.Context(), org, "forge", triggerName("pull_request", ev.Action), dedupe, 0, map[string]any{
			"owner": owner, "repo": ev.Repository.Name, "full_name": owner + "/" + ev.Repository.Name,
			"action": ev.Action, "number": ev.PullRequest.Number, "title": ev.PullRequest.Title,
			"state": ev.PullRequest.State, "merged": ev.PullRequest.Merged, "html_url": ev.PullRequest.HTMLURL,
			"head": ev.PullRequest.Head.Ref, "base": ev.PullRequest.Base.Ref, "sender": actor,
		})
	}
	return c.JSON(http.StatusOK, map[string]any{"synced": "pull_request", "action": ev.Action})
}

func forgeIssueEvent(s *cloud.Service[state], c *zip.Ctx, body []byte) error {
	var ev forgeIssueWebhook
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid issues payload")
	}
	owner := ev.Repository.owner()
	if owner == "" || ev.Repository.Name == "" || ev.Issue.Number <= 0 {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "missing issue"})
	}
	org, err := forge.AccountOrg(owner)
	if err != nil {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "forge namespace maps to no org"})
	}
	syncRun(s, owner, "syncing factory issue to github", func(ctx context.Context) error {
		return syncFactoryIssueToGitHub(ctx, s, owner, ev.Repository.Name, ev)
	})
	actor := cmp.Or(ev.Sender.name(), ev.Issue.User.name())
	if !isBotActor(actor) {
		dedupe := forgeDeliveryKey(c, fmt.Sprintf("issue:%s/%s#%d:%s", owner, ev.Repository.Name, ev.Issue.Number, ev.Action))
		fireTrigger(c.Context(), org, "forge", triggerName("issues", ev.Action), dedupe, 0, map[string]any{
			"owner": owner, "repo": ev.Repository.Name, "full_name": owner + "/" + ev.Repository.Name,
			"action": ev.Action, "number": ev.Issue.Number, "title": ev.Issue.Title,
			"state": ev.Issue.State, "html_url": ev.Issue.HTMLURL, "sender": actor,
		})
	}
	return c.JSON(http.StatusOK, map[string]any{"synced": "issues", "action": ev.Action})
}

func forgeCommentEvent(s *cloud.Service[state], c *zip.Ctx, body []byte) error {
	var ev forgeIssueWebhook
	if err := json.Unmarshal(body, &ev); err != nil {
		return zip.ErrBadRequest("invalid issue_comment payload")
	}
	evName := cmp.Or(forgeEvent(c), "issue_comment")
	if evName == "pull_request_comment" {
		ev.IsPull = true
		if ev.Issue.Number <= 0 && ev.PullRequest != nil && ev.PullRequest.Number > 0 {
			ev.Issue.Number = ev.PullRequest.Number
			if ev.Issue.Title == "" {
				ev.Issue.Title = ev.PullRequest.Title
			}
			if ev.Issue.State == "" {
				ev.Issue.State = ev.PullRequest.State
			}
			if ev.Issue.HTMLURL == "" {
				ev.Issue.HTMLURL = ev.PullRequest.HTMLURL
			}
		}
	}
	owner := ev.Repository.owner()
	if owner == "" || ev.Repository.Name == "" || ev.Issue.Number <= 0 || ev.Comment.ID <= 0 {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "missing comment"})
	}
	org, err := forge.AccountOrg(owner)
	if err != nil {
		return c.JSON(http.StatusOK, map[string]any{"ignored": "forge namespace maps to no org"})
	}
	syncRun(s, owner, "syncing factory comment to github", func(ctx context.Context) error {
		return syncFactoryCommentToGitHub(ctx, s, owner, ev.Repository.Name, ev)
	})
	actor := cmp.Or(ev.Sender.name(), ev.Comment.User.name())
	if !isBotActor(actor) {
		dedupe := forgeDeliveryKey(c, fmt.Sprintf("%s:%s/%s#%d:%d:%s", evName, owner, ev.Repository.Name, ev.Issue.Number, ev.Comment.ID, ev.Action))
		fireTrigger(c.Context(), org, "forge", triggerName(evName, ev.Action), dedupe, 0, map[string]any{
			"owner": owner, "repo": ev.Repository.Name, "full_name": owner + "/" + ev.Repository.Name,
			"action": ev.Action, "number": ev.Issue.Number, "is_pull": ev.IsPull || ev.Issue.PullRequest != nil,
			"comment_id": ev.Comment.ID, "comment_body": ev.Comment.Body,
			"html_url": cmp.Or(ev.Comment.HTMLURL, ev.Issue.HTMLURL), "sender": actor,
		})
	}
	return c.JSON(http.StatusOK, map[string]any{"synced": evName, "action": ev.Action})
}

// ── Factory → GitHub: Core Sync Logic ────────────────────────────────────────

type ghRepoMeta struct {
	FullName string `json:"full_name"`
	Private  bool   `json:"private"`
	Archived bool   `json:"archived"`
	Disabled bool   `json:"disabled"`
}

func fetchGitHubRepoMeta(ctx context.Context, tok, owner, repo string) (ghRepoMeta, error) {
	var meta ghRepoMeta
	if err := githubGet(ctx, tok, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo), &meta); err != nil {
		return ghRepoMeta{}, err
	}
	return meta, nil
}

// verifyFactoryToGitHubTarget checks BOTH the authoritative Factory repository
// and the authoritative GitHub repository before any Factory → GitHub write.
func verifyFactoryToGitHubTarget(ctx context.Context, s *cloud.Service[state], owner, repo string, hintPrivate bool) (tok string, ok bool, err error) {
	factoryPrivate := hintPrivate
	if fc, ferr := gateForge(ctx, s); ferr == nil {
		r, rerr := fc.Repo(ctx, owner, repo)
		if rerr != nil {
			if errors.Is(rerr, forge.ErrNotFound) {
				return "", false, nil
			}
			return "", false, rerr
		}
		if r.Mirror {
			return "", false, nil
		}
		factoryPrivate = r.Private
	}
	tok, err = gateToken(ctx, owner, repo)
	if err != nil {
		return "", false, err
	}
	ghMeta, err := fetchGitHubRepoMeta(ctx, tok, owner, repo)
	if err != nil {
		return "", false, err
	}
	if ghMeta.Archived || ghMeta.Disabled {
		return "", false, nil
	}
	if err := syncPrivacyAllowed(owner, factoryPrivate, ghMeta.Private, true); err != nil {
		return "", false, err
	}
	return tok, true, nil
}

func syncFactoryPullToGitHub(ctx context.Context, s *cloud.Service[state], owner, repo string, ev forgePullWebhook) error {
	switch ev.Action {
	case "opened", "reopened", "synchronized", "synchronize", "edited", "labeled", "unlabeled", "closed":
	default:
		return nil
	}
	pr := ev.PullRequest
	if pr.Number <= 0 {
		return nil
	}
	// Never mirror fork PRs or internal pseudo-refs (e.g. refs/pull/1/head).
	if pr.Head.Repo != nil && pr.Head.Repo.FullName != "" && !strings.EqualFold(pr.Head.Repo.FullName, owner+"/"+repo) {
		return nil
	}
	if strings.HasPrefix(pr.Head.Ref, "refs/") {
		return nil
	}
	defer syncLock(s, fmt.Sprintf("fsync\x00%s/%s\x00pr\x00factory:%d", strings.ToLower(owner), strings.ToLower(repo), pr.Number))()

	labels := make([]string, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		labels = append(labels, l.Name)
	}
	labels = normalizeSyncLabels(labels)
	state := normalizeSyncState(pr.State, pr.Merged || ev.Action == "closed")
	title := canonicalSyncTitle(pr.Title)
	hash := syncContentHash(syncKindPR, title, pr.Body, state, pr.Base.Ref, labels)
	st := syncStore(s)

	// Loop prevention: echo of a write originated from GitHub.
	if m, ok := parseSyncMarker(pr.Body); ok && m.Origin == syncOriginGitHub && m.Hash == hash {
		if m.GH > 0 {
			_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
				Owner: owner, Repo: repo, Kind: syncKindPR,
				GitHubID: m.GH, FactoryID: pr.Number,
				LastHash: hash, LastOrigin: syncOriginGitHub,
			})
		}
		return nil
	}
	if link, found, err := st.SyncLinkByFactory(ctx, owner, repo, syncKindPR, pr.Number); err == nil && found && link.LastHash == hash {
		return nil
	}

	tok, ok, err := verifyFactoryToGitHubTarget(ctx, s, owner, repo, ev.Repository.Private)
	if err != nil || !ok {
		return err
	}

	ghNum, err := resolveGitHubPullForFactory(ctx, st, tok, owner, repo, pr.Number, pr.Title, pr.Body, pr.Head.Ref)
	if err != nil {
		return err
	}

	repoBase := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	if ghNum > 0 {
		stamped := stampSyncMarker(pr.Body, syncMarker{
			Origin: syncOriginFactory, Repo: owner + "/" + repo, Kind: syncKindPR,
			GH: ghNum, Factory: pr.Number, Hash: hash,
		})
		patch := map[string]any{
			"title": title,
			"body":  stamped,
			"state": state,
		}
		if pr.Base.Ref != "" && state == "open" {
			patch["base"] = pr.Base.Ref
		}
		if err := githubWrite(ctx, tok, http.MethodPatch, fmt.Sprintf("%s/pulls/%d", repoBase, ghNum), patch, nil); err != nil {
			return err
		}
		if len(labels) > 0 || ev.Action == "labeled" || ev.Action == "unlabeled" {
			_ = githubWrite(ctx, tok, http.MethodPut, fmt.Sprintf("%s/issues/%d/labels", repoBase, ghNum), map[string]any{"labels": labels}, nil)
		}
		if ev.Action == "closed" && pr.Merged {
			note := stampSyncMarker(fmt.Sprintf("Merged on Factory (%s).", pr.HTMLURL), syncMarker{
				Origin: syncOriginFactory, Repo: owner + "/" + repo, Kind: syncKindComment,
				Factory: pr.Number, Hash: hash,
			})
			_ = githubWrite(ctx, tok, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", repoBase, ghNum), map[string]string{"body": note}, nil)
		}
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindPR,
			GitHubID: ghNum, FactoryID: pr.Number,
			LastHash: hash, LastOrigin: syncOriginFactory,
		})
		return nil
	}

	if state == "closed" || !refName.MatchString(pr.Head.Ref) || !refName.MatchString(pr.Base.Ref) {
		return nil
	}

	// Ensure the branch has been mirrored to GitHub before proposing the PR.
	if !githubBranchExists(ctx, tok, owner, repo, pr.Head.Ref) {
		if s != nil && s.Log != nil {
			s.Log.Info("forge sync: factory branch not on github yet, deferring PR mirror",
				"owner", owner, "repo", repo, "pr", pr.Number, "head", pr.Head.Ref)
		}
		return nil
	}

	stamped := stampSyncMarker(pr.Body, syncMarker{
		Origin: syncOriginFactory, Repo: owner + "/" + repo, Kind: syncKindPR,
		Factory: pr.Number, Hash: hash,
	})
	var created struct {
		Number int64 `json:"number"`
	}
	if err := githubWrite(ctx, tok, http.MethodPost, repoBase+"/pulls", map[string]any{
		"title": title,
		"head":  pr.Head.Ref,
		"base":  pr.Base.Ref,
		"body":  stamped,
		"draft": pr.Draft,
	}, &created); err != nil {
		return err
	}
	if created.Number > 0 {
		if len(labels) > 0 {
			_ = githubWrite(ctx, tok, http.MethodPut, fmt.Sprintf("%s/issues/%d/labels", repoBase, created.Number), map[string]any{"labels": labels}, nil)
		}
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindPR,
			GitHubID: created.Number, FactoryID: pr.Number,
			LastHash: hash, LastOrigin: syncOriginFactory,
		})
	}
	return nil
}

func syncFactoryIssueToGitHub(ctx context.Context, s *cloud.Service[state], owner, repo string, ev forgeIssueWebhook) error {
	if ev.Issue.PullRequest != nil || ev.IsPull {
		return nil
	}
	switch ev.Action {
	case "opened", "edited", "closed", "reopened", "labeled", "unlabeled":
	default:
		return nil
	}
	factoryNum := ev.Issue.Number
	defer syncLock(s, fmt.Sprintf("fsync\x00%s/%s\x00issue\x00factory:%d", strings.ToLower(owner), strings.ToLower(repo), factoryNum))()

	labels := make([]string, 0, len(ev.Issue.Labels))
	for _, l := range ev.Issue.Labels {
		labels = append(labels, l.Name)
	}
	labels = normalizeSyncLabels(labels)
	state := normalizeSyncState(ev.Issue.State, ev.Action == "closed")
	title := canonicalSyncTitle(ev.Issue.Title)
	hash := syncContentHash(syncKindIssue, title, ev.Issue.Body, state, "", labels)
	st := syncStore(s)

	if m, ok := parseSyncMarker(ev.Issue.Body); ok && m.Origin == syncOriginGitHub {
		if m.Hash == hash {
			if m.GH > 0 {
				_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
					Owner: owner, Repo: repo, Kind: syncKindIssue,
					GitHubID: m.GH, FactoryID: factoryNum,
					LastHash: hash, LastOrigin: syncOriginGitHub,
				})
			}
			return nil
		}
		// Unconditional creation-echo guard: Factory CreateIssue always opens
		// in state="open" and fires issues.opened BEFORE PatchIssue(state="closed")
		// or SetLabels lands. Even though m.Hash (computed for state="closed")
		// differs from the transient open hash, this delivery is our own
		// GitHub->Factory creation echo and must never bounce state="open"
		// back to GitHub.
		if ev.Action == "opened" && m.GH > 0 {
			if _, found, err := st.SyncLinkByFactory(ctx, owner, repo, syncKindIssue, factoryNum); err == nil && !found {
				_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
					Owner: owner, Repo: repo, Kind: syncKindIssue,
					GitHubID: m.GH, FactoryID: factoryNum,
					LastHash: cmp.Or(m.Hash, hash), LastOrigin: syncOriginGitHub,
				})
			}
			return nil
		}
	}
	if link, found, err := st.SyncLinkByFactory(ctx, owner, repo, syncKindIssue, factoryNum); err == nil && found && link.LastHash == hash {
		return nil
	}

	tok, ok, err := verifyFactoryToGitHubTarget(ctx, s, owner, repo, ev.Repository.Private)
	if err != nil || !ok {
		return err
	}

	var ghNum int64
	if link, found, err := st.SyncLinkByFactory(ctx, owner, repo, syncKindIssue, factoryNum); err == nil && found {
		ghNum = link.GitHubID
	} else if m, ok := parseSyncMarker(ev.Issue.Body); ok && m.GH > 0 {
		ghNum = m.GH
	}

	repoBase := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	if ghNum > 0 {
		stamped := stampSyncMarker(ev.Issue.Body, syncMarker{
			Origin: syncOriginFactory, Repo: owner + "/" + repo, Kind: syncKindIssue,
			GH: ghNum, Factory: factoryNum, Hash: hash,
		})
		patch := map[string]any{
			"title": title,
			"body":  stamped,
			"state": state,
		}
		if len(labels) > 0 || ev.Action == "labeled" || ev.Action == "unlabeled" {
			patch["labels"] = labels
		}
		if err := githubWrite(ctx, tok, http.MethodPatch, fmt.Sprintf("%s/issues/%d", repoBase, ghNum), patch, nil); err != nil {
			return err
		}
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindIssue,
			GitHubID: ghNum, FactoryID: factoryNum,
			LastHash: hash, LastOrigin: syncOriginFactory,
		})
		return nil
	}

	stamped := stampSyncMarker(ev.Issue.Body, syncMarker{
		Origin: syncOriginFactory, Repo: owner + "/" + repo, Kind: syncKindIssue,
		Factory: factoryNum, Hash: hash,
	})
	payload := map[string]any{
		"title": title,
		"body":  stamped,
	}
	if len(labels) > 0 {
		payload["labels"] = labels
	}
	var created struct {
		Number int64 `json:"number"`
	}
	if err := githubWrite(ctx, tok, http.MethodPost, repoBase+"/issues", payload, &created); err != nil {
		return err
	}
	if created.Number > 0 {
		if state == "closed" {
			_ = githubWrite(ctx, tok, http.MethodPatch, fmt.Sprintf("%s/issues/%d", repoBase, created.Number), map[string]any{"state": "closed"}, nil)
		}
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindIssue,
			GitHubID: created.Number, FactoryID: factoryNum,
			LastHash: hash, LastOrigin: syncOriginFactory,
		})
	}
	return nil
}

func syncFactoryCommentToGitHub(ctx context.Context, s *cloud.Service[state], owner, repo string, ev forgeIssueWebhook) error {
	if ev.Action != "created" || ev.Comment.ID <= 0 || strings.TrimSpace(ev.Comment.Body) == "" {
		return nil
	}
	// Never bounce back a comment carrying a sync marker.
	if m, ok := parseSyncMarker(ev.Comment.Body); ok && (m.Origin == syncOriginGitHub || m.Origin == syncOriginFactory) {
		return nil
	}
	defer syncLock(s, fmt.Sprintf("fsync\x00%s/%s\x00comment\x00factory:%d", strings.ToLower(owner), strings.ToLower(repo), ev.Comment.ID))()

	st := syncStore(s)
	if _, found, err := st.SyncLinkByFactory(ctx, owner, repo, syncKindComment, ev.Comment.ID); err == nil && found {
		return nil
	}

	tok, ok, err := verifyFactoryToGitHubTarget(ctx, s, owner, repo, ev.Repository.Private)
	if err != nil || !ok {
		return err
	}

	kind := syncKindIssue
	if ev.IsPull || ev.Issue.PullRequest != nil {
		kind = syncKindPR
	}
	var ghNum int64
	if link, found, err := st.SyncLinkByFactory(ctx, owner, repo, kind, ev.Issue.Number); err == nil && found {
		ghNum = link.GitHubID
	} else if m, ok := parseSyncMarker(ev.Issue.Body); ok && m.GH > 0 {
		ghNum = m.GH
	} else if kind == syncKindPR {
		if n, ok := gitHubNumberFromTitle(ev.Issue.Title); ok {
			ghNum = n
		}
	}
	if ghNum <= 0 {
		return nil
	}

	author := "factory-user"
	if ev.Comment.User != nil {
		author = cmp.Or(ev.Comment.User.Login, ev.Comment.User.Username, author)
	}
	hash := syncContentHash(syncKindComment, "", ev.Comment.Body, "", "", nil)
	text := formatMirroredComment(syncOriginFactory, author, cmp.Or(ev.Comment.HTMLURL, ev.Issue.HTMLURL), ev.Comment.Body, syncMarker{
		Origin: syncOriginFactory, Repo: owner + "/" + repo, Kind: syncKindComment,
		Factory: ev.Comment.ID, Hash: hash,
	})
	var created struct {
		ID int64 `json:"id"`
	}
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", url.PathEscape(owner), url.PathEscape(repo), ghNum)
	if err := githubWrite(ctx, tok, http.MethodPost, endpoint, map[string]string{"body": text}, &created); err != nil {
		return err
	}
	if created.ID > 0 {
		_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
			Owner: owner, Repo: repo, Kind: syncKindComment,
			GitHubID: created.ID, FactoryID: ev.Comment.ID,
			LastHash: hash, LastOrigin: syncOriginFactory,
		})
	}
	return nil
}

func resolveGitHubPullForFactory(ctx context.Context, st *Store, tok, owner, repo string, factoryNum int64, title, body, head string) (int64, error) {
	if link, found, err := st.SyncLinkByFactory(ctx, owner, repo, syncKindPR, factoryNum); err == nil && found && link.GitHubID > 0 {
		return link.GitHubID, nil
	}
	if m, ok := parseSyncMarker(body); ok && m.GH > 0 {
		return m.GH, nil
	}
	if n, ok := gitHubNumberFromTitle(title); ok {
		return n, nil
	}
	if head != "" {
		var open []struct {
			Number int64 `json:"number"`
		}
		q := url.Values{"state": {"open"}, "head": {owner + ":" + head}, "per_page": {"10"}}
		if err := githubGet(ctx, tok, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo)+"/pulls?"+q.Encode(), &open); err == nil && len(open) > 0 {
			return open[0].Number, nil
		}
	}
	return 0, nil
}

func githubBranchExists(ctx context.Context, tok, owner, repo, branch string) bool {
	var out struct {
		Name string `json:"name"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/branches/" + url.PathEscape(branch)
	return githubGet(ctx, tok, path, &out) == nil && out.Name != ""
}

func formatMirroredComment(origin, author, link, body string, m syncMarker) string {
	place := "GitHub"
	if origin == syncOriginFactory {
		place = "Factory"
	}
	header := fmt.Sprintf("**@%s** commented on %s:", author, place)
	if link != "" {
		header = fmt.Sprintf("**@%s** commented on [%s](%s):", author, place, link)
	}
	return stampSyncMarker(header+"\n\n"+strings.TrimSpace(body), m)
}

// ── Reconciler ───────────────────────────────────────────────────────────────

// ReconcileResult reports what reconcileForgePulls saw and closed.
type ReconcileResult struct {
	Checked int
	Stale   []int64
	Closed  []int64
}

// reconcileForgePulls walks every open Factory PR on owner/repo, checks any
// linked GitHub PR (by sync link, marker, or legacy "GitHub #N:" title), and
// closes stale Factory PRs whose GitHub PR is already closed or merged.
// When dryRun is true it only reports stale Factory PR numbers without writing.
func reconcileForgePulls(ctx context.Context, s *cloud.Service[state], owner, repo string, dryRun bool) (ReconcileResult, error) {
	fc, err := gateForge(ctx, s)
	if err != nil {
		return ReconcileResult{}, err
	}
	tok, err := gateToken(ctx, owner, repo)
	if err != nil {
		return ReconcileResult{}, err
	}
	openPulls, err := fc.Pulls(ctx, owner, repo, "open", "")
	if err != nil {
		return ReconcileResult{}, err
	}
	st := syncStore(s)
	var res ReconcileResult
	var errs []error
	for _, fp := range openPulls {
		if fp.State != "open" {
			continue
		}
		res.Checked++
		var ghNum int64
		if link, found, err := st.SyncLinkByFactory(ctx, owner, repo, syncKindPR, fp.Number); err == nil && found && link.GitHubID > 0 {
			ghNum = link.GitHubID
		} else if m, ok := parseSyncMarker(fp.Body); ok && m.GH > 0 {
			ghNum = m.GH
		} else if n, ok := gitHubNumberFromTitle(fp.Title); ok {
			ghNum = n
		}
		if ghNum <= 0 {
			continue
		}
		var ghPR struct {
			State  string `json:"state"`
			Merged bool   `json:"merged"`
		}
		path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), ghNum)
		if err := githubGet(ctx, tok, path, &ghPR); err != nil {
			errs = append(errs, fmt.Errorf("read github %s/%s#%d: %w", owner, repo, ghNum, err))
			continue
		}
		if ghPR.Merged || strings.EqualFold(ghPR.State, "closed") {
			res.Stale = append(res.Stale, fp.Number)
			if dryRun {
				continue
			}
			if err := fc.Withdraw(ctx, owner, repo, fp.Number); err != nil {
				errs = append(errs, fmt.Errorf("close factory %s/%s#%d: %w", owner, repo, fp.Number, err))
				continue
			}
			res.Closed = append(res.Closed, fp.Number)
			_ = st.UpsertSyncLink(ctx, ForgeSyncLink{
				Owner: owner, Repo: repo, Kind: syncKindPR,
				GitHubID: ghNum, FactoryID: fp.Number,
				LastHash:   syncContentHash(syncKindPR, fp.Title, fp.Body, "closed", fp.Base, nil),
				LastOrigin: syncOriginGitHub,
				UpdatedAt:  time.Now().Unix(),
			})
		}
	}
	return res, errors.Join(errs...)
}
