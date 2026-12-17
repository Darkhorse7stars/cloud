package cloud

// Standard OAuth read-only repository/package scope confinement
// (`read:repository`, `read:package`). Confinement is driven strictly by the
// verified OAuth `scope` claim — never by hardcoded client or subject names.

import (
	"net/http"
	"slices"
	"strings"

	"zap-proto.io/zip"
)

const (
	scopeReadRepository = "read:repository"
	scopeReadPackage    = "read:package"
)

// identityScopes say whom a token is about, never what it reaches (OpenID
// Connect Core §5.4, §11).
var identityScopes = []string{"openid", "profile", "email", "address", "phone", "offline_access"}

// reachOf is what a scope says a token reaches here: every scope it names but
// the identity scopes. It is the one reading of a scope at this boundary, so
// openid widens and narrows nothing: a token is confined by what else it names
// (read-only repository and package reads, or the GrantKinds of Grant.Reach), and
// one that names nothing else is its whole principal. A mint asks for what it
// means to reach; a machine that Boots asks openid and is its application's
// whole principal, which its application declaring openid permits.
func reachOf(scope string) Grant {
	return slices.DeleteFunc(ParseGrant(scope), func(s string) bool { return slices.Contains(identityScopes, s) })
}

// isRepoReadScoped reports whether verified claims carry a non-empty OAuth
// `scope` consisting exclusively of standard read-only repository/package
// scopes (`read:repository`, `read:package`).
func isRepoReadScoped(c *idClaims) bool {
	if c == nil {
		return false
	}
	return repoReadOnlyScopes(c.Scope)
}

func repoReadOnlyScopes(scope string) bool {
	fields := reachOf(scope)
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		switch f {
		case scopeReadRepository, scopeReadPackage:
		default:
			return false
		}
	}
	return true
}

// gitRepoReadLeaves are the read-only repository browsing subpaths under
// `/v1/git/repos/:name/<leaf>` permitted for a `read:repository` token.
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

// repoReadAllowed evaluates whether a token confined to `read:repository`
// and/or `read:package` may reach path (already normalized by RoutePath) with
// method and optional smart-HTTP ?service= query value.
func repoReadAllowed(scope, path, method, service string) error {
	fields := ParseGrant(scope)
	hasRepo := slices.Contains(fields, scopeReadRepository)
	hasPkg := slices.Contains(fields, scopeReadPackage)
	isRead := method == http.MethodGet || method == http.MethodHead

	// Identity authority discovery.
	if path == "/v1/identity-authority" && isRead {
		return nil
	}

	// Read-only artifact / package registry views (POST /v1/registry/token and
	// all other mutations stay refused).
	if hasPkg && isRead {
		switch path {
		case "/v1/registry/status", "/v1/registry/projects", "/v1/registry/images", "/v1/registry/tags", "/v1/registry/packages":
			return nil
		}
	}

	// Read-only git source & smart-HTTP fetch/clone.
	if hasRepo {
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
	}

	return zip.Errorf(http.StatusForbidden,
		"this read-only repository/package token may not reach %s %s",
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
