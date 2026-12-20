// Copyright © 2026 Hanzo AI. MIT License.

package host

import (
	"cmp"
	"fmt"
	"net/http"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/manifest/profile"
	"hanzo.ai/cloud/openapi"
	"hanzo.ai/cloud/sdk/env"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/object"
	"zap-proto.io/zip"
)

// defaultProfile is the process's CLOUD_PROFILE fallback when unset.
// cmd/cloud leaves it at Full; cmd/cloud-core sets it to Core before Main.
var defaultProfile atomic.Uint32

// SetDefaultProfile configures the profile used when CLOUD_PROFILE is empty.
func SetDefaultProfile(p profile.Profile) {
	if p != profile.Core && p != profile.Full {
		panic(fmt.Sprintf("host.SetDefaultProfile: invalid profile %s", p))
	}
	defaultProfile.Store(uint32(p))
}

func getDefaultProfile() profile.Profile {
	if p := profile.Profile(defaultProfile.Load()); p == profile.Core || p == profile.Full {
		return p
	}
	return profile.Full
}

func selectApps(catalog []manifest.App, p profile.Profile, spec string) ([]manifest.App, error) {
	return profile.Resolve(catalog, p, spec)
}

// applyCoreEmbeddedDefaults sets embedded single-box defaults for the Core
// profile in non-production environments, only when each knob is unset and no
// cluster backend env is configured. Production/mainnet and cluster configs
// are never modified.
func applyCoreEmbeddedDefaults(p profile.Profile, selected []manifest.App, listenAddr string) {
	if p != profile.Core || object.Production() {
		return
	}
	setDefault := func(k, v string) {
		if _, set := os.LookupEnv(k); !set {
			_ = os.Setenv(k, v)
		}
	}
	hasSQL := env.Or("CLOUD_SQL_DSN", "") != ""
	if !hasSQL && !cloud.IAMStoreShared(env.Or(cloud.IAMStoreEnv, "")) {
		setDefault("IAM_DEV_BOOTSTRAP", "1")
	}
	if env.Or("CLOUD_OIDC_DISCOVERY", "") == "" && env.Or("CLOUD_IAM_ISSUER", "") == "" && env.Or("IAM_ISSUER", "") == "" && listenAddr != "" {
		if host, port, err := net.SplitHostPort(listenAddr); err == nil && port != "" {
			if host == "" || host == "0.0.0.0" || host == "::" {
				host = "127.0.0.1"
			}
			setDefault("CLOUD_OIDC_DISCOVERY", "http://"+net.JoinHostPort(host, port)+"/.well-known/openid-configuration")
		}
	}
	setDefault("CLOUD_BASE_EMBED", "1")
	if env.Or(object.ConfigEnv, "") == "" {
		setDefault(object.LocalEnv, "local")
	}
	if env.Or("DATASTORE_ADDR", "") == "" && env.Or("CLOUD_PUBSUB_URL", "") == "" {
		setDefault("CLOUD_EVENT_STORE", "local")
	}
	if !hasSQL {
		setDefault("CLOUD_TASK_STORE", "local")
	}
	if !hasApp(selected, "admin") && !hasApp(selected, "audit") {
		setDefault("CLOUD_AUDIT_LOCAL", "1")
	}
}

func hasApp(apps []manifest.App, name string) bool {
	for _, a := range apps {
		if a.Name == name {
			return true
		}
	}
	return false
}

// isHostPath reports whether path is owned directly by the host process (probes,
// discovery, index, GraphQL, MCP, signed local object URLs) and must never be
// claimed by plugin wake or disabled-plugin rejection.
func isHostPath(path string) bool {
	switch path {
	case "", "/", "/healthz", "/health", "/readyz",
		"/v1", "/v1/", "/v1/health", "/v1/openapi.json", "/v1/platform/capabilities",
		"/v1/graphql", manifest.MCPPath, "/mcp":
		return true
	}
	return openapi.Host(path) || strings.HasPrefix(path, object.Prefix)
}

type profileRoute struct {
	prefix  string
	app     string
	enabled bool
}

// notEnabledMiddleware answers 404 not_enabled for requests whose longest
// matching non-coresident catalog prefix belongs to an unselected app. Without
// this guard, a disabled prefix would fall through to an enabled broader prefix
// (such as ai's /v1) or the console SPA.
func notEnabledMiddleware(catalog, selected []manifest.App) zip.Handler {
	on := make(map[string]bool, len(selected))
	for _, a := range selected {
		on[a.Name] = true
	}
	routes := make([]profileRoute, 0, len(catalog))
	for _, a := range catalog {
		if a.Coresident {
			continue
		}
		enabled := on[a.Name]
		for _, pre := range a.Prefixes {
			if pre != "" {
				routes = append(routes, profileRoute{
					prefix:  pre,
					app:     a.Name,
					enabled: enabled,
				})
			}
		}
	}
	// Longest prefix first so a more specific enabled app (e.g. /v1/iam) beats
	// a broader disabled catch-all (e.g. /v1), and vice versa.
	slices.SortFunc(routes, func(a, b profileRoute) int {
		if d := cmp.Compare(len(b.prefix), len(a.prefix)); d != 0 {
			return d
		}
		if a.enabled != b.enabled {
			if a.enabled {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.app, b.app)
	})
	return func(c *zip.Ctx) error {
		path := c.Path()
		if isHostPath(path) {
			return c.Next()
		}
		for _, r := range routes {
			if matchesPrefix(path, r.prefix) {
				if r.enabled {
					return c.Next()
				}
				return c.JSON(http.StatusNotFound, map[string]string{
					"error":   "not_enabled",
					"code":    "not_enabled",
					"plugin":  r.app,
					"message": fmt.Sprintf("plugin %q is not enabled in this process", r.app),
				})
			}
		}
		return c.Next()
	}
}
