// engine.go embeds the argo gitops-engine (github.com/hanzoai/deploy/
// gitops-engine, the fork's independently-importable submodule) in-process, so
// the cloud binary reconciles git → cluster the way the retired argocd
// application-controller did — three-way merge (server-side apply), scoped
// prune, drift-correction, health, sync status — with NO separate argocd
// process and NO redis. It is the write/reconcile half of /v1/deploy; the
// existing routes are the read/visualize half.
//
// The apply-set is scoped by a tracking LABEL (deploy.hanzo.ai/instance): the
// isManaged predicate that drives pruning returns true ONLY for live objects
// carrying THIS instance's label, so a prune can never delete an App CR (or any
// object) this plane did not create. This is the prune-safety boundary for the
// 60+ live App CRs — the exact property universe-crs enforced with prune:false,
// kept here and made explicit.
//
// Enablement is opt-in and fail-safe (DEPLOY_ENGINE_ENABLED, default off): the
// first deploy of this binary is inert for the reconcile path, so it ships
// dark and is turned on deliberately after the shadow proof — mirroring the
// operator's gate discipline and the argocd shadow-then-flip cutover.

package deploy

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-logr/logr"
	"hanzo.ai/cloud/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/hanzoai/cd/gitops-engine/pkg/cache"
	"github.com/hanzoai/cd/gitops-engine/pkg/engine"
	enginesync "github.com/hanzoai/cd/gitops-engine/pkg/sync"
	synccommon "github.com/hanzoai/cd/gitops-engine/pkg/sync/common"
	"github.com/hanzoai/cd/gitops-engine/pkg/utils/kube"
)

// engineTrackingLabel scopes an apply-set. Every object the engine declares
// carries deploy.hanzo.ai/instance (exact scoped ID in metadata.annotations and
// Kubernetes-label-safe form in metadata.labels); pruning only ever considers
// live objects belonging to THIS instance.
const engineTrackingLabel = "deploy.hanzo.ai/instance"

// engineFieldManager is the server-side-apply manager for git-sourced applies —
// distinct from the operator's own `hanzo-operator` manager, so a delivery apply
// is attributable and never silently fights a per-Kind reconcile.
const engineFieldManager = "hanzo-deploy"

// SourceSpec is one GitOps apply-set discovered from an apps.hanzo.ai/v1alpha1
// Application CR (or synthesized from the existing single-source defaults when
// no Application CRs exist). Each universe declares its own Application CRs and
// AppProject fences so hanzo, lux, and zoo manage strictly themselves with zero
// env-var sprawl.
type SourceSpec struct {
	Name              string
	CRNamespace       string
	Project           string
	Repo              string
	Ref               string
	Path              string
	Namespace         string
	Automated         bool
	Prune             bool
	SelfHeal          bool
	DirectoryRecurse  bool
	DirectoryInclude  string
	DirectoryExclude  string
	AllowedNamespaces []string
}

// Instance returns the scoped tracking ID for this source (`hanzo-cd:<name>`).
func (s SourceSpec) Instance() string {
	name := strings.TrimSpace(s.Name)
	if name == "" {
		name = engineInstance()
	}
	if strings.HasPrefix(name, "hanzo-cd:") {
		return name
	}
	return "hanzo-cd:" + name
}

// trackingLabelValue converts an instance ID (such as `hanzo-cd:universe-iam`)
// into a valid Kubernetes label value (alphanumerics, '-', '_', '.', <= 63 chars).
func trackingLabelValue(instance string) string {
	var b strings.Builder
	b.Grow(len(instance))
	for i := 0; i < len(instance); i++ {
		c := instance[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlnum || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	v := strings.Trim(b.String(), "-_.")
	if len(v) > 63 {
		v = strings.TrimRight(v[:63], "-_.")
	}
	return v
}

// watchNamespaces returns the informer namespace filter for this source.
// Empty/nil watches cluster-wide (required when AllowedNamespaces includes a
// wildcard such as `lux-*` or `*`).
func (s SourceSpec) watchNamespaces() []string {
	if len(s.AllowedNamespaces) == 0 {
		if s.Namespace != "" {
			return []string{s.Namespace}
		}
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, pat := range s.AllowedNamespaces {
		pat = strings.TrimSpace(pat)
		if pat == "" || strings.ContainsAny(pat, "*?[") {
			return nil
		}
		if !seen[pat] {
			seen[pat] = true
			out = append(out, pat)
		}
	}
	if s.Namespace != "" && !seen[s.Namespace] && s.allowsNamespace(s.Namespace) {
		out = append(out, s.Namespace)
	}
	sort.Strings(out)
	return out
}

// allowsNamespace reports whether ns is permitted by this source's AppProject
// destination fence. An empty AllowedNamespaces list imposes no extra fence.
func (s SourceSpec) allowsNamespace(ns string) bool {
	if len(s.AllowedNamespaces) == 0 {
		return true
	}
	for _, pat := range s.AllowedNamespaces {
		if matchGlob(pat, ns) {
			return true
		}
	}
	return false
}

// dirFilter returns the manifest file filter declared on spec.source.directory.
func (s SourceSpec) dirFilter() dirFilter {
	return dirFilter{
		recurse: s.DirectoryRecurse,
		include: s.DirectoryInclude,
		exclude: s.DirectoryExclude,
	}
}

// projectFence holds the local-cluster repo & destination bounds of one AppProject.
type projectFence struct {
	sourceRepos  []string
	destinations []string
}

func (p projectFence) allowsRepo(repoURL string) bool {
	if len(p.sourceRepos) == 0 {
		return true
	}
	want := normalizeRepoKey(repoURL)
	for _, allowed := range p.sourceRepos {
		allowed = strings.TrimSpace(allowed)
		if allowed == "*" {
			return true
		}
		if matchGlob(allowed, repoURL) || normalizeRepoKey(allowed) == want {
			return true
		}
	}
	return false
}

// discoverSources lists local-cluster apps.hanzo.ai/v1alpha1 Application CRs
// and resolves each one against its AppProject fence.
// Returns (sources, crdInstalled, err). When the Application CRD is absent,
// crdInstalled is false and err is nil.
func discoverSources(ctx context.Context, dyn dynamic.Interface) ([]SourceSpec, bool, error) {
	if dyn == nil {
		return nil, false, nil
	}
	list, err := dyn.Resource(k8s.CDApplications).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	fences := loadProjectFences(ctx, dyn)
	sources := make([]SourceSpec, 0, len(list.Items))
	for i := range list.Items {
		spec, ok := sourceSpecFromCR(&list.Items[i], fences)
		if !ok {
			continue
		}
		sources = append(sources, spec)
	}
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].Name != sources[j].Name {
			return sources[i].Name < sources[j].Name
		}
		return sources[i].CRNamespace < sources[j].CRNamespace
	})
	return sources, true, nil
}

func loadProjectFences(ctx context.Context, dyn dynamic.Interface) map[string]projectFence {
	list, err := dyn.Resource(k8s.CDAppProjects).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	fences := make(map[string]projectFence, len(list.Items))
	for i := range list.Items {
		obj := list.Items[i].Object
		var pf projectFence
		if repos, _, _ := unstructured.NestedStringSlice(obj, "spec", "sourceRepos"); len(repos) > 0 {
			pf.sourceRepos = repos
		}
		if dests, _, _ := unstructured.NestedSlice(obj, "spec", "destinations"); len(dests) > 0 {
			for _, raw := range dests {
				dm, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				srv, _, _ := unstructured.NestedString(dm, "server")
				if !isLocalClusterServer(srv) && srv != "*" {
					continue
				}
				if ns, _, _ := unstructured.NestedString(dm, "namespace"); ns != "" {
					pf.destinations = append(pf.destinations, ns)
				}
			}
		}
		fences[list.Items[i].GetName()] = pf
	}
	return fences
}

func isLocalClusterServer(srv string) bool {
	s := strings.TrimSpace(srv)
	return s == "" || s == inClusterServer || s == inClusterName
}

// sourceSpecFromCR extracts one local-cluster SourceSpec from an Application CR.
// Returns (_, false) for remote-cluster Applications, Applications without a
// git repoURL, or Applications refused by their AppProject sourceRepos fence.
func sourceSpecFromCR(cr *unstructured.Unstructured, fences map[string]projectFence) (SourceSpec, bool) {
	if cr == nil {
		return SourceSpec{}, false
	}
	obj := cr.Object
	str := func(fields ...string) string { v, _, _ := unstructured.NestedString(obj, fields...); return v }
	bl := func(fields ...string) bool { v, _, _ := unstructured.NestedBool(obj, fields...); return v }

	if !isLocalClusterServer(str("spec", "destination", "server")) {
		return SourceSpec{}, false
	}
	repo := strings.TrimSpace(str("spec", "source", "repoURL"))
	if repo == "" {
		return SourceSpec{}, false
	}
	project := strings.TrimSpace(str("spec", "project"))
	var allowedNS []string
	if project != "" && fences != nil {
		if pf, ok := fences[project]; ok {
			if !pf.allowsRepo(repo) {
				return SourceSpec{}, false
			}
			allowedNS = append(allowedNS, pf.destinations...)
		}
	}
	ref := strings.TrimSpace(str("spec", "source", "targetRevision"))
	if ref == "" {
		ref = "main"
	}
	ns := strings.TrimSpace(str("spec", "destination", "namespace"))
	if ns == "" {
		ns = engineDefaultNS()
	}
	automated, hasAutomated, _ := unstructured.NestedMap(obj, "spec", "syncPolicy", "automated")
	isAuto := hasAutomated && automated != nil

	// Default directory.recurse to true when absent so nested manifests are never
	// silently dropped; respect explicit recurse:false (e.g. application-cloud).
	recurse := true
	if r, found, _ := unstructured.NestedBool(obj, "spec", "source", "directory", "recurse"); found {
		recurse = r
	}

	return SourceSpec{
		Name:              cr.GetName(),
		CRNamespace:       cr.GetNamespace(),
		Project:           project,
		Repo:              repo,
		Ref:               ref,
		Path:              strings.TrimSpace(str("spec", "source", "path")),
		Namespace:         ns,
		Automated:         isAuto,
		Prune:             isAuto && bl("spec", "syncPolicy", "automated", "prune"),
		SelfHeal:          isAuto && bl("spec", "syncPolicy", "automated", "selfHeal"),
		DirectoryRecurse:  recurse,
		DirectoryInclude:  strings.TrimSpace(str("spec", "source", "directory", "include")),
		DirectoryExclude:  strings.TrimSpace(str("spec", "source", "directory", "exclude")),
		AllowedNamespaces: allowedNS,
	}, true
}

// normalizeRepoKey canonicalizes any git repository URL or org/repo slug to a
// lowercase `owner/repo` key so SSH, HTTPS, and bare forge references match
// identically on push triggers and AppProject checks.
func normalizeRepoKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			s = u.Path
		}
	} else if idx := strings.IndexByte(s, ':'); idx > 0 && strings.Contains(s[:idx], "@") {
		// SCP-style git@host:owner/repo.git
		s = s[idx+1:]
	}
	s = strings.Trim(s, "/")
	s = strings.TrimPrefix(s, "v1/git/")
	s = strings.TrimSuffix(s, ".git")
	return strings.ToLower(strings.Trim(s, "/"))
}

// normalizeBranch trims any refs/heads/ prefix so branch names compare cleanly.
func normalizeBranch(ref string) string {
	s := strings.TrimSpace(ref)
	return strings.TrimPrefix(s, "refs/heads/")
}

// matchGlob matches s against pattern (supporting '*' and '?' via path.Match).
func matchGlob(pattern, s string) bool {
	if pattern == "*" {
		return true
	}
	ok, err := path.Match(pattern, s)
	return err == nil && ok
}

// engineResInfo is cached per live resource; `tracked` records whether the
// object carries THIS instance's tracking annotation/label (the prune predicate).
type engineResInfo struct{ tracked bool }

// reconciler embeds the argo gitops-engine over one apply-set (one git source,
// one tracking-label instance) across a fixed set of namespaces.
type reconciler struct {
	instance   string
	namespaces []string
	log        logr.Logger
	cache      cache.ClusterCache
	engine     engine.GitOpsEngine
}

// newReconciler builds an engine-backed reconciler. `namespaces` is the platform
// tier the engine watches (empty = all); `instance` tags this apply-set.
func newReconciler(cfg *rest.Config, namespaces []string, instance string, log logr.Logger) *reconciler {
	labelVal := trackingLabelValue(instance)
	cc := cache.NewClusterCache(cfg,
		cache.SetNamespaces(namespaces),
		cache.SetLogr(log),
		cache.SetPopulateResourceInfoHandler(func(un *unstructured.Unstructured, _ bool) (any, bool) {
			if ann := un.GetAnnotations()[engineTrackingLabel]; ann != "" {
				return &engineResInfo{tracked: ann == instance}, true
			}
			v := un.GetLabels()[engineTrackingLabel]
			return &engineResInfo{tracked: v == instance || (labelVal != "" && v == labelVal)}, v != ""
		}),
	)
	return &reconciler{
		instance:   instance,
		namespaces: namespaces,
		log:        log,
		cache:      cc,
		engine:     engine.NewEngine(cfg, cc, engine.WithLogr(log)),
	}
}

// run starts the cluster informer cache; the returned StopFunc tears it down.
func (r *reconciler) run() (engine.StopFunc, error) { return r.engine.Run() }

// stamp puts the tracking annotation (exact scoped ID) and Kubernetes-valid
// tracking label on every desired object so an applied object is cached as
// managed by THIS instance.
func (r *reconciler) stamp(objs []*unstructured.Unstructured) {
	labelVal := trackingLabelValue(r.instance)
	for _, o := range objs {
		ann := o.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		ann[engineTrackingLabel] = r.instance
		o.SetAnnotations(ann)

		l := o.GetLabels()
		if l == nil {
			l = map[string]string{}
		}
		l[engineTrackingLabel] = labelVal
		o.SetLabels(l)
	}
}

// PruneFuse bounds how much a single reconcile may delete — the circuit breaker
// against a silent empty/partial render sweeping the fleet. Both limits are
// checked; either one trips the fuse. Zero disables that check.
type PruneFuse struct {
	MaxDeletions int     // absolute cap on objects pruned in one reconcile
	MaxRatio     float64 // cap as a fraction of the managed set (0..1)
}

// isProtectedKind is the data-anchor exclusion: PersistentVolumeClaim (delete =
// irreversible data loss) and KMSSecret (kms.hanzo.ai) are NEVER prune
// candidates, even when absent from the desired set. They are still applied
// (target side); they are only removed from the prune decision.
func isProtectedKind(group, kind string) bool {
	if group == "" && kind == "PersistentVolumeClaim" {
		return true
	}
	if kind == "KMSSecret" {
		return true
	}
	return false
}

// isPruneProtected reports whether a live cluster object is unconditionally
// excluded from pruning, even when carrying this instance's tracking label and
// absent from a partial render:
//   - data anchors: core PersistentVolumeClaim and KMSSecret
//   - self-update protection: Deployment/hanzo-cloud (any namespace) so the
//     embedded /cloud reconciler can never delete itself on a partial render
//   - cluster core: every object in kube-system and the kube-system Namespace
func isPruneProtected(k kube.ResourceKey) bool {
	if isProtectedKind(k.Group, k.Kind) {
		return true
	}
	if k.Namespace == "kube-system" {
		return true
	}
	if k.Group == "" && k.Kind == "Namespace" && k.Name == "kube-system" {
		return true
	}
	if (k.Group == "apps" || k.Group == "") && k.Kind == "Deployment" && k.Name == "hanzo-cloud" {
		return true
	}
	return false
}

// managed is the prune predicate: an object is a prune candidate only if it
// carries THIS instance's tracking label AND is not protected by the data-anchor
// or self-update guard.
func (r *reconciler) managed(res *cache.Resource) bool {
	ri, ok := res.Info.(*engineResInfo)
	if !ok || !ri.tracked {
		return false
	}
	return !isPruneProtected(res.ResourceKey())
}

// validateAllowedNamespaces verifies that every namespaced object in target
// falls within spec.AllowedNamespaces (when the source's AppProject declares a
// destination fence). Cluster-scoped objects (Namespace, ClusterRole, etc.)
// carry no namespace unless explicitly set.
func validateAllowedNamespaces(spec SourceSpec, target []*unstructured.Unstructured) error {
	if len(spec.AllowedNamespaces) == 0 {
		return nil
	}
	for _, obj := range target {
		ns := obj.GetNamespace()
		if ns == "" {
			// Cluster-scoped kinds (Namespace, CustomResourceDefinition, ClusterRole,
			// ClusterRoleBinding, PriorityClass, IngressClass) have no namespace.
			switch obj.GetKind() {
			case "Namespace", "CustomResourceDefinition", "ClusterRole", "ClusterRoleBinding",
				"PriorityClass", "IngressClass", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding":
				continue
			}
			ns = spec.Namespace
		}
		if ns != "" && !spec.allowsNamespace(ns) {
			return fmt.Errorf("namespace fence: %s %s/%s is outside allowed namespaces %v for source %q",
				obj.GetKind(), ns, obj.GetName(), spec.AllowedNamespaces, spec.Name)
		}
	}
	return nil
}

// reconcile syncs `target` → cluster at `revision`. With prune, a live object
// carrying THIS instance's tracking label but absent from `target` is deleted —
// UNLESS it is protected (PVC/KMSSecret/Deployment hanzo-cloud/kube-system) or
// the PruneFuse trips. An UNTRACKED object is never touched.
//
// Prune safety (RED HIGH-1), all enforced here:
//   - refuse an EMPTY desired set (a silent target=[] would sweep everything);
//   - pre-flight DRY-RUN sizes the prune set before any deletion;
//   - the PruneFuse caps the prune set by count and by ratio;
//   - protected objects (data anchors, Deployment/hanzo-cloud, kube-system) are
//     excluded from prune entirely.
func (r *reconciler) reconcile(ctx context.Context, target []*unstructured.Unstructured, revision, defaultNS string, prune bool, fuse PruneFuse) ([]synccommon.ResourceSyncResult, error) {
	// (i) Never reconcile nothing — an empty render must not delete the fleet.
	if len(target) == 0 {
		return nil, fmt.Errorf("prune fuse: refusing to reconcile an empty desired set (render produced 0 objects)")
	}
	r.stamp(target)

	if prune {
		// (ii)/(iii) Size the prune set with a dry-run BEFORE any deletion, then
		// apply the fuse. A partial render that would prune most of the fleet is
		// refused here, before a single object is removed.
		dry, err := r.engine.Sync(ctx, target, r.managed, revision, defaultNS,
			enginesync.WithOperationSettings(true /*dryRun*/, true /*prune*/, false, false),
			enginesync.WithLogr(r.log))
		if err != nil {
			return nil, fmt.Errorf("prune fuse dry-run: %w", err)
		}
		if err := checkPruneFuse(dry, fuse); err != nil {
			return nil, err
		}
	}

	return r.engine.Sync(ctx, target, r.managed, revision, defaultNS,
		enginesync.WithPrune(prune),
		enginesync.WithPruneConfirmed(prune), // prune only after the fuse above confirms it
		enginesync.WithServerSideApply(true),
		enginesync.WithServerSideApplyManager(engineFieldManager),
		enginesync.WithLogr(r.log),
	)
}

// checkPruneFuse enforces MaxDeletions and MaxRatio against dry-run sync results.
func checkPruneFuse(dry []synccommon.ResourceSyncResult, fuse PruneFuse) error {
	pruneN, managedN := 0, 0
	for _, rr := range dry {
		managedN++
		if rr.Status == synccommon.ResultCodePruned {
			pruneN++
		}
	}
	if fuse.MaxDeletions > 0 && pruneN > fuse.MaxDeletions {
		return fmt.Errorf("prune fuse tripped: reconcile would prune %d object(s) (> max %d); refusing — fix the git source or raise DEPLOY_ENGINE_PRUNE_MAX", pruneN, fuse.MaxDeletions)
	}
	if fuse.MaxRatio > 0 && managedN > 0 && float64(pruneN)/float64(managedN) > fuse.MaxRatio {
		return fmt.Errorf("prune fuse tripped: reconcile would prune %d/%d managed (> %.0f%%); refusing", pruneN, managedN, fuse.MaxRatio*100)
	}
	return nil
}

// dirFilter mirrors Application spec.source.directory.{recurse,include,exclude}.
type dirFilter struct {
	recurse bool
	include string
	exclude string
}

func (f dirFilter) accepts(relPath string) bool {
	rel := filepath.ToSlash(strings.TrimPrefix(relPath, "./"))
	if !f.recurse && strings.Contains(rel, "/") {
		return false
	}
	base := path.Base(rel)
	if f.include != "" && !matchBraceGlob(f.include, rel, base) {
		return false
	}
	if f.exclude != "" && matchBraceGlob(f.exclude, rel, base) {
		return false
	}
	return true
}

// matchBraceGlob supports Argo/Hanzo CD's `{a.yaml,b.yaml}` brace syntax as well
// as standard glob patterns matched against either relative path or basename.
func matchBraceGlob(expr, rel, base string) bool {
	for _, pat := range expandBraces(expr) {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		if matchGlob(pat, rel) || matchGlob(pat, base) {
			return true
		}
	}
	return false
}

func expandBraces(expr string) []string {
	open := strings.IndexByte(expr, '{')
	closeIdx := strings.IndexByte(expr, '}')
	if open < 0 || closeIdx < open {
		return []string{expr}
	}
	prefix := expr[:open]
	suffix := expr[closeIdx+1:]
	parts := strings.Split(expr[open+1:closeIdx], ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, prefix+strings.TrimSpace(p)+suffix)
	}
	return out
}

// gitSource is the desired-state source: a shallow clone of repo@ref, from which
// `path` is rendered into the manifest set. It shells the `git` CLI — the same
// mechanism clients/git and the operator use — so there is ONE git strategy and
// no vendored transport. The revision is the cloned HEAD sha.
type gitSource struct {
	repo   string // URL or local path
	ref    string // branch/tag/sha
	path   string // repo-relative dir of CR manifests
	filter dirFilter
}

// render shallow-clones and parses the source into (objects, revision). The
// clone dir is removed before return.
func (g gitSource) render(ctx context.Context) ([]*unstructured.Unstructured, string, error) {
	dir, err := os.MkdirTemp("", "deploy-src-")
	if err != nil {
		return nil, "", fmt.Errorf("workdir: %w", err)
	}
	defer os.RemoveAll(dir)

	clone := exec.CommandContext(ctx, "git", "clone", "--depth", "1", "--single-branch", "--branch", g.ref, g.repo, dir)
	clone.Env = hardenedGitEnv()
	if out, err := clone.CombinedOutput(); err != nil {
		return nil, "", fmt.Errorf("git clone: %v: %s", err, strings.TrimSpace(string(out)))
	}

	rev := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--short", "HEAD")
	rev.Env = hardenedGitEnv()
	revBytes, err := rev.Output()
	if err != nil {
		return nil, "", fmt.Errorf("git rev-parse: %w", err)
	}
	revision := strings.TrimSpace(string(revBytes))

	objs, err := parseManifestDirFiltered(filepath.Join(dir, g.path), g.filter)
	if err != nil {
		return nil, "", err
	}
	return objs, revision, nil
}

// parseManifestDir walks dir RECURSIVELY and splits every *.yaml/*.yml/*.json
// into typed objects, skipping kustomization inputs.
func parseManifestDir(dir string) ([]*unstructured.Unstructured, error) {
	return parseManifestDirFiltered(dir, dirFilter{recurse: true})
}

// parseManifestDirFiltered walks dir with the Application's directory filter.
func parseManifestDirFiltered(dir string, f dirFilter) ([]*unstructured.Unstructured, error) {
	var objs []*unstructured.Unstructured
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && !f.recurse {
				return filepath.SkipDir
			}
			return nil
		}
		if !isManifestPath(p) {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if !f.accepts(rel) {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read %s: %w", p, err)
		}
		items, err := parseManifest(p, data)
		if err != nil {
			return err
		}
		objs = append(objs, items...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk manifest dir %s: %w", dir, err)
	}
	return objs, nil
}

// isManifestPath reports whether a file is part of a desired set. Kustomize
// inputs are skipped because they are ingredients, not objects — applying one
// would declare a Kustomization the cluster has no controller for.
//
// Shared by BOTH sources. What counts as a manifest decides what a prune sees
// as absent, so the clone path and the tree path must answer it identically or
// the same commit means two different desired sets.
func isManifestPath(p string) bool {
	name := filepath.Base(p)
	if name == "kustomization.yaml" || name == "kustomization.yml" {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".yaml", ".yml", ".json":
		return true
	}
	return false
}

// parseManifest splits one file into typed objects, naming the file on failure —
// a parse error deep in a fleet is only actionable if it says which file.
func parseManifest(p string, data []byte) ([]*unstructured.Unstructured, error) {
	items, err := kube.SplitYAML(data)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", p, err)
	}
	return items, nil
}

// hardenedGitEnv is the minimal git environment: no interactive prompt, no
// ambient user/system config. Preserves GIT_SSH_COMMAND only when explicitly
// supplied by the container so in-cluster SSH deploy keys work.
func hardenedGitEnv() []string {
	env := []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"HOME=" + os.TempDir(),
		"PATH=" + os.Getenv("PATH"),
	}
	if sshCmd := os.Getenv("GIT_SSH_COMMAND"); sshCmd != "" {
		env = append(env, "GIT_SSH_COMMAND="+sshCmd)
	}
	return env
}
