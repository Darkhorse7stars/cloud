package manifest

import (
	"os"
	"slices"
	"strings"
)

// kvSpaces are the coordination names an app owns beyond its own name and package
// directory: an app that composes others is the owner of theirs. The host's KV
// service grants a child the keys and channels under its own names and no others
// (internal/driver/relay).
var kvSpaces = map[string][]string{
	"agent":   {"agents", "coding"},
	"project": {"projects"},
}

// KVSpaces is every name the named app's child may coordinate under: the app's name,
// its package directory, and what it composes. Empty for an app the manifest does not
// know.
func KVSpaces(app string) []string {
	for _, a := range Apps {
		if a.Name == app {
			out := []string{a.Name}
			if a.Pkg != "" {
				out = append(out, a.Pkg)
			}
			return slices.Concat(out, kvSpaces[app])
		}
	}
	return nil
}

// kvGlobalSpaces are the coordination names whose keys name no tenant: what an app keeps
// under them is the app's own, whoever's request is being served (a window on an address, a
// leader's lease, a mark). The host admits an app's key under such a name for the app that
// owns it and for no one else.
//
// A name not on this list is refused: a space added after the default was inverted holds
// tenant data until it says otherwise, and the keys of tenant data are built by the host
// from the verified request (the relay's tenantNames), never spelled by the child. The
// list only shrinks; an entry leaves when its app builds its keys that way.
var kvGlobalSpaces = []string{
	"account",
	"ad",
	"admission",
	"affiliate",
	"agent",
	"agents",
	"ai",
	"allowance",
	"amqp",
	"analytics",
	"ask",
	"audit",
	"auditlog",
	"author",
	"authz",
	"auto",
	"base",
	"benchmark",
	"billing",
	"blueprint",
	"books",
	"bot",
	"campaign",
	"captable",
	"catalog",
	"ci",
	"cloudflare",
	"code",
	"coding",
	"commerce",
	"company",
	"compliance",
	"compute",
	"content",
	"crawl",
	"cyber",
	"dataroom",
	"dataset",
	"deploy",
	"destination",
	"device",
	"devices",
	"dns",
	"domain",
	"edge",
	"email",
	"engine",
	"entitlement",
	"environment",
	"esign",
	"eval",
	"event",
	"exec",
	"experiment",
	"explorer",
	"finance",
	"flag",
	"flags",
	"flow",
	"form",
	"framework",
	"function",
	"functions",
	"gateway",
	"git",
	"graph",
	"guide",
	"help",
	"iam",
	"index",
	"ingress",
	"kafka",
	"kms",
	"knowledge",
	"kv",
	"label",
	"leaderboard",
	"legal",
	"library",
	"link",
	"lsp",
	"market",
	"marketplace",
	"meet",
	"metrics",
	"ml",
	"mq",
	"network",
	"node",
	"notify",
	"o11y",
	"patent",
	"patrol",
	"platform",
	"plugins",
	"pref",
	"principal",
	"principals",
	"project",
	"projects",
	"prompt",
	"provider",
	"provisioning",
	"pubsub",
	"reference",
	"referral",
	"registry",
	"research",
	"review",
	"reward",
	"s3",
	"sandbox",
	"sbom",
	"science",
	"search",
	"security",
	"seo",
	"settings",
	"share",
	"skills",
	"social",
	"space",
	"standing",
	"studio",
	"sync",
	"task",
	"tax",
	"taxonomy",
	"team",
	"tel",
	"template",
	"tool",
	"tools",
	"train",
	"translate",
	"transport",
	"treasury",
	"triage",
	"trust",
	"usage",
	"validator",
	"wallet",
	"web3",
	"webhook",
	"websearch",
	"workflow",
	"world",
	"worlds",
	"x402",
	"zoo",
}

// KVGlobal is the names of KVSpaces(app) that are kvGlobalSpaces.
func KVGlobal(app string) []string {
	var out []string
	for _, n := range KVSpaces(app) {
		if slices.Contains(kvGlobalSpaces, n) {
			out = append(out, n)
		}
	}
	return out
}

// kvMarker stands for the KV's address in a child's environment. A child holds no
// credential and dials nothing: its questions go to the host over the session, and
// the variable only says that the deployment shares a KV.
const kvMarker = "kv://session@localhost"

// KVSessionMarker is the KV_URL sentinel passed to plugin children when the
// host relays KV coordination over session.sock.
const KVSessionMarker = kvMarker

// KVSessionReady reports whether this host has a deployment KV_URL and a
// runtime directory for the session socket over which children relay KV calls.
func KVSessionReady() bool {
	return strings.TrimSpace(os.Getenv("KV_URL")) != "" &&
		strings.TrimSpace(os.Getenv("ZIP_RUNTIME_DIR")) != ""
}

// kvDirectApps still hold their own connection to the KV for the values they cache, because
// the host's ZAP backend (a pure-PQ KV_URL) serves coordination but not values yet
// (coord.Valued). They keep the real KV_URL; every other child is handed the marker. The
// list only shrinks, and empties when the ZAP backend implements Valued.
var kvDirectApps = []string{"analytics", "node"}

// kvEnv is what a child is started with in place of the KV's address, or nothing when
// the deployment shares no KV or no host session runtime directory exists.
func (a App) kvEnv() []string {
	if !KVSessionReady() || slices.Contains(kvDirectApps, a.Name) {
		return nil
	}
	return []string{"KV_URL=" + kvMarker}
}
