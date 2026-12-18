// declare.go — the DECLARATION plane. An app IS a values file in universe.
//
// cd.hanzo.ai does not watch a registry and it does not take an API call. The
// `fleet` ApplicationSet (universe `infra/k8s/hanzo-cd/applicationset-fleet.yaml`)
// runs a git generator over `charts/app/values/*/*.yaml` on main, and every file
// it matches becomes one Application rendering the shared `charts/app` chart.
// So there is exactly one way to deploy: write a values file. This file is that
// write, expressed as a Go client the /v1/platform surface can call.
//
// ── what the path decides, and why the caller never names it ─────────────────
//
// The generator derives FOUR facts from the file's own path and NOTHING from its
// contents: the Application name (`<dir>-<file>`), the destination namespace
// (`<dir>`), the Helm release name (`<file>`), and — load-bearing — the AppProject
// the sync is admitted under.
//
// AN ORG IS ITS NAME. The values directory, the destination namespace, the
// AppProject and the org are ONE STRING and it is the org's own name, unadorned:
// `charts/app/values/<org>/<app>.yaml` lands in namespace `<org>` under
// AppProject `<org>`, and `<org>` is exactly the key IAM puts in the `owner`
// claim. One value, four roles, nothing prefixed onto it.
//
// The platform's own fence (`hanzo-platform`) admits destination namespace `*`
// and cluster-scoped ClusterRole/ClusterRoleBinding; an org's own fence admits
// ONE namespace, no cluster scope, six harmless kinds. A caller who could name
// its own directory could name its own fence — so the directory is DERIVED from
// the verified principal and is not a field of any request.
//
// WHAT REPLACED THE PREFIX. A `tenant-` prefix used to partition customer
// directories from every other namespace in the cluster. Dropping it puts both in
// ONE name space, and namespace.Sanitize is the identity on a clean label — so an
// org named `kube-system` would otherwise resolve to the real `kube-system`.
// RESERVATION is what holds that line now (reserved, below): the platform's own
// namespace family is refused to every caller but a SuperAdmin, on READ and on
// WRITE, through one predicate. A prefix is a weaker control anyway — it was a
// naming convention doing a policy's job.
//
// ── create renders, update moves one scalar ─────────────────────────────────
//
// These files carry the reasoning for every value in them, so pin.go refuses a
// YAML round-trip and rewrites the tag scalar where it sits. That rule holds
// here: CREATE renders a fresh file (there is nothing to preserve yet), UPDATE
// reuses pinFile.setTag and touches one line. An update that would have to change
// anything else is REFUSED and names the file, rather than reflowing a
// hand-maintained declaration into whatever a marshaller emits.
//
// Reading is different and uses a real parser: reading cannot reflow anything,
// and a hand-rolled scanner over a union-typed `ingress.hosts` is how an
// inventory quietly goes half-empty.
//
// ── a branch is not a deploy ────────────────────────────────────────────────
//
// The generator reads `main`. A declaration pushed to a branch is therefore
// INERT: no Application is generated, nothing syncs, nothing runs. That is the
// default mode, and it is what makes this endpoint safe to expose — the
// deliberate act that deploys is a human merging the pull request, by which time
// the build that produced the tag has either landed or not.
//
// Committing straight to main is the other mode and it proves the image is
// pullable first (imagePullable, pin.go's probe), because a declaration naming an
// image the registry cannot serve is an ImagePullBackOff with no rollback path.

package platform

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"text/template"
	"time"

	sprig "github.com/Masterminds/sprig/v3"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kube"
	"gopkg.in/yaml.v3"
	syaml "sigs.k8s.io/yaml"
)

const (
	// declarePrefix is the ONE directory the inventory lives under, relative to
	// the repository root. Stated once; every path here is built from it.
	declarePrefix = "charts/app/values"

	// declareBranchPrefix namespaces every branch this client pushes. Nothing else
	// writes refs under it, so a reviewer reading `git branch -r` can tell an
	// API-authored declaration from a human one without opening the diff.
	declareBranchPrefix = "deploy"

	// declareDeadline bounds one whole declaration — clone, edit, push. The
	// handler's request context bounds it further; this is the ceiling for the
	// detached case.
	declareDeadline = 5 * time.Minute

	// inventoryTTL is how long a read of the inventory is reused. The inventory
	// changes when someone deploys, which is human-paced, and the alternative is
	// a shallow clone of a 200 MB repository per dashboard poll.
	inventoryTTL = 30 * time.Second

	// declarePullSecret is the registry credential every hanzo-tier workload
	// already names. A declaration that omits it renders a pod that cannot pull
	// from a private repository.
	declarePullSecret = "ghcr-secret"

	// declareIssuer is the cert-manager ClusterIssuer the fleet's public hosts
	// are issued by (papers.yaml, www.yaml and every other ingress-bearing file).
	declareIssuer = "letsencrypt-prod-cf"

	// declarePort is the container port a built app is assumed to listen on, and
	// the port the Service publishes on 80. It is a DEFAULT, overridable per
	// declaration, not a constraint.
	declarePort = 3000
)

// ── the value ────────────────────────────────────────────────────────────────

// Declaration is one app as the fleet declares it — the file, and the four facts
// the generator derives from where it sits. Everything here is READ from git; a
// Declaration never carries a running state, because "declared" and "running" are
// different questions and a board that blends them cannot report drift.
type Declaration struct {
	Name string `json:"name"` // the Helm release name — the file's basename
	// Org is the owner. It is ALSO the values directory and the destination
	// namespace, because those are one value under one name — see the header.
	Org string `json:"org"`
	// Application is the CD Application name the generator mints from the path —
	// the directory joined to the file name, less any words the two share
	// (applicationName). It is how cd.hanzo.ai names the app.
	Application string `json:"application"`
	// Project is the AppProject the sync is admitted under, derived from the
	// directory exactly as the ApplicationSet derives it. It differs from Org
	// for a reserved directory, which syncs under the platform fence.
	Project string `json:"project"`
	// Path is the file, relative to the repository root.
	Path string `json:"path"`

	// PartOf is the platform project this app belongs to: the values file's own
	// `partOf` key, which the chart also stamps on every object it renders as
	// app.kubernetes.io/part-of. It is the ONE declaration of membership — there is
	// no project table — and "" means the file names none.
	PartOf string `json:"partOf"`
	// Component is the app's role within its project (`component`), "" when unnamed.
	Component string `json:"component,omitempty"`

	Repository string   `json:"repository,omitempty"` // image.repository
	Tag        string   `json:"tag,omitempty"`        // image.tag
	Digest     string   `json:"digest,omitempty"`     // image.digest — wins over tag
	Hosts      []string `json:"hosts"`                // ingress.hosts, both shapes flattened
	Replicas   int      `json:"replicas,omitempty"`
	// Env is the declared container environment, as the chart's list of
	// {name,value}. It is read back so a re-declare of an identical body is a
	// no-op rather than a refusal — idempotency is what makes a retry safe.
	Env []declareEnv `json:"env,omitempty"`
	// Secrets are the KMS coordinates the app reads — kmsSecrets and secrets.paths
	// — as paths and key names. A values file never carries a secret value, so
	// neither does this.
	Secrets []SecretRef `json:"secrets"`
	// Automated is cd.automated: false means the Application reports drift and
	// NOTHING moves. It is off by default for a new file on purpose.
	Automated bool `json:"automated"`

	// replicasSet is whether the file states replicas at all; absent, the chart
	// runs one.
	replicasSet bool
	// selector is the label set the chart selects this app's pods by: the file's
	// selectorLabels, else app.kubernetes.io/{name,instance} = its object name.
	// It is how a running pod is matched back to its declaration.
	selector map[string]string
}

// SecretRef is one KMS coordinate a declaration reads: where the values live and
// which keys, never what they are.
type SecretRef struct {
	// Project is the KMS project slug the path lives in.
	Project string `json:"project"`
	// Env is the KMS environment slug.
	Env string `json:"env"`
	// Path is the secret path, always absolute.
	Path string `json:"path"`
	// Keys are the names read from the path; empty means the whole path.
	Keys []string `json:"keys,omitempty"`
}

// declareSpec is a declaration about to be written. Every field is resolved —
// the handler derives Org, Repository and Hosts before constructing one,
// so nothing here is still a caller's opinion.
type declareSpec struct {
	Name string
	Org  string
	// PartOf is the project the app belongs to, written as the file's `partOf`.
	PartOf     string
	Repository string
	Tag        string
	Hosts      []string
	Env        []declareEnv
	// SecretKeys are the env names whose values are SEALED IN KMS and referenced
	// from the file, never carried in it. Sorted, so the render is byte-stable.
	SecretKeys []string
	// Public is the set of names the CALLER explicitly declared public, recorded
	// independently of Env.
	//
	// It is not derived from Env, and that is the point. An audit that asks "is
	// this key in Env?" of a document rendered FROM Env answers yes by
	// construction — a tautology wearing the shape of a check, which is how the
	// previous byte guard came to share its single point of failure with the
	// split it was meant to backstop. This is the caller's assertion, carried
	// alongside, so a value that reaches the render by any path the caller did
	// not authorise is caught.
	Public   []string
	Port     int
	Replicas int
	// Automated is written as cd.automated. A branch declaration carries it
	// truthfully — the file is what will be merged — but nothing acts on it until
	// the merge lands on main.
	Automated bool
	// Origin is the git URL the image was built from, recorded in the file's
	// header so a reader can get from the declaration back to the source.
	Origin string
	// Building says Tag names the build THIS call launched, so the image does
	// not exist yet: a commit writes main without the pull proof and CD's pull
	// retries until the build lands (declareApp says what that trades).
	Building bool
}

// declareEnv is one environment entry, in the chart's shape: a LIST of
// {name,value}, never a map. The schema sets additionalProperties:false, so a
// third key fails the render rather than being ignored.
type declareEnv struct {
	Name  string `json:"name" yaml:"name"`
	Value string `json:"value" yaml:"value"`
	// Public marks a value that may be WRITTEN INTO GIT. Absent, it is false,
	// and the value is sealed into KMS and referenced.
	//
	// ★ THE DEFAULT IS SECRET, AND THE POLARITY IS THE WHOLE DESIGN. This lane's
	// output is a commit in a repository replicated to every clone, so a value
	// written there stays there. Sealing by default means the worst outcome of a
	// wrong guess is a config value an operator reads back from KMS rather than
	// from git, and nothing sensitive ever depends on recognising its shape.
	//
	// It is also the only rule that needs no list: a password, a kubeconfig or an
	// MFA seed is sealed whatever it looks like, because only an explicit public
	// mark writes a value into git.
	Public bool `json:"public,omitempty" yaml:"-"`
}

// platformProject is the fence the PLATFORM's own directories sync under. It
// admits destination namespace `*` and cluster-scoped RBAC, which is why nothing
// but a reserved directory may ever name it.
const platformProject = "hanzo-platform"

// declareProject mirrors the ApplicationSet's own derivation, so the record this
// API returns and the fence the cluster applies cannot disagree. A reserved
// directory is the platform's and syncs under the platform fence; every other
// directory is an org's own and syncs under a fence of its own name.
//
// ⚠ THIS IS THE HALF THAT LIVES IN ANOTHER REPOSITORY, so it is VERIFIED rather
// than assumed — see checkFence, which reads the live template out of the clone
// this client already makes and refuses to write main while the two disagree.
func declareProject(dir string) string {
	if reserved(dir) {
		return platformProject
	}
	return dir
}

// reservedNames is the platform's own namespace family: the directories a
// customer org may never be, because something else already answers to them.
//
// It is a LIST because it is a policy, and a policy you cannot read is a policy
// nobody can check. Three sources, and no fourth:
//
//   - Kubernetes' own namespaces, plus the `kube-` family covered structurally
//     below. An org here would deploy into the control plane.
//   - The delivery and infrastructure planes this cluster runs. `hanzo-cd` is
//     where the Applications themselves live; an org there could write its own.
//   - The brands, and `admin` — the reserved SuperAdmin org (HIP-0519). These
//     are ours by identity, not merely by occupancy.
//
// The platform's per-service directories that already exist (collab, enso, team,
// zen, integrations, kserve, extract-svc) are covered by the same rule for the
// same reason: something already answers there.
var reservedNames = map[string]bool{
	// Kubernetes' own
	"default": true, "kube-system": true, "kube-public": true, "kube-node-lease": true,
	// delivery + infrastructure planes
	"hanzo-cd": true, "hanzo-build": true, "cert-manager": true, "ingress": true,
	"ingress-nginx": true, "monitoring": true, "scheduling": true, "kserve": true,
	"knative-serving": true, "istio-system": true, "cattle-system": true,
	// the platform's own service directories, as the inventory holds them today
	"collab": true, "enso": true, "extract-svc": true, "integrations": true,
	"team": true, "zen": true, "team-go": true, "preview": true, "registry": true,
	// other namespaces universe declares on these clusters. Reservation is a
	// STATIC list because it must answer before any cluster is reached — a
	// derivation from the LIVE namespace set would be the stronger rule, but it
	// fails OPEN exactly when the apiserver is unreachable, which is the moment
	// it is most needed. Named here, it is wrong only by omission and never by
	// outage. See the follow-up note on reserved().
	"adnexus": true, "bootnode": true, "pars-mainnet": true, "pars": true,
	"zerocopy-app": true, "microvm-canary": true,
	// brands, and the reserved SuperAdmin org. osage is a brand before it is
	// an IAM org or a namespace: IAM founds an org for a signup from its
	// username, so the brand's name is held here rather than left to whoever
	// signs up as it first.
	"hanzo": true, "lux": true, "zoo": true, "osage": true, "admin": true,
}

// reserved reports whether a directory belongs to the platform rather than to a
// customer. It is ONE predicate and both the read and the write path ask it —
// two rules for one fact drift apart, and this one decides a fence.
//
// The families below are structural rather than listed: every environment of a
// brand (hanzo-testnet, hanzo-devnet, and any added later) and every namespace
// Kubernetes reserves for itself is the platform's, with no list to extend when
// one is added.
func platformOwned(dir string) bool {
	if reservedNames[dir] {
		return true
	}
	for _, family := range []string{"kube-", "hanzo-", "lux-", "zoo-", "pars-"} {
		if strings.HasPrefix(dir, family) {
			return true
		}
	}
	// `*-system` is the universal convention for an operator's own namespace
	// (kms-operator-system, nchain-system, operator-system, cert-manager-system,
	// and every operator SDK scaffold), so it is reserved as a SUFFIX rather than
	// enumerated — the next operator installed must not be claimable in the
	// window before someone remembers to add it.
	return strings.HasSuffix(dir, "-system")
}

// reserved reports whether a directory may NOT be claimed by an ordinary org.
// It is the WRITE question — "may this caller make this directory its own?" —
// and it is deliberately WIDER than platformOwned by exactly one family.
//
// ★ `tenant-` IS THE RENAME'S OWN SHADOW. Dropping the prefix from this API made
// `tenant-` an ordinary name, but the cluster's live fences are still spelled
// with it: universe infra/k8s/hanzo-cd/project-tenants.yaml declares AppProjects
// tenant-hanzo, tenant-lux, tenant-zoo, tenant-zen and tenant-maxpower, each
// admitting namespace `tenant-<org>`. Unreserved, an IAM org named
// `tenant-maxpower` is a clean label Sanitize passes through untouched, so it
// would claim the REAL maxpower tenant's namespace under maxpower's own fence.
// The prefix that used to BE the fence became a name a customer could claim.
//
// Reserved as a FAMILY, not as those five, so the next tenant onboarded under
// the legacy layout is not claimable in the window before someone extends a
// list. It stays until those namespaces are migrated onto the bare-org layout —
// a migration, not a rename, because it moves live workloads.
//
// `ml-` is the same shadow from apps/ml, which derives ml-<org> per org: an org
// slugged `ml-acme` would otherwise claim acme's ML namespace. kube.Derived names
// both families once, for every app that derives or reads them.
//
// A `tenant-<x>` directory is NOT platform-owned though, and that distinction is
// the whole reason these are two predicates: it belongs to org <x>, who must
// still be able to READ it. Conflating "nobody may claim this" with "nobody owns
// this" would have blanked every legacy tenant's own board — see owner.
func reserved(dir string) bool {
	return platformOwned(dir) || kube.Derived(dir)
}

// owner is the READ question: which org does a namespace BELONG to, or "" when
// it belongs to the platform and therefore to no customer.
//
// It decodes both layouts, because both are live: `<org>` is what this API
// writes, `tenant-<org>` is what the legacy fences still use. Reading it is one
// function so the delivery board and the fleet board cannot answer "whose is
// this?" two ways — which is exactly what they did, and it was a live privilege
// bug: the fleet board asked nsOrg, which maps the brand namespaces onto org
// "hanzo", so the ORG ADMIN of the brand org was handed the platform tier every
// tenant runs on. A per-org isAdmin is never platform-privileged (HIP-0519);
// platformOwned answering "" is what states that once, for both boards.
//
// A derived namespace (tenant-<org>, ml-<org>[--<project>]) belongs only to the org it was
// derived for, read by kube.Owner — the same rule the deploy console asks —
// never to an org that registered the namespace's own name as its slug.
func owner(ns string) string {
	if platformOwned(ns) {
		return ""
	}
	if kube.Derived(ns) {
		org, _ := kube.Owner(ns)
		return org
	}
	return ns
}

// ownerOn is owner for a namespace read off the cluster, where stamp holds each
// namespace's hanzo.ai/org label. A bare <org> namespace is that org's only when
// it carries the label cloud stamps on a namespace it creates, naming the same
// org. The name alone grants nothing: a platform namespace reservedNames has not
// caught up with carries no stamp, so an org that registered its name reads
// nothing there. An org's fence admits no cluster-scoped kind, so no org writes
// a Namespace label for itself.
func ownerOn(ns string, stamp map[string]string) string {
	o := owner(ns)
	if o != "" && o == ns && stamp[ns] != ns {
		return ""
	}
	return o
}

// declarePath is the ONE place a declaration's path is spelled.
//
// Both segments are checked by checkLoc before any path is built from them —
// never here, because a function that returns a string has nowhere to refuse.
func declarePath(org, name string) string {
	return declarePrefix + "/" + org + "/" + name + ".yaml"
}

// checkLoc holds the two path segments to the grammar the cluster holds them to
// anyway: a namespace is a DNS-1123 label and so is an app name.
//
// It is DEFENCE IN DEPTH and it is not redundant. The HTTP surface derives both
// from a validated principal (resolveOrg, declareName), so nothing a
// caller sends reaches here unchecked today — but every function in this file
// takes them as plain strings, filepath.Join CLEANS `..` out of a segment rather
// than refusing it, and a single future caller that forgets is a read or a write
// in another tenant's directory. The guard belongs where the path is built, so
// there is no way to build one without it.
func checkLoc(org, name string) error {
	if err := checkOrg(org); err != nil {
		return err
	}
	if !appNameRE.MatchString(name) {
		return fmt.Errorf("%q is not an app name: a declaration is a DNS-1123 label", name)
	}
	return nil
}

// checkOrg is checkLoc's directory half, for the reads that name no app.
func checkOrg(org string) error {
	if !appNameRE.MatchString(org) {
		return fmt.Errorf("%q is not an org: a values directory is a DNS-1123 label", org)
	}
	return nil
}

// declareBranch is the ref one declaration is pushed to. It carries the tag, so
// a re-declare of the SAME build is idempotent (the push is a no-op) and a new
// build never has to force anything: a fresh tag is a fresh ref.
func declareBranch(org, name, tag string) string {
	return declareBranchPrefix + "/" + org + "/" + name + "/" + tag
}

// ── rendering (pure) ─────────────────────────────────────────────────────────

// render emits the values file for a NEW declaration.
//
// It writes only keys `charts/app/values.schema.json` declares — the schema sets
// additionalProperties:false at the top level, so an invented key does not get
// ignored, it fails the Helm render and the Application never syncs. The output
// is deliberately the shape of the files a human already maintains (papers.yaml),
// because the next edit to this file will be a human's.
// publicSet is the caller's own assertion of what may be written in the clear.
func (d declareSpec) publicSet() map[string]bool {
	out := make(map[string]bool, len(d.Public))
	for _, n := range d.Public {
		out[n] = true
	}
	return out
}

func (d declareSpec) render() []byte {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	w("# %s — declared by platform.hanzo.ai.\n", d.Name)
	w("#\n")
	w("# This file IS the source of truth for this app: the `fleet` ApplicationSet\n")
	w("# renders charts/app against it, and the image.tag scalar below is what runs.\n")
	if d.Origin != "" {
		w("# Built from %s.\n", d.Origin)
	}
	w("# Edit it directly — nothing regenerates it.\n")

	// cd first, as the fleet's own files have it: it is the one key the
	// ApplicationSet (not the chart) reads, so it reads as a header.
	w("cd:\n")
	w("  automated: %t\n", d.Automated)
	// The project this app belongs to. The chart stamps it on every object as
	// app.kubernetes.io/part-of, and it is the one place membership is declared.
	// Quoted, because Helm reads values as YAML 1.1: an app or project named yes,
	// on, 123 or 0x10 would otherwise reach the chart as a bool or a number, and
	// the schema types partOf as a string.
	w("partOf: %s\n", yamlString(d.partOf()))

	if d.Replicas > 0 {
		w("replicas: %d\n", d.Replicas)
	}
	// ⚠ THE REFERENCE IS NOT PROVEN AGAINST A LIVE kms-operator, and a
	// secretKeyRef to a Secret that never arrives is a self-inflicted CrashLoop
	// with no rollback. What IS established:
	//
	//   - The leading slash is right. Eleven live values files in universe
	//     (iam, cloud, aml, chat, pkg, mirror, dataroom, studio, …) all use
	//     `secretsPath: /<path>`, and they are deployed and healthy. The chart
	//     schema requires it too. The operator lane's no-slash form
	//     (kmsSecretsPath) is the OUTLIER — flagged, not changed, because it is
	//     live and changing it blind would break working syncs.
	//   - Every live example is PLATFORM-tier, so a customer org's projectSlug
	//     resolving is the part still unverified.
	//
	// CONTAINMENT, which is why this ships: nothing from this lane can reach a
	// running pod yet. A declaration lands on a BRANCH, which the generator does
	// not read, and modeCommit is refused outright by checkFence until universe
	// carries the companion fence rule. Both gates must be opened deliberately by
	// a human, and the first merge is where this resolves or does not.
	//
	// SECRETS ARE REFERENCES, NEVER VALUES — the chart's own rule
	// (charts/app/templates/kmssecret.yaml), and the reason a values file is safe
	// to commit, publish and fork. A sealed key is named here and its material
	// lives in KMS; the operator syncs it into <app>-env and the container reads
	// it through secretKeyRef. Nothing below can carry credential material.
	if len(d.SecretKeys) > 0 {
		w("kmsSecrets:\n")
		w("- name: %s\n", managedSecretName(d.Name))
		w("  projectSlug: %s\n", d.Org)
		w("  secretsPath: /%s\n", kmsSecretsPath(d.Name))
		w("  secretName: %s\n", managedSecretName(d.Name))
		w("  keys:\n")
		for _, k := range d.SecretKeys {
			w("  - %s\n", k)
		}
	}
	if len(d.Env) > 0 || len(d.SecretKeys) > 0 {
		w("env:\n")
		for _, e := range d.Env {
			w("- name: %s\n", e.Name)
			// Quoted always. The chart quotes it again on render; an unquoted
			// value here would still be PARSED by YAML first, and a version like
			// 1.10 or an address like 0x53141 is not the string the caller meant.
			w("  value: %s\n", yamlString(e.Value))
		}
		for _, k := range d.SecretKeys {
			w("- name: %s\n", k)
			w("  valueFrom:\n    secretKeyRef:\n      name: %s\n      key: %s\n",
				managedSecretName(d.Name), k)
		}
	}
	w("resources:\n")
	w("  limits:\n    cpu: 500m\n    memory: 512Mi\n")
	w("  requests:\n    cpu: 100m\n    memory: 128Mi\n")
	w("imagePullSecrets:\n- name: %s\n", declarePullSecret)
	w("ports:\n")
	w("- containerPort: %d\n  name: http\n  servicePort: 80\n", d.Port)
	w("image:\n")
	w("  repository: %s\n", d.Repository)
	w("  tag: %s\n", d.Tag)
	w("  pullPolicy: IfNotPresent\n")
	if len(d.Hosts) > 0 {
		w("ingress:\n")
		w("  enabled: true\n")
		w("  hosts:\n")
		for _, h := range d.Hosts {
			w("  - %s\n", h)
		}
		w("  tls: true\n")
		w("  clusterIssuer: %s\n", declareIssuer)
	} else {
		w("ingress:\n  enabled: false\n")
	}
	return []byte(b.String())
}

// partOf is the project a new declaration is written into: the one it names, else
// a project of its own name.
func (d declareSpec) partOf() string { return cmp.Or(d.PartOf, d.Name) }

// yamlString quotes a scalar for YAML in the one form that needs no escaping
// table: single quotes, where the only special sequence is a doubled quote.
func yamlString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// helmString is the string Helm reads for a top-level key of a values file, and
// false when it reads that key as anything else or cannot read the file at all.
//
// Helm reads values with sigs.k8s.io/yaml, which is YAML 1.1: yes, on, true, 123,
// 0x10, 1e3 and null are not strings there, while the YAML 1.2 parser the rest of
// this file reads with calls most of them strings. Only Helm's reading renders.
func helmString(b []byte, key string) (string, bool) {
	var m map[string]any
	if err := syaml.Unmarshal(b, &m); err != nil {
		return "", false
	}
	s, ok := m[key].(string)
	return s, ok
}

// ── reading (a real parser, on purpose) ──────────────────────────────────────

// valuesDoc is the subset of a values file this plane reads back. Unknown keys
// are ignored on READ — the chart supports 65 of them and an inventory has no
// business failing because a service declares a sidecar.
type valuesDoc struct {
	CD struct {
		Automated bool `yaml:"automated"`
	} `yaml:"cd"`
	PartOf         string            `yaml:"partOf"`
	Component      string            `yaml:"component"`
	NameOverride   string            `yaml:"nameOverride"`
	SelectorLabels map[string]string `yaml:"selectorLabels"`
	Replicas       *int              `yaml:"replicas"`
	Env            []declareEnv      `yaml:"env"`
	Image          struct {
		Repository string `yaml:"repository"`
		Tag        string `yaml:"tag"`
		Digest     string `yaml:"digest"`
	} `yaml:"image"`
	Ingress struct {
		Enabled bool `yaml:"enabled"`
		// Hosts is a UNION in the schema: a bare hostname joins the one shared
		// Ingress, a map gets its own. Decoding into `any` and flattening is the
		// only total read of it — typing it as []string silently drops every
		// map-shaped host, and those are the wildcard and multi-backend ones.
		Hosts []any `yaml:"hosts"`
	} `yaml:"ingress"`
	KMS struct {
		ProjectSlug string `yaml:"projectSlug"`
		EnvSlug     string `yaml:"envSlug"`
	} `yaml:"kms"`
	KMSSecrets []struct {
		SecretsPath string   `yaml:"secretsPath"`
		Keys        []string `yaml:"keys"`
		ProjectSlug string   `yaml:"projectSlug"`
		EnvSlug     string   `yaml:"envSlug"`
	} `yaml:"kmsSecrets"`
	Secrets struct {
		Paths []struct {
			Path string   `yaml:"path"`
			Keys []string `yaml:"keys"`
		} `yaml:"paths"`
	} `yaml:"secrets"`
}

// overlayPrefix is where a cluster's own layer over a declaration lives. The
// ApplicationSet renders every file with `infra/aws/values/<dir>/<file>` merged
// over it when that file exists, so what runs is the MERGE — an overlay moves
// replicas, the image and the ingress for a good share of the fleet.
const overlayPrefix = "infra/aws/values"

// The chart's own KMS defaults (charts/app/values.yaml), which a kmsSecrets or
// secrets entry inherits when it names no project or environment.
const (
	kmsDefaultProject = "hanzo"
	kmsDefaultEnv     = "prod"
)

// readDeclaration parses one values file — merged with its overlay, as the
// ApplicationSet renders it — into the record this API publishes. A file that
// fails to parse is an ERROR and never an empty row: an inventory that renders an
// unreadable declaration as "no image, no hosts" is the same lie as an
// unreachable cluster rendering as an empty fleet.
func readDeclaration(root, org, name string) (Declaration, error) {
	if err := checkLoc(org, name); err != nil {
		return Declaration{}, err
	}
	rel := declarePath(org, name)
	merged, err := readValues(filepath.Join(root, filepath.FromSlash(rel)), true)
	if err != nil {
		return Declaration{}, fmt.Errorf("%s: %w", rel, err)
	}
	over, err := readValues(filepath.Join(root, filepath.FromSlash(overlayPath(org, name))), false)
	if err != nil {
		return Declaration{}, fmt.Errorf("%s: %w", overlayPath(org, name), err)
	}
	mergeValues(merged, over)
	b, err := yaml.Marshal(merged)
	if err != nil {
		return Declaration{}, fmt.Errorf("%s: %w", rel, err)
	}
	var v valuesDoc
	if err := yaml.Unmarshal(b, &v); err != nil {
		return Declaration{}, fmt.Errorf("parse %s: %w", rel, err)
	}
	d := Declaration{
		Name:        name,
		Org:         org,
		Application: applicationName(org, name),
		Project:     declareProject(org),
		Path:        rel,
		PartOf:      strings.TrimSpace(v.PartOf),
		Component:   strings.TrimSpace(v.Component),
		Repository:  v.Image.Repository,
		Tag:         v.Image.Tag,
		Digest:      v.Image.Digest,
		Replicas:    deref(v.Replicas),
		replicasSet: v.Replicas != nil,
		Env:         v.Env,
		Secrets:     secretRefs(v),
		Automated:   v.CD.Automated,
		Hosts:       []string{},
		selector:    v.SelectorLabels,
	}
	if len(d.selector) == 0 {
		// The chart's app.name: nameOverride or the release name, cut to 63.
		object := cmp.Or(strings.TrimSpace(v.NameOverride), name)
		object = strings.TrimSuffix(object[:min(len(object), 63)], "-")
		d.selector = map[string]string{
			"app.kubernetes.io/name":     object,
			"app.kubernetes.io/instance": object,
		}
	}
	if v.Ingress.Enabled {
		d.Hosts = flattenHosts(v.Ingress.Hosts)
	}
	return d, nil
}

// readValues reads one values file as a map. A missing file is an empty map when
// it is optional — an overlay most apps do not have — and an error when it is not.
func readValues(path string, required bool) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if !required && os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("read: %w", err)
	}
	m := map[string]any{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// mergeValues merges over into base the way Helm merges value files: a map key
// present in both merges recursively, anything else in over replaces what base
// held. Lists replace whole, as Helm's do.
func mergeValues(base, over map[string]any) {
	for k, ov := range over {
		if om, ok := ov.(map[string]any); ok {
			if bm, ok := base[k].(map[string]any); ok {
				mergeValues(bm, om)
				continue
			}
		}
		base[k] = ov
	}
}

func deref(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

// overlayPath is the cluster layer over one declaration.
func overlayPath(org, name string) string {
	return overlayPrefix + "/" + org + "/" + name + ".yaml"
}

// secretRefs lists the KMS coordinates a values file reads, from both of the
// chart's spellings: kmsSecrets (projected into a Secret) and secrets.paths (read
// by the process at boot). Each carries the chart's project/env defaults when it
// names none, so the coordinate is the one the chart resolves.
func secretRefs(v valuesDoc) []SecretRef {
	project := cmp.Or(strings.TrimSpace(v.KMS.ProjectSlug), kmsDefaultProject)
	env := cmp.Or(strings.TrimSpace(v.KMS.EnvSlug), kmsDefaultEnv)
	out := []SecretRef{}
	for _, k := range v.KMSSecrets {
		if k.SecretsPath == "" {
			continue
		}
		out = append(out, SecretRef{
			Project: cmp.Or(strings.TrimSpace(k.ProjectSlug), project),
			Env:     cmp.Or(strings.TrimSpace(k.EnvSlug), env),
			Path:    k.SecretsPath, Keys: k.Keys,
		})
	}
	for _, p := range v.Secrets.Paths {
		if p.Path == "" {
			continue
		}
		out = append(out, SecretRef{Project: project, Env: env, Path: p.Path, Keys: p.Keys})
	}
	return out
}

// applicationName is the Application name the fleet ApplicationSet mints for
// charts/app/values/<dir>/<file>.yaml: the longest run of whole words that ends the
// directory name is dropped from the front of the file name, and what is left is
// joined to the directory. A file that overlaps completely takes the directory
// name alone. It is the template's rule transcribed, so the name this API reports
// is the name cd.hanzo.ai shows:
//
//	hanzo/papers.yaml             -> hanzo-papers
//	hanzo/hanzo-app.yaml          -> hanzo-app
//	hanzo-superbase/superbase.yaml -> hanzo-superbase
//	zen/zen.yaml                  -> zen
func applicationName(dir, file string) string {
	dt := strings.Split(dir, "-")
	ft := strings.Split(file, "-")
	n := 0
	for k := 1; k <= min(len(dt), len(ft)); k++ {
		if strings.Join(dt[len(dt)-k:], "-") == strings.Join(ft[:k], "-") {
			n = k
		}
	}
	if rest := ft[n:]; len(rest) > 0 {
		return dir + "-" + strings.Join(rest, "-")
	}
	return dir
}

// flattenHosts reduces the union-typed ingress.hosts to the hostnames it names,
// in declaration order. A map entry contributes its `host`; anything else is
// skipped rather than guessed at.
func flattenHosts(items []any) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		switch h := it.(type) {
		case string:
			if h != "" {
				out = append(out, h)
			}
		case map[string]any:
			if s, ok := h["host"].(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// ── the fence, verified against the repository that enforces it ─────────────

// fleetSet is the ApplicationSet whose template decides every generated
// Application's AppProject. It travels in the same repository as the values
// files, so a clone that carries a declaration also carries the rule that will
// fence it.
const fleetSet = "infra/k8s/hanzo-cd/applicationset-fleet.yaml"

// checkFence refuses to put a declaration on main unless the ApplicationSet
// would fence it EXACTLY as this API reports.
//
// declareProject is a copy of a rule whose original is a Go template in another
// repository, and only the original decides anything. So the original is
// EVALUATED, for this org, and the answer compared. Asserting the positive is
// the whole design: the first cut refused one known-bad substring
// (`hasPrefix "tenant-"`) and therefore passed every OTHER unsafe template —
// an unconditional `project: hanzo-platform`, a file with no project at all, an
// empty file, a garbage file. A denylist of one is not a check. Red found six
// such templates; this asks the only question that matters — "what fence would
// this actually produce for this org?" — and refuses anything it cannot answer.
//
// A CROSS-REPOSITORY INVARIANT IS CHECKED, NOT DOCUMENTED. A comment saying
// "land the companion change first" is not a control, and neither is a test that
// fails on a developer's machine and skips in CI. This runs on the write path,
// against the bytes CD actually reads, out of the clone the write already makes,
// and it clears itself the moment universe carries a correct rule — no flag,
// nothing to remember.
//
// A BRANCH write is exempt: the generator reads main, so a branch declaration is
// inert and its pull request is exactly where a human sees a mismatch.
func checkFence(root, org string) error {
	want := declareProject(org)
	got, err := fenceOf(root, org)
	if err != nil {
		return fmt.Errorf("%s: %w — the fence this declaration would sync under cannot be confirmed, so it is not written to main", fleetSet, err)
	}
	if got != want {
		return fmt.Errorf(
			"%s would sync %q under AppProject %q, but this API reports %q. Refusing to write main: a record that misstates a fence is worse than no record, and %s admits every namespace and cluster-scoped RBAC. A branch declaration is unaffected — nothing is generated from one",
			fleetSet, org, got, want, platformProject)
	}
	return nil
}

// checkPatch refuses a templatePatch whose RENDERED output touches the project.
//
// The real fleet patch renders `{}` or a syncPolicy block and touches no fence,
// so this admits it; anything that resolves to a project — however the
// expression is spelled — is a fence this cannot predict and is refused.
func checkPatch(patch, org string) error {
	out, err := renderTemplate(patch, org)
	if err != nil {
		return fmt.Errorf("its templatePatch does not render, so what it would merge over the fence is unknown: %w", err)
	}
	var patched struct {
		Spec struct {
			Project string `yaml:"project"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal([]byte(out), &patched); err != nil {
		return fmt.Errorf("its templatePatch does not render to YAML, so what it would merge over the fence is unknown: %w", err)
	}
	if strings.TrimSpace(patched.Spec.Project) != "" {
		return fmt.Errorf("its templatePatch renders spec.project = %q, which is merged OVER the template and overrides the fence", patched.Spec.Project)
	}
	return nil
}

// renderTemplate executes one ApplicationSet expression the way the generator
// does — sprig, missingkey=error, and the path as the only input.
//
// `env` and `expandenv` are REMOVED. They read the PROCESS environment, so the
// same expression renders from cloud's environment here and the controller's
// there: one expression, two answers, and the deciding one is not ours.
func renderTemplate(expr, org string) (string, error) {
	funcs := sprig.TxtFuncMap()
	delete(funcs, "env")
	delete(funcs, "expandenv")
	t, err := template.New("set").Funcs(funcs).Option("missingkey=error").Parse(expr)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	if err := t.Execute(&out, map[string]any{"path": map[string]any{
		"basename": org,
		"filename": "app.yaml",
		"path":     declarePrefix + "/" + org,
		"segments": strings.Split(declarePrefix+"/"+org, "/"),
	}}); err != nil {
		return "", err
	}
	return out.String(), nil
}

// fenceOf evaluates the ApplicationSet's own project template for one directory
// and returns the AppProject it yields.
//
// It renders with the SAME engine and options the generator uses — text/template
// with sprig, goTemplate + missingkey=error — over the only input the fence is
// allowed to depend on: the path. A template that reaches for anything else
// (the values file's own contents, say — the "thing being fenced chooses its
// fence" defect the ApplicationSet itself rejects) fails to render here and is
// refused, which is the correct answer rather than a limitation.
func fenceOf(root, org string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(fleetSet)))
	if err != nil {
		return "", fmt.Errorf("unreadable: %w", err)
	}
	var set struct {
		Spec struct {
			Template struct {
				Spec struct {
					Project string `yaml:"project"`
				} `yaml:"spec"`
			} `yaml:"template"`
			TemplatePatch string `yaml:"templatePatch"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(b, &set); err != nil {
		return "", fmt.Errorf("does not parse as YAML: %w", err)
	}
	// templatePatch is rendered as TEXT and merged OVER the typed template, so a
	// patch that sets spec.project overrides the fence invisibly to a check that
	// reads only the template.
	//
	// It is RENDERED and then read as YAML, never scanned. A substring test for
	// "project" is defeated by the very engine that runs it — `{{ "pro" }}ject:`
	// and "\x70roject:" both evade a scan and both set the key — so the only
	// sound question is what the patch PRODUCES. Rendering it here with the same
	// funcs and data the generator uses answers that; a patch that will not
	// render, will not parse, or yields a project is refused.
	if patch := strings.TrimSpace(set.Spec.TemplatePatch); patch != "" {
		if err := checkPatch(patch, org); err != nil {
			return "", err
		}
	}
	expr := strings.TrimSpace(set.Spec.Template.Spec.Project)
	if expr == "" {
		return "", fmt.Errorf("declares no spec.template.spec.project, so it fences nothing this API can predict")
	}
	rendered, err := renderTemplate(expr, org)
	if err != nil {
		return "", fmt.Errorf("its project template does not render from the path alone: %w", err)
	}
	got := strings.TrimSpace(rendered)
	if got == "" {
		return "", fmt.Errorf("its project template renders empty for %q", org)
	}
	return got, nil
}

// ── the git client ─────────────────────────────────────────────────────────────
//
// Clone, credential and race handling are pin.go's — the same shallow
// single-branch clone, the same GitHub App token minted by provider and
// carried as an http.extraHeader rather than in argv, the same
// fast-forward-only push retried by re-reading the tip. Nothing about writing to universe is different here, so
// nothing about it is written twice.

// universeClone clones the branch CD reads into a fresh temp dir and hands it to
// fn. The directory is removed on return, always: it holds a checkout of the
// repository the whole fleet deploys through.
//
// It checks out only what this plane reads and writes — the values tree, the
// cluster overlays and the ApplicationSet that decides what is generated — as a
// blob-less partial clone, so a read moves a few megabytes rather than the whole
// repository. A server that does not offer filtering serves a full clone instead,
// which reads the same.
func universeClone(ctx context.Context, u universe, fn func(dir string) error) error {
	dir, err := os.MkdirTemp("", "declare-universe-")
	if err != nil {
		return fmt.Errorf("workdir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	env := pinGitEnv(u)
	if _, err := runGit(ctx, "", env, "clone", "--depth", "1", "--filter=blob:none", "--sparse",
		"--single-branch", "--branch", universeBranch, u.remote, dir); err != nil {
		return fmt.Errorf("clone %s: %w", u.remote, err)
	}
	if _, err := runGit(ctx, dir, env, "sparse-checkout", "set",
		declarePrefix, overlayPrefix, filepath.ToSlash(filepath.Dir(fleetSet))); err != nil {
		return fmt.Errorf("check out %s: %w", u.remote, err)
	}
	return fn(dir)
}

// ── the inventory (read) ─────────────────────────────────────────────────────

// unreadableFile is one values file the inventory could not read. It is a row of
// its own, so a broken declaration costs that declaration and never the board it
// sits on — nor any other org's.
type unreadableFile struct {
	// Path is the values file, relative to the repository root.
	Path string `json:"path"`
	// Reason is why it could not be read. A SuperAdmin reads the parser's own
	// words; anyone else reads that it does not parse, because those words can
	// name the platform's cluster overlay.
	Reason string `json:"reason"`

	name string // the declaration's name, the file's basename
}

// unreadableReason is what a caller who is not a SuperAdmin reads for a file of
// theirs that does not parse. The parser's words are logged and shown to a
// SuperAdmin.
const unreadableReason = "the declaration does not parse; the parser's error is in the platform log"

// inventoryRead is one read of the inventory: the declarations that parsed and
// the files that did not, each keyed by values directory.
type inventoryRead struct {
	dirs map[string][]Declaration
	bad  map[string][]unreadableFile
}

// unreadableIn lists the unreadable files in the directories keep admits, as the
// caller may read them (shown).
func (inv inventoryRead) unreadableIn(keep func(dir string) bool, super bool) []unreadableFile {
	var in []unreadableFile
	for dir, fs := range inv.bad {
		if keep(dir) {
			in = append(in, fs...)
		}
	}
	return shown(in, super)
}

// shown is fs as the caller may read them, sorted by path: a SuperAdmin reads the
// parser's words and anyone else reads unreadableReason. Nil when there are none,
// so a board with nothing unreadable carries no key.
func shown(fs []unreadableFile, super bool) []unreadableFile {
	if len(fs) == 0 {
		return nil
	}
	out := append([]unreadableFile(nil), fs...)
	for i := range out {
		if !super {
			out[i].Reason = unreadableReason
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// unreadable reports whether one declaration's file is in the inventory but does
// not parse.
func (inv inventoryRead) unreadable(dir, name string) bool {
	for _, f := range inv.bad[dir] {
		if f.name == name {
			return true
		}
	}
	return false
}

// inventoryCache holds the last read of the whole inventory. universe is one
// repository and a dashboard polls; without this every poll is a clone.
type inventoryCache struct {
	mu   sync.Mutex // guards at, inv and gen
	load sync.Mutex // one clone at a time: concurrent readers wait for it
	at   time.Time
	inv  *inventoryRead
	// gen counts invalidations. A read records it before it clones and keeps its
	// answer only if no write invalidated the cache meanwhile, so a clone that
	// started before a write cannot put the pre-write inventory back.
	gen uint64
}

var inventory = &inventoryCache{}

// fresh answers the cached inventory while it is younger than inventoryTTL.
func (c *inventoryCache) fresh() (inventoryRead, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inv != nil && time.Since(c.at) < inventoryTTL {
		return *c.inv, true
	}
	return inventoryRead{}, false
}

// invalidate drops the cache. Called after a write to main, so a caller that
// declares and immediately lists sees its own write rather than a 30-second-old
// inventory that does not contain it.
func (c *inventoryCache) invalidate() {
	c.mu.Lock()
	c.inv, c.at = nil, time.Time{}
	c.gen++
	c.mu.Unlock()
}

// get answers the cached inventory, or reads it with load and keeps the answer
// unless a write invalidated the cache while load ran.
func (c *inventoryCache) get(ctx context.Context, load func(context.Context) (inventoryRead, error)) (inventoryRead, error) {
	if inv, ok := c.fresh(); ok {
		return inv, nil
	}
	c.load.Lock()
	defer c.load.Unlock()
	if inv, ok := c.fresh(); ok {
		return inv, nil
	}
	c.mu.Lock()
	gen := c.gen
	c.mu.Unlock()
	inv, err := load(ctx)
	if err != nil {
		return inventoryRead{}, err
	}
	c.mu.Lock()
	if c.gen == gen {
		c.inv, c.at = &inv, time.Now()
	}
	c.mu.Unlock()
	return inv, nil
}

// fleetInventory reads every declaration the fleet ApplicationSet generates an
// Application from. The maps and slices are shared with the cache and are
// read-only to callers.
//
// An error here is the read failing WHOLE — no credential, no clone, no
// ApplicationSet. A values file that does not parse is a row in the answer.
func fleetInventory(ctx context.Context) (inventoryRead, error) {
	return inventory.get(ctx, cloneInventory)
}

// cloneInventory reads the inventory out of a fresh clone of universe.
func cloneInventory(ctx context.Context) (inventoryRead, error) {
	u, err := universeGrant(ctx)
	if err != nil {
		return inventoryRead{}, fmt.Errorf("universe credential: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, declareDeadline)
	defer cancel()
	var inv inventoryRead
	if err := universeClone(ctx, u, func(root string) (err error) {
		inv, err = readInventory(root)
		return err
	}); err != nil {
		return inventoryRead{}, err
	}
	return inv, nil
}

// declarations reads every declaration in one namespace directory, and the files
// there that do not parse.
//
// A directory that does not exist is an EMPTY inventory and not an error: an org
// that has declared nothing yet is a real, correct answer. A file that exists and
// cannot be read is an unreadable row — the two must never look alike.
func declarations(ctx context.Context, org string) ([]Declaration, []unreadableFile, error) {
	if err := checkOrg(org); err != nil {
		return nil, nil, err
	}
	inv, err := fleetInventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	return append([]Declaration(nil), inv.dirs[org]...), append([]unreadableFile(nil), inv.bad[org]...), nil
}

// readInventory reads every values file the ApplicationSet generates from, in a
// checkout of universe. What counts is read from the ApplicationSet itself — its
// generator's include and exclude globs — so the inventory is exactly the set CD
// makes Applications of, and a directory the generator excludes is not an app here.
//
// Each file is read on its own. One that does not parse is reported as a row and
// the rest are read; only an ApplicationSet that cannot be read fails the whole.
func readInventory(root string) (inventoryRead, error) {
	files, err := generatedFiles(root)
	if err != nil {
		return inventoryRead{}, err
	}
	inv := inventoryRead{dirs: map[string][]Declaration{}, bad: map[string][]unreadableFile{}}
	for _, rel := range files {
		org, name := filepath.Base(filepath.Dir(rel)), strings.TrimSuffix(filepath.Base(rel), ".yaml")
		d, err := readDeclaration(root, org, name)
		if err != nil {
			inv.bad[org] = append(inv.bad[org], unreadableFile{Path: rel, Reason: err.Error(), name: name})
			continue
		}
		inv.dirs[org] = append(inv.dirs[org], d)
	}
	return inv, nil
}

// generatedFiles lists, relative to root and sorted, the values files the fleet
// ApplicationSet's git generator matches: every include glob, less every exclude.
func generatedFiles(root string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(fleetSet)))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", fleetSet, err)
	}
	var set struct {
		Spec struct {
			Generators []struct {
				Git struct {
					Files []struct {
						Path    string `yaml:"path"`
						Exclude bool   `yaml:"exclude"`
					} `yaml:"files"`
				} `yaml:"git"`
			} `yaml:"generators"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(b, &set); err != nil {
		return nil, fmt.Errorf("%s: %w", fleetSet, err)
	}
	var include, exclude []string
	for _, g := range set.Spec.Generators {
		for _, f := range g.Git.Files {
			if f.Exclude {
				exclude = append(exclude, f.Path)
			} else {
				include = append(include, f.Path)
			}
		}
	}
	if len(include) == 0 {
		return nil, fmt.Errorf("%s generates from no files", fleetSet)
	}
	seen := map[string]bool{}
	var out []string
	for _, pattern := range include {
		matches, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(pattern)))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", fleetSet, err)
		}
	next:
		for _, m := range matches {
			rel, err := filepath.Rel(root, m)
			if err != nil {
				return nil, err
			}
			rel = filepath.ToSlash(rel)
			for _, x := range exclude {
				if ok, _ := filepath.Match(x, rel); ok {
					continue next
				}
			}
			if !seen[rel] {
				seen[rel] = true
				out = append(out, rel)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// ── the write ────────────────────────────────────────────────────────────────

// declareMode is where a declaration is pushed. The two modes differ in exactly
// one respect and it is the only one that matters: whether the generator, which
// reads main, will see it.
type declareMode string

const (
	// modeBranch pushes to refs/heads/deploy/<ns>/<name>/<tag> and NOTHING
	// deploys. It is the default because a deploy should be a merge.
	modeBranch declareMode = "branch"
	// modeCommit pushes to main. The Application appears (or moves) on CD's next
	// reconcile, and with cd.automated it applies without further review — so
	// this mode proves the image is pullable before it writes.
	modeCommit declareMode = "commit"
)

// declareResult is what a write did, in enough detail to audit it: which file,
// on which ref, moving which tag, and — for a branch — where to open the review.
type declareResult struct {
	Declaration Declaration `json:"declaration"`
	Mode        declareMode `json:"mode"`
	// Ref is the branch the declaration was pushed to: "main" for a commit.
	Ref string `json:"ref"`
	// Commit is the sha this write created, empty when nothing changed.
	Commit string `json:"commit,omitempty"`
	// Created distinguishes a new declaration from a tag move on an existing one.
	Created bool `json:"created"`
	// Changed is false when the declaration already read exactly this — a
	// re-declare of the same build is a success with nothing to do, never an
	// empty commit.
	Changed bool `json:"changed"`
	// Review is the URL that opens the pull request for a branch write. It is
	// empty for a commit, which has no review to open.
	Review string `json:"review,omitempty"`
	// Live states plainly whether anything can deploy from this write. A branch
	// is inert; the generator reads main.
	Live bool `json:"live"`
}

// universeWrite is one change to universe: the ref it lands on and what it does
// to a checkout. declare and the project edits (project.go) are both one of
// these, so clone, credential, fence, commit and the race on main are written once.
type universeWrite struct {
	mode declareMode
	// target is the ref the change is pushed to: main for a commit, the review
	// branch otherwise. A branch named here up front is based on when it already
	// exists, so a retry of the same write is a fast-forward.
	target string
	// review, when set, names the review branch instead of target, from main's
	// tip and the commit message the change produced. Such a write always starts
	// from main's tip, so its plan reads the inventory as main holds it now, and
	// its commit is dated at that tip, so a retry of the same change on the same
	// tip is the same commit and its push a no-op.
	review func(tip, message string) string
	// fence lists the directories whose AppProject fence is confirmed against the
	// live ApplicationSet before main is written.
	fence []string
	// apply edits the checkout and returns the paths it changed and the commit
	// message, or no paths when the checkout already reads as asked. It runs again
	// on the new tip after a lost race on main, so it must derive everything from
	// the checkout it is handed.
	apply func(root string) (paths []string, message string, err error)
}

// landed is where a write went.
type landed struct {
	Ref    string
	Commit string // "" when the checkout already read as asked
	Review string // the compare view for a branch; "" for main
	Live   bool   // main was written, so the generator will see it
}

// writeUniverse lands one change on universe: clone, apply, commit, push. On main
// a push that loses a race re-reads the tip and applies again, up to pinAttempts;
// a branch carries its own name, so a rejection there is a real failure.
func writeUniverse(s *cloud.Service[state], ctx context.Context, w universeWrite) (landed, error) {
	u, err := universeGrant(ctx)
	if err != nil {
		return landed{}, fmt.Errorf("universe credential: %w", err)
	}
	env := pinGitEnv(u)
	ctx, cancel := context.WithTimeout(ctx, declareDeadline)
	defer cancel()

	var out landed
	err = universeClone(ctx, u, func(dir string) error {
		// A branch write named up front BASES ON ITS OWN BRANCH when that ref
		// already exists.
		//
		// Without this a retry of the same write — which any client does — is a
		// second commit over main with a different timestamp, so a different sha,
		// so a non-fast-forward push and a git error the caller cannot act on.
		// Basing on the branch makes the push a fast-forward and, when the change is
		// already there, makes the whole call a clean no-op. It is a fetch that is
		// ALLOWED to fail: the first write to a branch has no branch yet. A write
		// that names its branch from main's tip (review) needs neither: its retry
		// is the same commit.
		if w.mode == modeBranch && w.review == nil {
			if _, err := runGit(ctx, dir, env, "fetch", "--depth", "1", "origin", w.target); err == nil {
				if _, err := runGit(ctx, dir, env, "reset", "--hard", "FETCH_HEAD"); err != nil {
					return fmt.Errorf("re-read %s: %w", w.target, err)
				}
			}
		}
		for attempt := 1; attempt <= pinAttempts; attempt++ {
			if attempt > 1 {
				if _, err := runGit(ctx, dir, env, "fetch", "--depth", "1", "origin", universeBranch); err != nil {
					return fmt.Errorf("re-read %s: %w", universeBranch, err)
				}
				if _, err := runGit(ctx, dir, env, "reset", "--hard", "FETCH_HEAD"); err != nil {
					return fmt.Errorf("re-read %s: %w", universeBranch, err)
				}
			}
			// The fence is confirmed against the live template in THIS clone,
			// before a byte is written and on the tip we are about to push onto.
			if w.mode == modeCommit {
				for _, org := range w.fence {
					if err := checkFence(dir, org); err != nil {
						return err
					}
				}
			}
			paths, msg, err := w.apply(dir)
			if err != nil {
				return err
			}
			target, commitEnv := w.target, env
			if w.mode == modeBranch && w.review != nil {
				if len(paths) == 0 {
					// Main already reads as asked: there is nothing to review, and
					// what was asked for is what the generator sees.
					out = landed{Ref: universeBranch, Live: true}
					return nil
				}
				tip, err := runGit(ctx, dir, env, "log", "-1", "--format=%H %ct", "HEAD")
				if err != nil {
					return err
				}
				sha, at, _ := strings.Cut(strings.TrimSpace(tip), " ")
				target = w.review(sha, msg)
				commitEnv = append(env[:len(env):len(env)],
					"GIT_AUTHOR_DATE="+at+" +0000", "GIT_COMMITTER_DATE="+at+" +0000")
			}
			out = landed{Ref: target, Live: w.mode == modeCommit}
			if w.mode == modeBranch {
				out.Review = reviewURL(u.remote, target)
			}
			if len(paths) == 0 {
				return nil
			}
			if _, err := runGit(ctx, dir, env, append([]string{"add", "--"}, paths...)...); err != nil {
				return err
			}
			if _, err := runGit(ctx, dir, commitEnv,
				"-c", "user.name="+pinCommitUser, "-c", "user.email="+pinCommitEmail,
				"commit", "-m", msg); err != nil {
				return err
			}
			sha, err := runGit(ctx, dir, env, "rev-parse", "HEAD")
			if err != nil {
				return err
			}
			out.Commit = strings.TrimSpace(sha)
			pushed, err := runGit(ctx, dir, env, "push", "origin", "HEAD:refs/heads/"+target)
			if err == nil {
				return nil
			}
			// A review branch is named for its change and its commit is dated at
			// main's tip, so identical writes racing on one tip push the same
			// commit to the same ref and all but one lose the ref lock. The ref
			// holding this commit is this write landed, not a failure.
			if w.review != nil && remoteHolds(ctx, dir, env, target, out.Commit) {
				return nil
			}
			if w.mode != modeCommit || !pushRaced(pushed) {
				return fmt.Errorf("push %s: %w", target, err)
			}
			s.Log.Info("another write landed on universe first; re-reading the tip",
				"ref", w.target, "attempt", attempt)
		}
		return fmt.Errorf("%d concurrent writes landed on %s first — nothing was written", pinAttempts, w.target)
	})
	if err != nil {
		return landed{}, err
	}
	if w.mode == modeCommit {
		inventory.invalidate()
	}
	return out, nil
}

// remoteHolds reports whether origin's branch ref already names commit.
func remoteHolds(ctx context.Context, dir string, env []string, ref, commit string) bool {
	out, err := runGit(ctx, dir, env, "ls-remote", "origin", "refs/heads/"+ref)
	if err != nil {
		return false
	}
	f := strings.Fields(out)
	return len(f) > 0 && f[0] == commit
}

// declare writes one declaration to universe.
//
// CREATE renders the file. UPDATE moves the image.tag scalar and NOTHING else —
// see the header. An update whose spec disagrees with the declared file in any
// other respect is refused by checkDeclared before a byte is written, so this
// never silently drops a host or an environment variable a human added.
func declare(s *cloud.Service[state], ctx context.Context, spec declareSpec, mode declareMode) (declareResult, error) {
	res := declareResult{Mode: mode}
	if err := checkLoc(spec.Org, spec.Name); err != nil {
		return res, err
	}
	// Prove the image BEFORE main is pointed at it. A branch is inert, so the
	// proof is not required there — and requiring it would make the common case
	// (declare the app, then build it) impossible. An image this call's own build
	// is producing cannot be proven yet; that is an admin's one-call deploy, and
	// the only commit that skips it.
	if mode == modeCommit && !spec.Building {
		if err := imagePullable(ctx, spec.Repository, spec.Tag); err != nil {
			return res, err
		}
	}
	target := universeBranch
	if mode == modeBranch {
		target = declareBranch(spec.Org, spec.Name, spec.Tag)
	}
	at, err := writeUniverse(s, ctx, universeWrite{
		mode: mode, target: target, fence: []string{spec.Org},
		apply: func(dir string) ([]string, string, error) {
			rel := declarePath(spec.Org, spec.Name)
			abs := filepath.Join(dir, filepath.FromSlash(rel))
			_, statErr := os.Stat(abs)
			created := os.IsNotExist(statErr)
			if statErr != nil && !created {
				return nil, "", fmt.Errorf("stat %s: %w", rel, statErr)
			}
			changed := true
			switch {
			case created:
				body := spec.render()
				if err := auditRender(body, spec.publicSet()); err != nil {
					return nil, "", fmt.Errorf("refusing to write %s: %w", rel, err)
				}
				if got, ok := helmString(body, "partOf"); !ok || got != spec.partOf() {
					return nil, "", fmt.Errorf("refusing to write %s: Helm would not read its partOf as %q", rel, spec.partOf())
				}
				if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
					return nil, "", fmt.Errorf("create %s: %w", filepath.Dir(rel), err)
				}
				if err := os.WriteFile(abs, body, 0o644); err != nil {
					return nil, "", fmt.Errorf("write %s: %w", rel, err)
				}
			default:
				f, err := readPinFile(abs)
				if err != nil {
					return nil, "", err
				}
				if err := checkDeclared(dir, spec); err != nil {
					return nil, "", err
				}
				if f.repository != spec.Repository {
					return nil, "", fmt.Errorf("%s declares image.repository %s but this build produced %s — refusing to point one app's declaration at another's image",
						rel, f.repository, spec.Repository)
				}
				if f.current == spec.Tag {
					changed = false
					break
				}
				// MONOTONIC WHERE THERE IS AN ORDER. A re-run of an old build must
				// not roll production back by surprise — the rule charts/app/pin.sh
				// holds for every service whose CI calls it.
				//
				// It applies only when BOTH tags are semver, which is what makes it
				// safe to state here: this API declares any app with any OCI tag
				// (`latest`, a build id), and between two of those there is no
				// ordering to compare, so there is no rollback to recognise. A
				// deliberate rollback is a revert on universe, where it is a commit
				// somebody signed rather than a POST that looked like a release.
				if cur, ok := parseSemver(f.current); ok {
					if next, ok := parseSemver(spec.Tag); ok && next.less(cur) {
						return nil, "", fmt.Errorf("%s is pinned at %s and %s is older — refusing to roll production back",
							rel, f.current, spec.Tag)
					}
				}
				f.setTag(spec.Tag)
				if err := f.write(spec.Tag); err != nil {
					return nil, "", err
				}
			}
			d, err := readDeclaration(dir, spec.Org, spec.Name)
			if err != nil {
				return nil, "", err
			}
			res.Declaration, res.Created, res.Changed = d, created, changed
			if !changed {
				return nil, "", nil
			}
			verb := "declare"
			if !created {
				verb = "release"
			}
			return []string{rel}, fmt.Sprintf("%s %s/%s at %s\n\n%s renders charts/app against this file; the image.tag scalar is what runs.\nDeclared through platform.hanzo.ai from %s.",
				verb, spec.Org, spec.Name, spec.Tag, d.Application, source(spec.Origin)), nil
		},
	})
	if err != nil {
		return declareResult{Mode: mode}, err
	}
	res.Ref, res.Commit, res.Review, res.Live = at.Ref, at.Commit, at.Review, at.Live
	return res, nil
}

// auditRender proves, from the BYTES about to be committed, that every value
// written in the clear was one the caller explicitly declared public.
//
// IT SHARES NO CODE WITH THE DECISION IT CHECKS. The previous guard called the
// same mustSeal the split called, so the two were one gate wearing two names: a
// shape the classifier missed passed the split, passed the guard, and reached
// git. Red proved it with PGPASSWORD. This asks a different question, of a
// different artifact, with a different failure mode — not "does this look like a
// secret" (a judgement) but "is this key in the set the caller marked public"
// (a fact) — so it catches a rendering path that writes a value the split never
// approved, whatever the reason.
//
// It parses the rendered YAML rather than scanning for substrings, because a
// substring test over a document is exactly the kind of check V6 was.
func auditRender(body []byte, public map[string]bool) error {
	var doc struct {
		Env []struct {
			Name      string `yaml:"name"`
			Value     *string
			ValueFrom map[string]any `yaml:"valueFrom"`
		} `yaml:"env"`
	}
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("the rendered declaration does not parse, so it cannot be audited: %w", err)
	}
	for _, e := range doc.Env {
		switch {
		case e.Value != nil && !public[e.Name]:
			return fmt.Errorf("env %s is written in the clear but was never marked public — refusing to commit; a values file is git history and cannot be unpublished", e.Name)
		case e.Value != nil && e.ValueFrom != nil:
			return fmt.Errorf("env %s carries both a value and a reference, which is ambiguous", e.Name)
		case e.Value == nil && e.ValueFrom == nil:
			return fmt.Errorf("env %s carries neither a value nor a reference, so the container would not receive it", e.Name)
		}
	}
	return nil
}

// checkDeclared refuses an UPDATE that would need to change more than the tag.
//
// The file is hand-maintainable and a human may have added a host, a resource
// bound, a sidecar. Rewriting it from a request body would silently discard
// that, so a spec that disagrees is an error naming the file — the caller edits
// the declaration, which is where the decision belongs.
func checkDeclared(root string, spec declareSpec) error {
	d, err := readDeclaration(root, spec.Org, spec.Name)
	if err != nil {
		return err
	}
	if len(spec.Hosts) > 0 && !sameHosts(d.Hosts, spec.Hosts) {
		return fmt.Errorf("%s already declares hosts %v and this request asks for %v — refusing to rewrite a declaration; edit %s to change its hosts",
			d.Path, d.Hosts, spec.Hosts, d.Path)
	}
	if spec.PartOf != "" && spec.PartOf != d.PartOf {
		return fmt.Errorf("%s belongs to project %q and this request names %q — refusing to rewrite a declaration; move it with PUT /v1/platform/apps/%s/project",
			d.Path, d.PartOf, spec.PartOf, spec.Name)
	}
	if len(spec.Env) > 0 && !sameEnv(d.Env, spec.Env) {
		return fmt.Errorf("%s already declares a different environment — refusing to rewrite a declaration; edit %s to change its environment",
			d.Path, d.Path)
	}
	return nil
}

// sameEnv compares two environments as SETS of name=value. Order in the file is
// a human's choice and carries no meaning, so a re-declare that lists the same
// pairs differently is the same declaration.
func sameEnv(a, b []declareEnv) bool {
	if len(a) != len(b) {
		return false
	}
	have := make(map[string]string, len(a))
	for _, e := range a {
		have[e.Name] = e.Value
	}
	for _, e := range b {
		v, ok := have[e.Name]
		if !ok || v != e.Value {
			return false
		}
	}
	return true
}

func sameHosts(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// reviewURL is where a human opens the pull request for a pushed branch. The
// forge serves a compare view at this address; opening the PR from it is one
// click. This API does not open it: doing that needs a forge API client, which
// this deployment does not have yet, and returning a URL that works is honest
// where returning a pull-request id that does not would not be.
func reviewURL(remote, branch string) string {
	return strings.TrimSuffix(remote, ".git") + "/compare/" + universeBranch + "..." + branch
}

// source names where a build came from, for the commit message. It reads as what
// it returns; the previous name described a dash it never emitted.
func source(s string) string {
	if strings.TrimSpace(s) == "" {
		return "an unrecorded source"
	}
	return s
}
