package sync

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"hanzo.ai/cloud/forge"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/outbound"
)

// gitexec.go is the ONE client in this package that shells out to the `git` CLI,
// and it carries the hardening that used to live beside the embedded git store.
//
// The store moved to the forge; the hardening could not move with it, because
// the forge speaks git over the network and something on this side still has to
// run a client against an upstream a TENANT chose. That is the dangerous part
// and it always was: the upstream URL is attacker-influenced, the credential is
// ours, and the process runs in our pod. So every rule the retired object plane
// applied to a mirror fetch applies here, unchanged, and is written here so it
// cannot be lost when that package goes:
//
//   - an ARG SLICE, never a shell string, so a URL can never be interpreted;
//   - a MINIMAL environment (baseGitEnv) inheriting none of the server's
//     secrets, with system/global config and credential prompts disabled;
//   - a credential carried ONLY by env-injected http.extraHeader — never argv
//     (world-readable in /proc), never a URL (written to logs and reflogs);
//   - http/https only, redirects refused, so a source cannot smuggle a
//     file:///ext:: transport or bounce a fetch onto an internal address;
//   - an SSRF guard on every tenant-supplied host;
//   - pack subprocesses bounded in number and in memory, because index-pack
//     holds O(object-count) state in the pod's cgroup and the Go runtime cannot
//     see it;
//   - stderr captured through a capped buffer and redacted before it is read.

// gitBinary resolves the git executable once. A missing git is a hard,
// fail-closed error surfaced to the caller (the runtime image ships git).
var gitBinary = sync.OnceValues(func() (string, error) { return exec.LookPath("git") })

// stderrCap bounds how much of a git subprocess's stderr we retain for an error
// message — a chatty or hostile child can never balloon memory.
const stderrCap = 8 << 10

// packSem bounds how many pack subprocesses (fetch / push) run at once.
// index-pack and pack-objects each hold O(object-count) state plus delta caches
// in the SAME pod cgroup, so N concurrent multi-GB syncs would multiply RAM and
// OOM the pod. GIT_PACK_MAX_CONCURRENCY tunes it (default 1, floor 1): a sync is
// background work, so it waits its turn rather than holding a second index-pack
// in the serving process. A cheap ref list (ls-remote) is NOT gated — only the
// memory-heavy pack ops are.
var packSem = make(chan struct{}, packConcurrency())

func packConcurrency() int {
	n := 1
	if v := env.Or("GIT_PACK_MAX_CONCURRENCY", ""); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p >= 1 {
			n = p
		}
	}
	return n
}

// withPackSlot runs a pack op while holding a slot. A call cancelled while
// waiting fails fast rather than piling up.
func withPackSlot(ctx context.Context, fn func() error) error {
	select {
	case packSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-packSem }()
	return fn()
}

// baseGitEnv is the hardened, MINIMAL environment EVERY git subprocess runs
// under. It inherits NONE of the server's environment — no KMS material, no
// forge token leaking to a child — only PATH plus the isolation knobs:
//
//   - GIT_CONFIG_NOSYSTEM + GIT_CONFIG_GLOBAL=/dev/null: ignore /etc/gitconfig
//     and any ~/.gitconfig — no operator config, no credential helper, no LFS
//     smudge/clean filters.
//   - HOME=/nonexistent: belt-and-suspenders against a stray global config.
//   - GIT_TERMINAL_PROMPT=0: never block on an interactive credential prompt.
//   - GIT_NO_REPLACE_OBJECTS=1: ignore refs/replace remaps.
//   - LC_ALL=C: stable, parseable output — the rejection classifier reads it.
//
// The git CONFIG rides separately ([baseConfig]), because config is counted
// rather than named and a count can only be written once — see [gitCmd].
//
// PATH is passed through (it is not a secret) so git can find its helper
// executables (git-remote-https); the binary itself is resolved to an absolute
// path by gitBinary, so a child never re-resolves "git" via PATH.
func baseGitEnv() []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=/nonexistent",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"LC_ALL=C",
	}
}

// baseConfig is the git config EVERY subprocess here runs with.
//
// Memory bounds, and they are bounds on the two costs the Go runtime cannot see:
// pack generation (index-pack / pack-objects hold O(object-count) state plus
// delta caches in the pod's cgroup) and the object MMAP window. Both are
// proportional to REPOSITORY size rather than to the request, and an unbounded
// allocation in either is one GOMEMLIMIT does not govern — it lands as a kernel
// OOM kill of the whole process rather than as a failed sync.
//
// credential.helper is emptied here rather than on argv: no helper may run, on
// any invocation, including the ones that reach no remote.
func baseConfig() []string {
	return []string{
		"credential.helper=",
		// No background housekeeping, ever. A fetch or push runs `gc --auto`,
		// which DETACHES and keeps writing into the repository after the command
		// that triggered it returns — in a test that is RemoveAll racing a live
		// writer (ENOTEMPTY on the transit dir), and in a pod it is I/O nothing
		// accounted for. The transit repository is a cache; if it ever needs
		// compaction, deleting it is the compaction.
		"gc.auto=0",
		"maintenance.auto=false",
		"pack.threads=1",
		"pack.windowMemory=16m",
		"pack.deltaCacheSize=16m",
		"core.bigFileThreshold=16m",
		// index-pack resolves a thin fetch's deltas through this cache, 96m by
		// default, and it is most of its resident size on a medium repository.
		"core.deltaBaseCacheLimit=8m",
		"core.packedGitLimit=32m",
		"core.packedGitWindowSize=8m",
	}
}

// gitCmd builds a hardened git subprocess: `git <args...>` under the base
// environment and the base config. The ONE constructor, so the env hardening and
// the arg-slice discipline live in exactly one place.
//
// r is the remote this call reaches, or nil for a purely local one. A remote
// call additionally restricts the transport to http/https, refuses redirects
// (so a source can neither smuggle another transport nor bounce the transfer
// onto an internal address, nor carry the credential to a second host), and
// carries the credential as an env-injected header — never argv, never a URL.
//
// cfg is extra config for this one call, which is how the push adds its
// low-speed abort without a second environment builder — and a second builder is
// exactly what must not exist. git reads its env config BY COUNT
// (GIT_CONFIG_COUNT + KEY_n/VALUE_n) and os/exec keeps the LAST of a duplicated
// variable, so two builders each writing a count leaves only the last one's
// keys: the mmap bounds above were being dropped by a per-call builder that
// wrote GIT_CONFIG_COUNT=1. One list, numbered once, and that cannot recur.
func gitCmd(ctx context.Context, r *remote, cfg []string, args ...string) (*exec.Cmd, error) {
	bin, err := gitBinary()
	if err != nil {
		return nil, fmt.Errorf("git binary not found: %w", err)
	}
	env := baseGitEnv()
	all := append(baseConfig(), cfg...)
	if r != nil {
		env = append(env, "GIT_ALLOW_PROTOCOL=http:https")
		all = append(all, "protocol.version=2", "http.followRedirects=false")
		if hdr := credAuthHeader(r.URL, r.Cred); hdr != "" {
			all = append(all, "http.extraHeader=Authorization: Basic "+hdr)
		}
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(env, gitConfigEnv(all...)...)
	return cmd, nil
}

// ── the credential ───────────────────────────────────────────────────────────

// gitCred is a per-call basic-auth credential presented ONLY via the env-only
// http.extraHeader. User is the basic-auth username the host expects
// (x-access-token for GitHub and for the forge, oauth2 for GitLab); Token is the
// secret. A zero gitCred presents nothing: the call is anonymous, which is all a
// public source needs.
type gitCred struct {
	User  string
	Token string
}

// mirrorOutAllowHostsEnv (comma-separated) overrides the OUTBOUND target
// allowlist; empty ⇒ {github.com, gitlab.com}.
const mirrorOutAllowHostsEnv = "GIT_MIRROR_OUT_ALLOW_HOSTS"

// mirrorInAllowHostsEnv (comma-separated) overrides the INBOUND source
// allowlist — the hosts a CALLER-SUPPLIED credential may be offered to; empty ⇒
// {github.com, gitlab.com}.
const mirrorInAllowHostsEnv = "GIT_MIRROR_IN_ALLOW_HOSTS"

// credAuthHeader is the basic-auth credential one call presents: cred, over
// https only — so a token can never ride an http URL — except to a host
// [forge.Local] admits, which no machine outside the cluster can reach.
//
// A zero cred presents nothing. The credential is an ARGUMENT, chosen where it is
// known whose work this is: the forge end carries the deployment's machine
// credential ([forgeRemote]), and an upstream or downstream a tenant declared
// carries that tenant's grant or none ([upstream], [outboundCred]), so it reaches
// exactly what the tenant could reach itself.
func credAuthHeader(remoteURL string, cred gitCred) string {
	if cred.Token == "" || !confidential(remoteURL) {
		return "" // never send a token in clear to somewhere it could be read
	}
	return base64.StdEncoding.EncodeToString([]byte(cred.User + ":" + cred.Token))
}

// confidential reports whether a credential may be sent to this URL: https
// anywhere, or plain http to a host [forge.Local] admits — loopback, or a
// cluster service, which is how the forge's own pushes skip the public edge
// ([forge.TransferEnv]). No machine outside the cluster can reach either.
func confidential(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	return forge.Local(u.Hostname())
}

// gitConfigEnv encodes "key=value" pairs as git's GIT_CONFIG_COUNT/KEY_n/VALUE_n
// environment, so per-invocation config (credentials, redirect policy) passes
// WITHOUT argv and without a file — the ONE way this package injects git config.
func gitConfigEnv(kv ...string) []string {
	env := []string{fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(kv))}
	for i, pair := range kv {
		k, v, _ := strings.Cut(pair, "=")
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, k),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, v),
		)
	}
	return env
}

// mirrorBasicUser maps a host to the basic-auth username its token is presented
// with: GitLab takes "oauth2", GitHub and the forge take "x-access-token".
func mirrorBasicUser(host string) string {
	if strings.ToLower(host) == "gitlab.com" {
		return "oauth2"
	}
	return "x-access-token"
}

// ── the two URL gates ────────────────────────────────────────────────────────

// mirrorSource validates + hardens a tenant-supplied UPSTREAM URL. It must be a
// well-formed http/https URL with a host; any embedded userinfo is STRIPPED
// (credentials go via env only, never a ps-visible argv); and the host is
// SSRF-guarded so a tenant cannot point our fetch at an internal service (IMDS,
// cluster services). The subprocess additionally runs under
// GIT_ALLOW_PROTOCOL=http:https + http.followRedirects=false, so a source can
// neither smuggle another transport nor bounce the fetch to an internal host.
func mirrorSource(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("source is required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("source must be an http(s) git URL")
	}
	u.User = nil
	if err := admit(context.Background(), u.Hostname()); err != nil {
		// Generic — never confirm whether a host is internal (a probe oracle).
		return "", fmt.Errorf("source host is not permitted")
	}
	return u.String(), nil
}

// validateMirrorTarget validates + canonicalizes an OUTBOUND target: https, no
// userinfo, and on the outbound allowlist. Stricter than a source, because a
// host we will PUSH tenant code to is a stricter question than one we read from
// — and because the local forge must never be a target (that would be this
// process force-feeding its own canonical store through the tenant-facing
// endpoint).
func validateMirrorTarget(raw string) (canonical, host string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("url is required")
	}
	u, perr := url.Parse(raw)
	if perr != nil || u.Host == "" || u.Scheme != "https" {
		return "", "", fmt.Errorf("url must be an https git URL")
	}
	u.User = nil
	h := strings.ToLower(u.Hostname())
	if !mirrorOutHostAllowed(h) {
		return "", "", fmt.Errorf("host is not an allowed mirror target")
	}
	return u.String(), h, nil
}

// mirrorOutHostAllowed reports whether host may RECEIVE a push (and therefore
// the outbound credential). The default set is {github.com, gitlab.com} and
// deliberately excludes the forge's own host. GIT_MIRROR_OUT_ALLOW_HOSTS
// overrides for a deployment that mirrors elsewhere.
func mirrorOutHostAllowed(host string) bool {
	return hostAllowed(host, mirrorOutAllowHostsEnv, "github.com", "gitlab.com")
}

// mirrorInHostAllowed reports whether host may be OFFERED the caller's own
// credential on a fetch.
//
// The outbound half of this client has always been allowlisted, because a host we
// push tenant code to is an obvious question. The inbound half is the same
// question and it was not asked: the credential a fetch carries is a live GitHub
// App installation token, minted for the org, and the URL it travels to is an
// ARGUMENT — the /v1/sync endpoint pins its own source host, but the internal
// plane takes CloneURL and Token straight off the request. Offering that token to a
// host of the caller's choosing hands a working credential to whoever answers
// there, on the way to a fetch that would have failed anyway.
//
// So possession is not enough for a credential: the host has to be one we mint
// credentials for.
func mirrorInHostAllowed(host string) bool {
	return hostAllowed(host, mirrorInAllowHostsEnv, "github.com", "gitlab.com")
}

// hostAllowed reports whether host is in the allowlist held in envName, or — for
// a deployment that set none — in def.
func hostAllowed(host, envName string, def ...string) bool {
	if v := env.Or(envName, ""); v != "" {
		return hostInList(host, envName)
	}
	host = strings.ToLower(strings.TrimSpace(host))
	return slices.Contains(def, host)
}

// admit is the SSRF gate: outbound.Host resolves a source host and refuses it if
// any answer is not public, so a tenant-supplied source can only reach public
// hosts. git additionally runs with followRedirects=false so a public host cannot
// 302 the fetch onto an internal address past this. A variable only so this
// package's tests can admit their loopback stubs; nothing else assigns it.
var admit = outbound.Host

// hostInList reports whether host (case-insensitive) is a member of the
// comma-separated allowlist held in env var envName.
func hostInList(host, envName string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	for h := range strings.SplitSeq(env.Or(envName, ""), ",") {
		if strings.ToLower(strings.TrimSpace(h)) == host {
			return true
		}
	}
	return false
}

// ── what a subprocess says back ──────────────────────────────────────────────

// credURLRE matches a "scheme://userinfo@" prefix so any credential embedded in
// a URL is redacted out of an error before it reaches a client or a log.
var credURLRE = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*)://[^/@\s]*@`)

// sanitizeGitErr trims a git subprocess's stderr and redacts any credential
// embedded in a URL. Every read of a subprocess's output goes through it.
func sanitizeGitErr(msg string) string {
	return strings.TrimSpace(credURLRE.ReplaceAllString(msg, "$1://***@"))
}

// cappedBuffer captures at most cap bytes of a subprocess's stderr — bounded, so
// a chatty or hostile child can never balloon memory, while still surfacing the
// head of the error. Write always reports a full write so git never observes a
// short write on its stderr.
type cappedBuffer struct {
	buf bytes.Buffer
	cap int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if rem := b.cap - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string { return b.buf.String() }
