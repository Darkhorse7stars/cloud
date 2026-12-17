package platform

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/env"
)

const factoryTokenPath = "/run/hanzo/factory/token"

// buildScope is everything a build's identity is for: cloning source and reading
// packages from the forge, never writing either. IAM grants it only to a workload
// application that declares both scopes, and `cloud secret token` writes no token
// IAM did not grant them on. A token carrying exactly these is confined to reads
// on this deployment's own surfaces too (sdk repo_scope.go).
const buildScope = "read:repository read:package"

func factoryTokenImage() string { return env.Or("CLOUD_FACTORY_TOKEN_IMAGE", "") }

// iamOrigin is the IAM a build's init container exchanges its assertion at, and the audience that
// assertion names: this deployment's issuer.
func iamOrigin() string {
	return brand.Issuer(env.Or("CLOUD_IAM_ISSUER", ""), cloud.Brand())
}

// audienceTTL is how long the forge's answer to "which audience" is held before
// it is asked again.
const audienceTTL = 5 * time.Minute

// forgeAudience is the audience the forge names for itself (forge.Discover), the
// `aud` every build token is minted for. It is asked at each identity-bearing
// launch (bindForge) and held between asks; a forge that answered once and is
// briefly unreachable keeps its answer, since its ROOT_URL did not move with it.
var forgeAudience struct {
	sync.Mutex
	value string
	at    time.Time
}

// bindForge readies a build that will carry the build identity, before any Job
// exists: the mint image pinned by digest, and the audience the token is bound to
// named by the forge itself. A build whose token could not be bound to the forge
// is refused here rather than minted for some other audience.
func bindForge(ctx context.Context) error {
	if !strings.Contains(factoryTokenImage(), "@sha256:") {
		return errors.New("platform: a build that reads the forge needs CLOUD_FACTORY_TOKEN_IMAGE pinned by digest")
	}
	forgeAudience.Lock()
	defer forgeAudience.Unlock()
	if forgeAudience.value != "" && time.Since(forgeAudience.at) < audienceTTL {
		return nil
	}
	a, err := forge.Discover(ctx, nil, forgeHost, iamOrigin())
	switch {
	case err == nil:
		forgeAudience.value, forgeAudience.at = a.Audience, time.Now()
	case forgeAudience.value == "":
		return fmt.Errorf("platform: no build token can be bound to the forge at %s: %w", forgeHost, err)
	}
	return nil
}

// carriesIdentity reports whether a build handed secrets carries the build
// identity: whether its Job mints a forge token at all.
func carriesIdentity(secrets []solveSecret) bool {
	return slices.ContainsFunc(secrets, func(s solveSecret) bool { return s.identity })
}

// bindIdentity is bindForge for a build handed secrets, which needs it only when
// it carries the build identity.
func bindIdentity(ctx context.Context, secrets []solveSecret) error {
	if !carriesIdentity(secrets) {
		return nil
	}
	return bindForge(ctx)
}

// heldAudience is the audience bindForge last learned.
func heldAudience() string {
	forgeAudience.Lock()
	defer forgeAudience.Unlock()
	return forgeAudience.value
}

// A build may read source and packages using its workload's native Hanzo IAM
// identity. Only the factory-identity init container receives the projected
// assertion; the solve receives the short-lived native IAM bearer on tmpfs.
// Neither the control-plane credential nor a Secrets API write is needed.
func addFactoryIdentity(pod map[string]any) {
	if sa := strings.TrimSpace(env.Or("CLOUD_FACTORY_BUILD_SA", "")); sa != "" {
		pod["serviceAccountName"] = sa
	}
	pod["automountServiceAccountToken"] = false
	pod["imagePullSecrets"] = []any{map[string]any{"name": "ghcr-secret"}}
	pod["volumes"] = append(pod["volumes"].([]any),
		map[string]any{"name": "factory-assertion", "projected": map[string]any{"sources": []any{map[string]any{"serviceAccountToken": map[string]any{"path": "token", "audience": iamOrigin(), "expirationSeconds": int64(3600)}}}}},
		map[string]any{"name": "factory-identity", "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "1Mi"}})
	init := map[string]any{
		"name":            "factory-identity",
		"image":           factoryTokenImage(),
		"command":         tokenCommand(),
		"env":             []any{envVar("HANZO_IAM_URL", iamOrigin()), envVar("HANZO_SA_TOKEN", "/run/hanzo/assertion/token")},
		"volumeMounts":    []any{map[string]any{"name": "factory-assertion", "mountPath": "/run/hanzo/assertion", "readOnly": true}, factoryIdentityMount(false)},
		"securityContext": confined(),
		"resources":       map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "32Mi"}, "limits": map[string]any{"cpu": "1", "memory": "128Mi"}},
	}
	old, _ := pod["initContainers"].([]any)
	pod["initContainers"] = append([]any{init}, old...)
}

// tokenCommand is the init container's argv: mint buildScope for the forge's own
// audience. --resource is always rendered; `cloud secret token` refuses an empty
// one, so a spec rendered without a bound audience mints nothing.
func tokenCommand() []any {
	return []any{"/cloud", "secret", "token", "--out", factoryTokenPath, "--scope", buildScope, "--resource", heldAudience()}
}

func factoryIdentityMount(readOnly bool) map[string]any {
	return map[string]any{"name": "factory-identity", "mountPath": "/run/hanzo/factory", "readOnly": readOnly}
}
