// Copyright © 2026 Hanzo AI. MIT License.

// Package full composes every in-process plugin the OSS catalog marks
// Embedded: the Core set (package core) and the rest, each descriptor stated
// once across the two packages.
package full

import (
	agentcompose "hanzo.ai/cloud/apps/agents/compose"
	"hanzo.ai/cloud/apps/allowance"
	"hanzo.ai/cloud/apps/auto"
	"hanzo.ai/cloud/apps/billing"
	"hanzo.ai/cloud/apps/commerce"
	"hanzo.ai/cloud/apps/compliance"
	"hanzo.ai/cloud/apps/crawl"
	"hanzo.ai/cloud/apps/destination"
	"hanzo.ai/cloud/apps/device"
	"hanzo.ai/cloud/apps/dns"
	"hanzo.ai/cloud/apps/entitlement"
	"hanzo.ai/cloud/apps/environment"
	"hanzo.ai/cloud/apps/flags"
	"hanzo.ai/cloud/apps/flow"
	"hanzo.ai/cloud/apps/git"
	"hanzo.ai/cloud/apps/notify"
	"hanzo.ai/cloud/apps/pref"
	"hanzo.ai/cloud/apps/prompt"
	"hanzo.ai/cloud/apps/registry"
	"hanzo.ai/cloud/apps/research"
	"hanzo.ai/cloud/apps/reward"
	"hanzo.ai/cloud/apps/science"
	"hanzo.ai/cloud/apps/skills"
	"hanzo.ai/cloud/apps/tools"
	"hanzo.ai/cloud/apps/train"
	"hanzo.ai/cloud/apps/transport"
	"hanzo.ai/cloud/apps/triage"
	"hanzo.ai/cloud/apps/usage"
	"hanzo.ai/cloud/apps/webhook"
	"hanzo.ai/cloud/apps/websearch"
	"hanzo.ai/cloud/apps/workflow"
	"hanzo.ai/cloud/apps/zoo"
	"hanzo.ai/cloud/cmd/cloud/core"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
)

// plugins are the in-process descriptors this package links, each stated once.
// Setting CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN moves any of them to an external
// process instead.
var plugins = []cloud.Plugin{
	// Commerce is initialized once through commerce.Use, organization-agnostic
	// in execution and organization-aware in authorization and data isolation.
	{
		Name:       "commerce",
		Price:      cloud.Free,
		Root:       commerce.Use,
		OwnsHealth: true,
	},
	// DNS is a stateless, caller-bearer-relayed control-plane head with
	// zero background loops or local stores (plugin/dns/main.go).
	{
		Name:       "dns",
		Price:      cloud.Free,
		Use:        dns.Use,
		OwnsHealth: true,
	},
	// Skills serves the read-only embedded agent-skills discovery catalog
	// (/.well-known/agent-skills/*) and its plane RPCs with zero background
	// loops (plugin/skills/main.go).
	{
		Name:     "skills",
		Price:    cloud.Free,
		Use:      skills.Use,
		Prefixes: manifest.GrantFor("skills"),
	},
	{
		Name:     "workflow",
		Price:    cloud.Free,
		Use:      workflow.Use,
		Shutdown: workflow.Shutdown,
	},
	{
		Name:  "billing",
		Price: cloud.Free,
		Use:   billing.Use,
	},
	{
		Name:     "auto",
		Price:    cloud.Metered,
		Use:      auto.Use,
		Shutdown: auto.Shutdown,
	},
	{
		Name:     "flow",
		Price:    cloud.Metered,
		Use:      flow.Use,
		Shutdown: flow.Shutdown,
		Prefixes: manifest.PrefixesFor("flow"),
	},
	{
		Name:       "flag",
		Price:      cloud.Free,
		Use:        flags.Use,
		Shutdown:   flags.Shutdown,
		OwnsHealth: true,
	},
	{
		Name:     "allowance",
		Price:    cloud.Free,
		Use:      allowance.Use,
		Shutdown: allowance.Shutdown,
	},
	// Tier-1 embedded lightweight capabilities (lazy store initialization on
	// first real invocation for request-driven capabilities; in-process
	// background consumers/feeders preserved for Eager capabilities).
	{
		Name:     "prompt",
		Price:    cloud.Free,
		Use:      prompt.Use,
		Shutdown: cloud.CtxShutdown(prompt.Shutdown),
	},
	{
		Name:     "webhook",
		Price:    cloud.Free,
		Use:      webhook.Use,
		Shutdown: webhook.Shutdown,
	},
	{
		Name:  "usage",
		Price: cloud.Free,
		Use:   usage.Use,
	},
	{
		Name:     "destination",
		Price:    cloud.Free,
		Use:      destination.Use,
		Shutdown: cloud.CtxShutdown(destination.Shutdown),
	},
	{
		Name:     "pref",
		Price:    cloud.Free,
		Use:      pref.Use,
		Shutdown: pref.Shutdown,
	},
	{
		Name:     "devices",
		Price:    cloud.Free,
		Use:      device.Use,
		Shutdown: device.Shutdown,
	},
	{
		Name:       "notify",
		Price:      cloud.Free,
		Use:        notify.Use,
		Shutdown:   cloud.CtxShutdown(notify.Shutdown),
		OwnsHealth: true,
		Prefixes:   manifest.PrefixesFor("notify"),
	},
	{
		Name:     "entitlement",
		Price:    cloud.Free,
		Use:      entitlement.Use,
		Shutdown: entitlement.Shutdown,
	},
	{
		Name:  "registry",
		Price: cloud.Free,
		Use:   registry.Use,
	},
	{
		Name:       "compliance",
		Price:      cloud.Metered,
		Use:        compliance.Use,
		Shutdown:   cloud.CtxShutdown(compliance.Shutdown),
		OwnsHealth: true,
	},
	{
		Name:       "reward",
		Price:      cloud.Free,
		Use:        reward.Use,
		Shutdown:   reward.Shutdown,
		OwnsHealth: true,
		Prefixes:   manifest.PrefixesFor("reward"),
	},
	{
		Name:     "triage",
		Price:    cloud.Free,
		Use:      triage.Use,
		Shutdown: triage.Shutdown,
		Prefixes: manifest.PrefixesFor("triage"),
	},
	// Heavy trusted Go subsystems and Turn-path capabilities, in-process so
	// they share one Go runtime; kms, sandbox, pubsub, function and engine stay
	// separate processes.
	{
		Name:     "agent",
		Price:    cloud.Metered,
		Use:      agentcompose.Use,
		Shutdown: agentcompose.Shutdown,
	},
	{
		Name:     "environment",
		Price:    cloud.Free,
		Use:      environment.Use,
		Shutdown: environment.Shutdown,
	},
	{
		Name:     "git",
		Price:    cloud.Free,
		Prefixes: manifest.PrefixesFor("git"),
		Use:      git.Use,
		Shutdown: cloud.CtxShutdown(git.Shutdown),
	},
	{
		Name:     "transport",
		Price:    cloud.Free,
		Use:      transport.Use,
		Shutdown: transport.Shutdown,
	},
	{
		Name:  "websearch",
		Price: cloud.Metered,
		Use:   websearch.Use,
	},
	{
		Name:     "crawl",
		Price:    cloud.Metered,
		Prefixes: manifest.PrefixesFor("crawl"),
		Use:      crawl.Use,
	},
	{
		Name:     "research",
		Price:    cloud.Free,
		Use:      research.Use,
		Shutdown: cloud.CtxShutdown(research.Shutdown),
	},
	{
		Name:       "science",
		Price:      cloud.Free,
		OwnsHealth: true,
		Use:        science.Use,
		Shutdown:   cloud.CtxShutdown(science.Shutdown),
	},
	{
		Name:       "zoo",
		Price:      cloud.Free,
		OwnsHealth: true,
		Use:        zoo.Use,
		Shutdown:   cloud.CtxShutdown(zoo.Shutdown),
	},
	{
		Name:     "train",
		Price:    cloud.Metered,
		Prefixes: manifest.PrefixesFor("train"),
		Use:      train.Use,
		Shutdown: cloud.CtxShutdown(train.Shutdown),
	},
	{
		Name:     "tool",
		Price:    cloud.Metered,
		Prefixes: manifest.PrefixesFor("tool"),
		Use:      tools.Use,
		Shutdown: tools.Shutdown,
		Offer:    tools.Offer(),
	},
}

// Register hands every descriptor to add: the Core set first, then the rest.
// Calling it more than once leaves add's registry unchanged.
func Register(add func(cloud.Plugin)) {
	core.Register(add)
	for _, p := range plugins {
		add(p)
	}
	for _, p := range fleetPlugins {
		add(p)
	}
}
