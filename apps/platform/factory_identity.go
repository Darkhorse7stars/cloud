package platform

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/env"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const factoryTokenPath = "/run/hanzo/factory/token"

// buildScope is everything a build's identity is for: cloning source and reading
// packages from the forge, never writing either. IAM grants it only to a workload
// application that declares both scopes, and `cloud secret token` writes no token
// IAM did not grant them on. A token carrying exactly these is confined to reads
// on this deployment's own surfaces too (sdk repo_scope.go).
const buildScope = "read:repository read:package"

// iamOrigin is the IAM a build's init container exchanges its assertion at, and the audience that
// assertion names: this deployment's issuer.
func iamOrigin() string {
	return brand.Issuer(env.Or("CLOUD_IAM_ISSUER", ""), cloud.Brand())
}

// audienceTTL is how long the forge's answer is used without asking again. While
// the forge cannot be asked, the last answer is used for one more interval at
// most; after that a build that would carry the identity is refused.
const audienceTTL = 5 * time.Minute

// retryFloor is the wait after a failed ask; each further failure doubles it, up
// to audienceTTL, so an unreachable forge is asked about once per wait rather than
// once per launch.
const retryFloor = 5 * time.Second

// door is what every build that carries the build identity is bound to: the image
// its token is minted with and the forge's answer to "which audience".
//
// The image is this process's own (ownImage). The mint and the server that
// renders its argv are then one commit by construction, so a flag the server
// renders is a flag the mint knows.
//
// The answer is asked at most once at a time (bindForge). Launches that arrive
// while it is asked use a held answer still inside its interval, or wait for
// the one ask in flight; none dials the forge itself.
var door struct {
	sync.Mutex
	image  string
	forge  forge.Authority
	at     time.Time     // when forge was answered
	asking chan struct{} // closed when the ask in flight ends; nil when none is
	retry  time.Time     // no ask before this, after a failure
	wait   time.Duration // the wait the last failure set
	err    error         // why the last ask failed
}

// bindForge readies a build that will carry the build identity, before any Job
// exists: the image that mints its token, named by digest, and the audience the
// token is bound to, named by the forge itself. A build whose token could not be
// bound to the forge is refused here rather than minted for some other audience.
func (k *k8sClient) bindForge(ctx context.Context) error {
	if err := k.bindImage(ctx); err != nil {
		return err
	}
	for {
		door.Lock()
		age := time.Since(door.at)
		held := door.forge.Audience != ""
		if held && age < audienceTTL {
			door.Unlock()
			return nil
		}
		usable := held && age < 2*audienceTTL
		if door.asking == nil && !time.Now().Before(door.retry) {
			done := make(chan struct{})
			door.asking = done
			door.Unlock()
			// The ask is the deployment's, not this launch's: a caller that gives
			// up does not fail it for the launches waiting on it.
			a, err := forge.Discover(context.WithoutCancel(ctx), nil, forgeHost, iamOrigin())
			door.Lock()
			door.asking = nil
			close(done)
			if err == nil {
				door.forge, door.at, door.retry, door.wait, door.err = a, time.Now(), time.Time{}, 0, nil
				door.Unlock()
				return nil
			}
			door.wait = min(max(2*door.wait, retryFloor), audienceTTL)
			door.retry, door.err = time.Now().Add(door.wait), err
			door.Unlock()
			if usable {
				return nil
			}
			return unbound(err)
		}
		if usable {
			door.Unlock()
			return nil
		}
		wait, err := door.asking, door.err
		door.Unlock()
		if wait == nil {
			return unbound(err)
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func unbound(err error) error {
	return fmt.Errorf("platform: no build token can be bound to the forge at %s: %w", forgeHost, err)
}

// bindImage names the image the build token is minted with: this process's own,
// resolved once (a running container's image does not change).
func (k *k8sClient) bindImage(ctx context.Context) error {
	door.Lock()
	held := door.image
	door.Unlock()
	if held != "" {
		return nil
	}
	img, err := k.ownImage(ctx)
	if err != nil {
		return fmt.Errorf("platform: a build that reads the forge mints its token with this deployment's own image, which cannot be named: %w", err)
	}
	door.Lock()
	door.image = img
	door.Unlock()
	return nil
}

// self is the pod this process runs as: the name the downward API hands it
// (CLOUD_POD_NAME, else POD_NAME, as sdk/config.go reads it) and the namespace
// its service account was mounted in. Never the hostname: a pod on the host
// network shares the node's, and would name the node.
type self struct{ name, namespace string }

func selfPod() self {
	ns, _ := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	return self{name: strings.TrimSpace(cmp.Or(env.Or("CLOUD_POD_NAME", ""), env.Or("POD_NAME", ""))), namespace: strings.TrimSpace(string(ns))}
}

// ownImage is the image this process runs, as the digest the kubelet pulled: the
// repository and manifest digest of the pod's `cloud` container (its only one
// otherwise), read from its status. Never a tag.
func (k *k8sClient) ownImage(ctx context.Context) (string, error) {
	if err := k.ready(); err != nil {
		return "", err
	}
	if k.self.name == "" || k.self.namespace == "" {
		return "", errors.New("this process does not know its pod: CLOUD_POD_NAME (downward API metadata.name) is unset")
	}
	pod, err := k.dyn.Resource(k8s.Pods).Namespace(k.self.namespace).Get(ctx, k.self.name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("read pod %s/%s: %w", k.self.namespace, k.self.name, err)
	}
	return podImage(pod)
}

// podImage is the pulled image of the pod's `cloud` container, or of its only
// container, as repository@sha256:digest.
func podImage(pod *unstructured.Unstructured) (string, error) {
	raw, _, _ := unstructured.NestedSlice(pod.Object, "status", "containerStatuses")
	var ids []string
	for _, c := range raw {
		m, _ := c.(map[string]any)
		id, _ := m["imageID"].(string)
		id = strings.TrimPrefix(id, "docker-pullable://")
		if m["name"] == "cloud" {
			ids = []string{id}
			break
		}
		ids = append(ids, id)
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("pod %s runs %d containers and none is named cloud", pod.GetName(), len(ids))
	}
	repo, digest, ok := strings.Cut(ids[0], "@sha256:")
	if !ok || repo == "" || len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
		return "", fmt.Errorf("pod %s reports image %q, not a repository@sha256 digest", pod.GetName(), ids[0])
	}
	return ids[0], nil
}

// carriesIdentity reports whether a build handed secrets carries the build
// identity: whether its Job mints a forge token at all.
func carriesIdentity(secrets []solveSecret) bool {
	return slices.ContainsFunc(secrets, func(s solveSecret) bool { return s.identity })
}

// bindIdentity is bindForge for a build handed secrets, which needs it only when
// it carries the build identity.
func (k *k8sClient) bindIdentity(ctx context.Context, secrets []solveSecret) error {
	if !carriesIdentity(secrets) {
		return nil
	}
	return k.bindForge(ctx)
}

// held is what bindForge last bound: the mint image and the forge's answer.
func held() (string, forge.Authority) {
	door.Lock()
	defer door.Unlock()
	return door.image, door.forge
}

// readerAccount is the ServiceAccount in the build namespace an estate build of
// org runs as: org's own reader, `<org>-reader`. IAM maps it to org
// (IAM_WORKLOADS) and mints for the application `<org>-<account>`, which declares
// buildScope and is seated on the forge only in org's own namespaces
// (forge.Namespaces). One org's build reads nothing another org holds.
func readerAccount(org string) string { return org + "-reader" }

// A build may read source and packages using its org's own native Hanzo IAM
// identity (readerAccount). Only the factory-identity init container receives the
// projected assertion; the solve receives the short-lived native IAM bearer on
// tmpfs. Neither the control-plane credential nor a Secrets API write is needed.
func addFactoryIdentity(pod map[string]any, org string) {
	image, _ := held()
	pod["serviceAccountName"] = readerAccount(org)
	pod["automountServiceAccountToken"] = false
	pod["imagePullSecrets"] = []any{map[string]any{"name": "ghcr-secret"}}
	pod["volumes"] = append(pod["volumes"].([]any),
		map[string]any{"name": "factory-assertion", "projected": map[string]any{"sources": []any{map[string]any{"serviceAccountToken": map[string]any{"path": "token", "audience": iamOrigin(), "expirationSeconds": int64(3600)}}}}},
		map[string]any{"name": "factory-identity", "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "1Mi"}})
	init := map[string]any{
		"name":            "factory-identity",
		"image":           image,
		"command":         tokenCommand(),
		"env":             []any{envVar("HANZO_IAM_URL", iamOrigin()), envVar("HANZO_SA_TOKEN", "/run/hanzo/assertion/token")},
		"volumeMounts":    []any{map[string]any{"name": "factory-assertion", "mountPath": "/run/hanzo/assertion", "readOnly": true}, factoryIdentityMount(false)},
		"securityContext": confined(),
		// The mint is this image's whole /cloud binary, whose cold start alone
		// reaches 128Mi resident; 256Mi leaves it headroom.
		"resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "32Mi"}, "limits": map[string]any{"cpu": "1", "memory": "256Mi"}},
	}
	old, _ := pod["initContainers"].([]any)
	pod["initContainers"] = append([]any{init}, old...)
}

// tokenCommand is the init container's argv: this image's own `cloud secret
// token`, minting buildScope for the forge's own audience. --resource is always
// rendered; `cloud secret token` refuses an empty one, so a spec rendered
// without a bound audience mints nothing.
func tokenCommand() []any {
	_, f := held()
	return []any{"/cloud", "secret", "token", "--out", factoryTokenPath, "--scope", buildScope, "--resource", f.Audience}
}

func factoryIdentityMount(readOnly bool) map[string]any {
	return map[string]any{"name": "factory-identity", "mountPath": "/run/hanzo/factory", "readOnly": readOnly}
}
