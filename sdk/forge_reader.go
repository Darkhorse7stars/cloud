package cloud

// forge_reader.go — confinement for read-only Forge build identities.
//
// Every estate build Job receives a short-lived IAM JWT exchanged from the
// `hanzo-build:forge-reader` ServiceAccount (`hanzo-forge-reader`, or
// `<org>-forge-reader` on white-label estates) so BuildKit and artifact prep can
// clone private repositories and pull packages from the Forge. Because that token
// is mounted into build pods and carried as a standard `type: application` JWT in
// the estate's org, an unconfined identity boundary would admit it to every
// org-scoped API surface (`/v1/billing/*`, `/v1/ci/*`, `/v1/platform/*`, doors).
//
// DECIDED AT THE BOUNDARY, before any subsystem or door sees the request: a
// forge-reader JWT reaches ONLY read-only git repository/clone endpoints,
// read-only package/artifact registry endpoints, and the Forge reader admission
// probe, and is refused with 403 Forbidden everywhere else.

import (
	"net/http"
	"slices"
	"strings"

	"zap-proto.io/zip"
)

const (
	// forgeReaderScope is an explicit confinement scope that restricts any token
	// carrying it to read-only Forge git and artifact/package reads. Like
	// ai:inference in confined.go, a confinement scope only ever narrows.
	forgeReaderScope = "forge:reader"

	// forgeReaderSuffix is the canonical workload client suffix derived by IAM
	// from the `forge-reader` ServiceAccount (`<org>-forge-reader`).
	forgeReaderSuffix = "-forge-reader"
	forgeReaderName   = "forge-reader"
)

// isForgeReader reports whether verified claims belong to a restricted
// read-only Forge source/package identity:
//
//   - any token carrying the explicit `forge:reader` scope;
//   - any machine/application JWT (`type: application`, not an API key) whose
//     client identity (`azp`, `sub`, `preferred_username`, or `name`) names
//     `forge-reader` or `<org>-forge-reader`;
//   - any machine/application JWT whose non-empty scope consists exclusively of
//     read-only Forge scopes (`forge:reader`, `read:repository`, `read:package`).
func isForgeReader(c *idClaims) bool {
	if c == nil {
		return false
	}
	if slices.Contains(strings.Fields(c.Scope), forgeReaderScope) {
		return true
	}
	if !appPrincipal(c) {
		return false
	}
	if isForgeReaderClient(c.Azp) ||
		isForgeReaderClient(c.Subject) ||
		isForgeReaderClient(c.PreferredUsername) ||
		isForgeReaderClient(c.Name) {
		return true
	}
	return forgeReadOnlyScopes(c.Scope)
}

func isForgeReaderClient(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	if _, after, ok := strings.Cut(id, "/"); ok {
		id = after
	}
	return id == forgeReaderName || strings.HasSuffix(id, forgeReaderSuffix)
}

func forgeReadOnlyScopes(scope string) bool {
	fields := strings.Fields(scope)
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		switch f {
		case forgeReaderScope, "read:repository", "read:package":
		default:
			return false
		}
	}
	return true
}

// gitRepoReadLeaves are the read-only repository browsing subpaths under
// `/v1/git/repos/:name/<leaf>` permitted for a forge-reader token.
var gitRepoReadLeaves = map[string]bool{
	"refs":    true,
	"tree":    true,
	"files":   true,
	"blob":    true,
	"commits": true,
	"readme":  true,
}

// gitControlSegments are static `/v1/git/<seg>` control-plane namespaces that
// are never a repository owner in smart-HTTP `/:org/:repo/*` routes.
var gitControlSegments = map[string]bool{
	"repos":     true,
	"keys":      true,
	"pools":     true,
	"runners":   true,
	"workflows": true,
	"runs":      true,
	"link":      true,
	"webhook":   true,
	"workspace": true,
	"usage":     true,
	"activity":  true,
}

// forgeReaderAllowed evaluates whether a forge-reader token may reach path
// (already normalized by RoutePath) with method and optional smart-HTTP
// ?service= query value.
func forgeReaderAllowed(path, method, service string) error {
	isRead := method == http.MethodGet || method == http.MethodHead

	// Forge reader admission check.
	if path == "/v1/identity-authority" && isRead {
		return nil
	}

	// Read-only artifact / package registry views (POST /v1/registry/token and
	// all other mutations stay refused).
	if UnderPrefix(path, "/v1/registry") && isRead {
		return nil
	}

	// Read-only git source & smart-HTTP fetch/clone.
	if path == "/v1/git" && isRead {
		return nil
	}
	if rest, ok := strings.CutPrefix(path, "/v1/git/"); ok {
		segs := strings.Split(rest, "/")
		// /v1/git/repos, /v1/git/repos/:name, /v1/git/repos/:name/<read-leaf>
		if segs[0] == "repos" && isRead {
			switch len(segs) {
			case 1:
				return nil
			case 2:
				if segs[1] != "" {
					return nil
				}
			case 3:
				if segs[1] != "" && gitRepoReadLeaves[segs[2]] {
					return nil
				}
			}
		}
		// Smart-HTTP ref advertisement for clone/fetch only:
		//   GET|HEAD /v1/git/:org/:repo/info/refs[?service=git-upload-pack]
		//   GET|HEAD /v1/git/:org/:project/:repo/info/refs[?service=git-upload-pack]
		if isRead && isGitSmartHTTPPath(segs, "info", "refs") {
			if service == "" || service == "git-upload-pack" {
				return nil
			}
		}
		// Smart-HTTP read-only pack negotiation (clone/fetch):
		//   POST /v1/git/:org/:repo/git-upload-pack
		//   POST /v1/git/:org/:project/:repo/git-upload-pack
		// git-receive-pack (push) is intentionally excluded.
		if method == http.MethodPost && isGitSmartHTTPPath(segs, "git-upload-pack") {
			return nil
		}
	}

	return zip.Errorf(http.StatusForbidden,
		"this forge-reader token is restricted to read-only git and artifact access; it may not reach %s %s",
		method, path)
}

func isGitSmartHTTPPath(segs []string, tail ...string) bool {
	if len(segs) < 2+len(tail) || len(segs) > 3+len(tail) {
		return false
	}
	if segs[0] == "" || gitControlSegments[segs[0]] {
		return false
	}
	prefixLen := len(segs) - len(tail)
	for i := 0; i < prefixLen; i++ {
		if segs[i] == "" {
			return false
		}
	}
	for i, want := range tail {
		if segs[prefixLen+i] != want {
			return false
		}
	}
	return true
}
