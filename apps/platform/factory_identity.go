package platform

import (
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/env"
)

const factoryTokenPath = "/run/hanzo/factory/token"

func nativeFactoryBuilds() bool { return env.Or("CLOUD_FACTORY_BUILD_AUTH", "legacy") == "iam" }

func factoryTokenImage() string { return env.Or("CLOUD_FACTORY_TOKEN_IMAGE", "") }

// iamOrigin is the IAM a build's init container exchanges its assertion at, and the audience that
// assertion names: this deployment's issuer.
func iamOrigin() string {
	return brand.Issuer(env.Or("CLOUD_IAM_ISSUER", ""), cloud.Brand())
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
		"command":         []any{"/cloud", "secret", "token", "--out", factoryTokenPath},
		"env":             []any{envVar("HANZO_IAM_URL", iamOrigin()), envVar("HANZO_SA_TOKEN", "/run/hanzo/assertion/token")},
		"volumeMounts":    []any{map[string]any{"name": "factory-assertion", "mountPath": "/run/hanzo/assertion", "readOnly": true}, factoryIdentityMount(false)},
		"securityContext": confined(),
		"resources":       map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "32Mi"}, "limits": map[string]any{"cpu": "1", "memory": "128Mi"}},
	}
	old, _ := pod["initContainers"].([]any)
	pod["initContainers"] = append([]any{init}, old...)
}

func factoryIdentityMount(readOnly bool) map[string]any {
	return map[string]any{"name": "factory-identity", "mountPath": "/run/hanzo/factory", "readOnly": readOnly}
}

func factoryIdentitySecret(s solveSecret) bool {
	return s.secret == forgeTokenSecret || s.secret == registryTokenSecret
}

func validFactoryTokenImage() bool {
	return strings.Contains(factoryTokenImage(), "@sha256:")
}
