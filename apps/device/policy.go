package device

import "strings"

// Provider policy (HIP-1350, Provider policy & 2026-12-04 amendment). Each account
// has a set of route classes, fixed by Hanzo from the provider's own terms and
// enforced here, never chosen by a client. A change to this table is a HIP amendment.
//
//	desktop  may run a web session on the linked desktop, executed by the provider's
//	         unmodified official client on that machine; the credential never leaves it
//	local    runs only in the app that holds the login; not offered to web sessions
//	local_ai runs on a local private AI engine hosted on the linked desktop/CLI
//	key      runs from the user's own API key in KMS, from any session
const (
	classDesktop = "desktop"
	classLocal   = "local"
	classLocalAI = "local_ai"
	classKey     = "key"

	// Share scopes (HIP-1350 2026-12-04 opt-in team intelligence sharing).
	// Default is always "private" (fail-closed, owner only).
	sharePrivate = "private"
	shareDevices = "devices"
	shareTeam    = "team"
	shareOrg     = "org"
)

// loginClasses are the subscription logins whose provider ships remote control of
// its own official client. Every other login is local only.
var loginClasses = map[string][]string{
	"claude":  {classLocal, classDesktop},
	"codex":   {classLocal, classDesktop},
	"copilot": {classLocal, classDesktop},
}

// localAIProviders are local private AI engines that a desktop or CLI device may
// host and opt into sharing with the owner's devices or same-org teammates.
var localAIProviders = map[string]bool{
	"hanzod":       true,
	"hanzo-engine": true,
	"ollama":       true,
	"zen":          true,
	"zen-local":    true,
	"vllm":         true,
	"lmstudio":     true,
	"llama-cpp":    true,
	"mlx":          true,
}

// keyProviders are the providers a person may keep an API key for. Anything not
// listed takes no key.
var keyProviders = map[string]bool{
	"anthropic":  true,
	"openai":     true,
	"google":     true,
	"xai":        true,
	"openrouter": true,
	"opencode":   true,
	"kiro":       true,
}

// classes are the route classes of one account. Fail closed: a provider the table
// does not name is local, and every login on a browser source is local, because a
// browser is view-only.
func classes(provider, kind, sourceKind string) []string {
	switch {
	case kind == "key" && keyProviders[provider]:
		return []string{classKey}
	case (kind == "local_ai" || kind == "login") && (sourceKind == "desktop" || sourceKind == "cli") && localAIProviders[provider]:
		return []string{classLocal, classDesktop, classLocalAI}
	case kind == "login" && sourceKind == "desktop":
		if c, ok := loginClasses[provider]; ok {
			return append([]string(nil), c...)
		}
	}
	return []string{classLocal}
}

func has(cs []string, c string) bool {
	for _, x := range cs {
		if x == c {
			return true
		}
	}
	return false
}

func isValidShareScope(s string) bool {
	switch s {
	case sharePrivate, shareDevices, shareTeam, shareOrg:
		return true
	default:
		return false
	}
}

func isTeamShareScope(s string) bool {
	return s == shareTeam || s == shareOrg
}

func normalizeShareScope(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return sharePrivate
	}
	return s
}

// ownerLabel returns a safe, non-secret display handle for a device or account owner.
func ownerLabel(subject string) string {
	return strings.TrimSpace(subject)
}

// effectiveProviderShareScope resolves a provider's share scope, inheriting from
// its device's share_scope when the provider has no explicit override.
func effectiveProviderShareScope(deviceScope string, p prov) string {
	deviceScope = normalizeShareScope(deviceScope)
	if p.ShareScope != "" {
		return normalizeShareScope(p.ShareScope)
	}
	if isTeamShareScope(deviceScope) {
		if p.Kind == "local_ai" || p.Shared {
			return deviceScope
		}
		return sharePrivate
	}
	return deviceScope
}

// isProviderTeamShared reports whether a teammate in the same org may see and
// dispatch to provider p on a device whose share_scope is deviceScope.
// Fail-closed: a device not shared with the team/org exposes no providers, and an
// explicit provider share_scope of private/devices overrides device sharing.
func isProviderTeamShared(deviceScope string, p prov) bool {
	if !isTeamShareScope(normalizeShareScope(deviceScope)) {
		return false
	}
	if p.ShareScope != "" {
		return isTeamShareScope(normalizeShareScope(p.ShareScope))
	}
	return p.Kind == "local_ai" || p.Shared
}

// execShared reports that the owner of r opted in to teammates running work on it
// (HIP-1350, opt-in team intelligence sharing): the device is shared with the team
// or the org AND one of its providers was explicitly offered, by the person's own
// choice (Shared, default off) and not by a scope the device merely inherits. A
// local engine alone does not count: offering teammates a model is not permission to
// run commands on the machine. A fleet device is the org's, never a person's to share.
func execShared(r row) bool {
	if fleet(r.Subject) || !isTeamShareScope(normalizeShareScope(r.ShareScope)) {
		return false
	}
	for _, p := range r.Providers {
		if p.Shared && isProviderTeamShared(r.ShareScope, p) {
			return true
		}
	}
	return false
}

// hostName is the name work is queued under for a device named raw: the first DNS
// label, lowercased to ASCII letters and digits, with runs of `-` and `_` folded to
// one `-`. It is the rule a worker applies to its own hostname when it names its
// queues (hanzod tasks_worker sanitize_hostname), so a queue and a device meet on
// the same string whatever case or domain the machine reports.
func hostName(raw string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.TrimSpace(raw) {
		if r == '.' {
			break
		}
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z':
			b.WriteRune(r)
			dash = false
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + 'a' - 'A')
			dash = false
		case (r == '-' || r == '_') && b.Len() > 0 && !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	if name := strings.TrimRight(b.String(), "-"); name != "" {
		return name
	}
	return "machine"
}
