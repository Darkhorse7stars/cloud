// builder.go — the warm builder: a BuildKit daemon that outlives the builds of
// the one repository it serves.
//
// A private daemon (buildctl-daemonless.sh) starts empty and dies with its pod.
// Every `--mount=type=cache` goes with it, and the layer cache (cacheArgs)
// carries layers, never a cache mount, so cloud compiled all of its plugins and
// re-cloned its whole history on every build. A builder keeps Go's build cache,
// the module cache, the linked plugins, the git checkout and every layer, so a
// commit pays for what it changed.
//
// A builder is declared in universe (charts/app/values/hanzo-build/<name>.yaml)
// at zero replicas and named to the door by the repository it serves
// (CLOUD_PLATFORM_BUILDERS). The door wakes it for a build and the reconciler
// puts it back to sleep once no client has existed for builderIdle, so its node
// is paid for while builds run. The build Job becomes its client: it waits for
// the daemon, dials it over mTLS and streams the solve. The daemon holds the
// CPU, the disk and the cache.
//
// The Deployment is Hanzo CD's. cloud reads and changes only its replicas,
// between zero and one, through the scale subresource: that is all the build
// door (universe infra/k8s/zt/build-door.yaml) admits from cloud on a builder,
// and all cloud's Role there grants.

package platform

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk/env"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

const (
	// builderPort is where a builder serves gRPC, behind mTLS.
	builderPort = "1234"
	// builderLabel admits a pod to one builder. The builder's NetworkPolicy lets
	// the pods carrying it — the daemon and its clients — reach each other on
	// builderPort, and no other pod reaches the daemon at all.
	builderLabel = "hanzo.ai/builder"
	// builderCerts is where a client mounts its builder's client identity:
	// cert-manager's Secret <builder>-client-tls, holding ca.crt, tls.crt and
	// tls.key. The leaf is issued for client auth only.
	builderCerts = "/certs"
)

// builderScript waits for the builder to answer, then hands it the solve.
//
// A builder the door has just woken needs a node to boot, its image pulled and
// its daemon started, and a new pod is admitted to a NetworkPolicy
// asynchronously, so the first dials are refused. Ten minutes without an answer
// is a builder that is not coming, and the build fails with a reason that names
// it and carries the dial error. The script is a constant and every value
// reaches it through "$@", as indexScript's does.
const builderScript = `set -eu
addr=$1; shift
tls="--tlscacert=` + builderCerts + `/ca.crt --tlscert=` + builderCerts + `/tls.crt --tlskey=` + builderCerts + `/tls.key"
i=0
until buildctl --addr "$addr" $tls debug workers >/dev/null 2>&1; do
  i=$((i+1))
  if [ "$i" -ge 120 ]; then
    why=$(buildctl --addr "$addr" $tls debug workers 2>&1 || true)
    echo "error: builder $addr did not answer within 600s: $why"
    exit 1
  fi
  sleep 5
done
exec buildctl --addr "$addr" $tls "$@"`

// repoKey is a clone URL as builders are matched on: host and path, lowercased,
// with no scheme, trailing slash or .git. The host is part of it, so the same
// owner/name on another provider is another repository and has no builder.
func repoKey(u string) string {
	u = strings.ToLower(strings.TrimSpace(u))
	u = strings.TrimPrefix(u, "https://")
	return strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git")
}

// builderName names the builder of one repository: builder-<owner>-<repo>. It is
// the name of its Deployment and Service, the value of builderLabel, and with
// -client-tls the Secret holding its client identity.
func builderName(repoURL string) string {
	return "builder-" + strings.ReplaceAll(repoSlug("https://"+repoKey(repoURL)), "/", "-")
}

// builderNameForArch names the per-architecture builder of one repository:
// builder-<owner>-<repo>-<arch> (or builder-<owner>-<repo> when arch is empty).
func builderNameForArch(repoURL, arch string) string {
	base := builderName(repoURL)
	if arch == "" {
		return base
	}
	return base + "-" + arch
}

// builderAddr is a builder's gRPC address, by its Service in ns.
func builderAddr(name, ns string) string {
	return "tcp://" + name + "." + ns + ".svc.cluster.local:" + builderPort
}

// builderIdle is how long a builder stays awake after it woke and after its
// last client Job was made. Its state is an emptyDir, so a builder that sleeps
// wakes cold: an hour keeps a working day's commits warm and releases the node
// overnight. A client Job outlives it (ttlSecondsAfterFinished is twice
// buildDeadline), so the Jobs are the record of use.
const builderIdle = time.Hour

// builderFor is the builder that runs one build, or "" for a private daemon.
//
// Only a trusted commit in the release shape reaches a builder. The shape: an
// estate build of a repository CLOUD_PLATFORM_BUILDERS names, from a
// Dockerfile, for the builder's architecture, with no target, context directory
// or declared build-arg, so a caller-named BASE never runs there. The commit: a
// full SHA that GitHub, the repository's home, says one of its published
// branches contains (refTrusted). A builder is shared by its builds — its cache
// mounts are writable by each, and with no process sandbox a step can read a
// concurrent step's secrets — so only code the repository published runs on it.
// Everything else keeps a daemon of its own.
func (k *k8sClient) builderFor(ctx context.Context, l lane, org, repoURL, ref, dockerfile, target, dir string, args map[string]string, platforms []string) string {
	if l != estate || dockerfile == "" || target != "" || dir != "" || len(args) > 0 {
		return ""
	}
	if len(platforms) > 1 {
		return ""
	}
	arch := defaultArch
	if len(platforms) == 1 {
		var ok bool
		arch, ok = nativeArch[platforms[0]]
		if !ok {
			return ""
		}
	}
	key := repoKey(repoURL)
	if !slices.ContainsFunc(builders(), func(b string) bool { return repoKey(b) == key }) {
		return ""
	}
	if !refTrusted(ctx, org, repoURL, ref) {
		return ""
	}
	name := builderNameForArch(repoURL, arch)
	if k.hasBuilder(ctx, name) {
		if !k.wakeBuilder(ctx, name) {
			return ""
		}
		return name
	}
	if arch == defaultArch {
		fallback := builderName(repoURL)
		if k.wakeBuilder(ctx, fallback) {
			return fallback
		}
	}
	return ""
}

func (k *k8sClient) hasBuilder(ctx context.Context, name string) bool {
	if k.dyn == nil {
		return false
	}
	_, err := k.builderReplicas(ctx, name)
	return err == nil
}

// builderReplicas is builder's desired replicas, read through its scale
// subresource: the one view of a builder cloud's Role grants. A Scale at zero
// omits spec.replicas.
func (k *k8sClient) builderReplicas(ctx context.Context, name string) (int64, error) {
	s, err := k.dyn.Resource(k8s.Deployments).Namespace(k.buildNS).Get(ctx, name, metav1.GetOptions{}, "scale")
	if err != nil {
		return 0, err
	}
	n, _, _ := unstructured.NestedInt64(s.Object, "spec", "replicas")
	return n, nil
}

// builders is the repositories CLOUD_PLATFORM_BUILDERS names, by clone URL.
func builders() []string {
	return strings.FieldsFunc(env.Or("CLOUD_PLATFORM_BUILDERS", ""), func(r rune) bool { return r == ',' || r == ' ' })
}

// refTrusted reports whether ref is a full SHA, on a host that holds the
// estate's repositories under their own path (mirrored), that the repository
// publishes from (refPublished).
func refTrusted(ctx context.Context, org, repoURL, ref string) bool {
	if !env.IsCommit(ref) || !mirrored(gitHost("https://"+repoKey(repoURL))) {
		return false
	}
	commit, _ := refPublished(ctx, org, repoURL, ref)
	return commit == ref
}

// refPublished is the commit ref names when ref is one the maintainers of
// repoURL publish from: its default branch, a protected branch, or a tag or a
// full commit one of those contains. GitHub answers, the home both spellings of
// an estate repository mirror, through the platform App's installation
// (publishedCommit), and every doubt is "": an error says GitHub did not judge.
func refPublished(ctx context.Context, org, repoURL, ref string) (string, error) {
	owner, name, ok := strings.Cut(repoSlug("https://"+repoKey(repoURL)), "/")
	if !ok || strings.TrimSpace(ref) == "" {
		return "", nil
	}
	return publishedCommit(ctx, org, owner, name, ref)
}

// wakeBuilder makes builder run one pod and reports whether a client may be
// sent to it: it is Ready, or it was asleep and is now waking, or its pod is
// younger than builderWake and still starting. A builder whose pod has been up
// that long and is not Ready is broken, and the build runs in a private daemon.
// Any read or write the door may not make is a no.
func (k *k8sClient) wakeBuilder(ctx context.Context, name string) bool {
	if k.dyn == nil {
		return false
	}
	n, err := k.builderReplicas(ctx, name)
	if err != nil {
		return false
	}
	if n == 0 {
		return k.scaleBuilder(ctx, name, 1) == nil
	}
	pods, ok := k.builderPods(ctx, name)
	if !ok {
		return false
	}
	return len(pods) == 0 || slices.ContainsFunc(pods, func(p unstructured.Unstructured) bool {
		return ready(p) || time.Since(p.GetCreationTimestamp().Time) < builderWake
	})
}

// builderWake bounds a builder's start: a node to boot, the image pulled, the
// daemon up. It is builderScript's wait.
const builderWake = 10 * time.Minute

// scaleBuilder sets builder's replicas through its scale subresource, the one
// write to a builder the build door admits from cloud.
func (k *k8sClient) scaleBuilder(ctx context.Context, name string, replicas int) error {
	patch := fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas)
	_, err := k.dyn.Resource(k8s.Deployments).Namespace(k.buildNS).Patch(ctx, name, k8stypes.MergePatchType,
		[]byte(patch), metav1.PatchOptions{FieldManager: "cloud-platform"}, "scale")
	return err
}

// sleepBuilders puts back to zero replicas every awake builder whose pods are
// older than builderIdle and that has no client Job running or made within
// builderIdle, so its node goes back to the autoscaler. The reconciler calls it
// each tick and logs what it could not put to sleep.
func (k *k8sClient) sleepBuilders(ctx context.Context) error {
	if k.dyn == nil {
		return nil
	}
	var errs []error
	for _, repo := range builders() {
		for _, name := range []string{
			builderName(repo),
			builderNameForArch(repo, "amd64"),
			builderNameForArch(repo, "arm64"),
		} {
			if err := k.sleepBuilder(ctx, name); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// sleepBuilder puts one builder to sleep when it is idle. Another replica may
// make a client Job between the look and the sleep; launchBuild wakes the
// builder again once its Job exists, and this looks again once the builder
// sleeps, so whichever comes second sees the other and the builder is awake.
func (k *k8sClient) sleepBuilder(ctx context.Context, name string) error {
	n, err := k.builderReplicas(ctx, name)
	if apierrors.IsNotFound(err) {
		return nil // not declared here
	}
	if err != nil {
		return fmt.Errorf("read its scale: %w", err)
	}
	if n == 0 {
		return nil
	}
	pods, ok := k.builderPods(ctx, name)
	if !ok {
		return errors.New("list its pods")
	}
	if slices.ContainsFunc(pods, func(p unstructured.Unstructured) bool { return lately(&p) }) {
		return nil
	}
	if used, err := k.builderUsed(ctx, name); err != nil || used {
		return err
	}
	if err := k.scaleBuilder(ctx, name, 0); err != nil {
		return err
	}
	if used, err := k.builderUsed(ctx, name); err != nil || used {
		return errors.Join(err, k.scaleBuilder(ctx, name, 1))
	}
	return nil
}

// lately is an object made within builderIdle.
func lately(o metav1.Object) bool { return time.Since(o.GetCreationTimestamp().Time) < builderIdle }

// builderUsed reports whether builder has a client Job running or made within
// builderIdle.
func (k *k8sClient) builderUsed(ctx context.Context, name string) (bool, error) {
	jobs, err := k.dyn.Resource(jobsGVR).Namespace(k.buildNS).List(ctx, metav1.ListOptions{LabelSelector: builderLabel + "=" + name})
	if err != nil {
		return false, fmt.Errorf("list its clients: %w", err)
	}
	return slices.ContainsFunc(jobs.Items, func(j unstructured.Unstructured) bool { return !jobFinished(&j) || lately(&j) }), nil
}

// builderPods is a builder's pods that are not being deleted.
func (k *k8sClient) builderPods(ctx context.Context, name string) ([]unstructured.Unstructured, bool) {
	list, err := k.dyn.Resource(k8s.Pods).Namespace(k.buildNS).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=" + name})
	if err != nil {
		return nil, false
	}
	return slices.DeleteFunc(list.Items, func(p unstructured.Unstructured) bool { return p.GetDeletionTimestamp() != nil }), true
}

// ready is a pod whose Ready condition is True: for a builder, its daemon
// answers on the unix socket and its accept probe got in over mTLS with a
// client certificate, the path every client takes.
func ready(p unstructured.Unstructured) bool {
	conds, _, _ := unstructured.NestedSlice(p.Object, "status", "conditions")
	return slices.ContainsFunc(conds, func(c any) bool {
		m, _ := c.(map[string]any)
		return m["type"] == "Ready" && m["status"] == "True"
	})
}

// onBuilder is cmd, the private-daemon argv buildFrontendCmdRev wrote, sent to
// builder instead: builderScript replaces buildctl-daemonless.sh, and the layer
// cache flags are dropped, because the builder's own store is the cache.
func onBuilder(cmd []any, builder, ns string) []any {
	out := []any{"/bin/sh", "-c", builderScript, "builder", builderAddr(builder, ns)}
	for i := 1; i < len(cmd); i++ {
		if s, _ := cmd[i].(string); s == "--import-cache" || s == "--export-cache" {
			i++
			continue
		} else if strings.HasPrefix(s, "--import-cache=") || strings.HasPrefix(s, "--export-cache=") {
			continue
		}
		out = append(out, cmd[i])
	}
	return out
}

// asClient makes an estate build Job the client of builder.
//
// What a solve needs from its pod stays: the argv, the registry credential and
// the build secrets, each still read here and served to the daemon over the
// session. Drop the state volume and object-store key, and reduce CPU requests
// because the builder holds the cache and does the work. The pod carries builderLabel and
// nothing else, so it reaches the builder and not the object store.
func asClient(job *unstructured.Unstructured, builder string) {
	job.Object["metadata"].(map[string]any)["labels"].(map[string]any)[builderLabel] = builder
	tpl := job.Object["spec"].(map[string]any)["template"].(map[string]any)
	tpl["metadata"] = map[string]any{"labels": map[string]any{builderLabel: builder}}
	pod := podSpec(job.Object)
	pod["securityContext"] = hardenedPodSecurityContext(buildkitUID, buildkitGID, true)
	pod["volumes"] = append(slices.DeleteFunc(pod["volumes"].([]any), named("buildkitd")), map[string]any{
		"name": "certs",
		// 0440 with fsGroup 1000: the files are root's, and the group bit is what
		// lets uid 1000 open the key.
		"secret": map[string]any{"secretName": builder + "-client-tls", "defaultMode": int64(0o440)},
	})
	c := pod["containers"].([]any)[0].(map[string]any)
	c["env"] = slices.DeleteFunc(c["env"].([]any), func(e any) bool {
		switch e.(map[string]any)["name"] {
		case "BUILDKITD_FLAGS", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY":
			return true
		}
		return false
	})
	c["volumeMounts"] = append(slices.DeleteFunc(c["volumeMounts"].([]any), named("buildkitd")),
		map[string]any{"name": "certs", "mountPath": builderCerts, "readOnly": true})
	// A client streams a context and a log: a fraction of a core and little memory.
	c["resources"] = map[string]any{
		"requests": map[string]any{"cpu": "100m", "memory": "128Mi", "ephemeral-storage": "64Mi"},
		"limits":   map[string]any{"cpu": "1", "memory": "512Mi", "ephemeral-storage": "1Gi"},
	}
	// A client needs no writable root filesystem.
	sc := hardenedContainerSecurityContext(buildkitUID, buildkitGID)
	sc["readOnlyRootFilesystem"] = true
	c["securityContext"] = sc
}

// named matches a volume or a mount by name.
func named(name string) func(any) bool {
	return func(v any) bool { return v.(map[string]any)["name"] == name }
}
