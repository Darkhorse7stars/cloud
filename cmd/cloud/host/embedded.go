// Copyright © 2026 Hanzo AI. MIT License.

package host

import (
	"sync"

	"zap-proto.io/zip"

	agentcompose "hanzo.ai/cloud/apps/agents/compose"
	"hanzo.ai/cloud/apps/ai"
	"hanzo.ai/cloud/apps/allowance"
	"hanzo.ai/cloud/apps/auto"
	"hanzo.ai/cloud/apps/base"
	"hanzo.ai/cloud/apps/billing"
	"hanzo.ai/cloud/apps/commerce"
	"hanzo.ai/cloud/apps/compliance"
	"hanzo.ai/cloud/apps/crawl"
	"hanzo.ai/cloud/apps/destination"
	"hanzo.ai/cloud/apps/device"
	"hanzo.ai/cloud/apps/dns"
	"hanzo.ai/cloud/apps/entitlement"
	"hanzo.ai/cloud/apps/environment"
	"hanzo.ai/cloud/apps/event"
	"hanzo.ai/cloud/apps/flags"
	"hanzo.ai/cloud/apps/flow"
	"hanzo.ai/cloud/apps/git"
	"hanzo.ai/cloud/apps/iam"
	"hanzo.ai/cloud/apps/notify"
	"hanzo.ai/cloud/apps/o11y"
	"hanzo.ai/cloud/apps/pref"
	"hanzo.ai/cloud/apps/projects"
	"hanzo.ai/cloud/apps/prompt"
	"hanzo.ai/cloud/apps/registry"
	"hanzo.ai/cloud/apps/research"
	"hanzo.ai/cloud/apps/reward"
	"hanzo.ai/cloud/apps/s3"
	"hanzo.ai/cloud/apps/science"
	"hanzo.ai/cloud/apps/settings"
	"hanzo.ai/cloud/apps/skills"
	"hanzo.ai/cloud/apps/task"
	"hanzo.ai/cloud/apps/tools"
	"hanzo.ai/cloud/apps/train"
	"hanzo.ai/cloud/apps/transport"
	"hanzo.ai/cloud/apps/triage"
	"hanzo.ai/cloud/apps/usage"
	"hanzo.ai/cloud/apps/webhook"
	"hanzo.ai/cloud/apps/websearch"
	"hanzo.ai/cloud/apps/workflow"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
)

var (
	embeddedMu       sync.RWMutex
	embeddedRegistry = map[string]cloud.Plugin{
		// Commerce is natively statically linked into the single Cloud binary,
		// initialized once through commerce.Use, organization-agnostic in
		// execution and organization-aware in authorization and data isolation.
		// Setting CLOUD_COMMERCE_ADDR or CLOUD_COMMERCE_BIN opts into an
		// external/distributed Commerce process instead.
		"commerce": {
			Name:       "commerce",
			Price:      cloud.Free,
			Root:       commerce.Use,
			OwnsHealth: true,
		},
		// DNS is a stateless, caller-bearer-relayed control-plane head with
		// zero background loops or local stores (plugin/dns/main.go). Setting
		// CLOUD_DNS_ADDR or CLOUD_DNS_BIN opts into an external process instead.
		"dns": {
			Name:       "dns",
			Price:      cloud.Free,
			Use:        dns.Use,
			OwnsHealth: true,
		},
		// Skills serves the read-only embedded agent-skills discovery catalog
		// (/.well-known/agent-skills/*) and its plane RPCs with zero background
		// loops (plugin/skills/main.go). Setting CLOUD_SKILLS_ADDR or
		// CLOUD_SKILLS_BIN opts into an external process instead.
		"skills": {
			Name:     "skills",
			Price:    cloud.Free,
			Use:      skills.Use,
			Prefixes: manifest.GrantFor("skills"),
		},
		// Wave 2 control-plane plugins embedded natively in-process. Setting
		// CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN opts any subsystem back out to an
		// external process.
		"iam": {
			Name:       "iam",
			Price:      cloud.Free,
			OwnsHealth: true,
			Required:   true,
			Use:        iam.Use,
			Shutdown:   cloud.CtxShutdown(iam.Shutdown),
			Prefixes:   manifest.PrefixesFor("iam"),
		},
		"workflow": {
			Name:     "workflow",
			Price:    cloud.Free,
			Use:      workflow.Use,
			Shutdown: workflow.Shutdown,
		},
		"task": {
			Name:     "task",
			Price:    cloud.Metered,
			Use:      task.Use,
			Shutdown: cloud.CtxShutdown(task.Shutdown),
		},
		"project": {
			Name:     "project",
			Price:    cloud.Metered,
			Use:      projects.Use,
			Shutdown: cloud.CtxShutdown(projects.Shutdown),
			Prefixes: manifest.PrefixesFor("project"),
		},
		"billing": {
			Name:  "billing",
			Price: cloud.Free,
			Use:   billing.Use,
		},
		"event": {
			Name:       "event",
			Price:      cloud.Free,
			Use:        event.Use,
			OwnsHealth: true,
			Shutdown:   event.Shutdown,
		},
		"auto": {
			Name:     "auto",
			Price:    cloud.Metered,
			Use:      auto.Use,
			Shutdown: auto.Shutdown,
		},
		"flow": {
			Name:     "flow",
			Price:    cloud.Metered,
			Use:      flow.Use,
			Shutdown: flow.Shutdown,
			Prefixes: manifest.PrefixesFor("flow"),
		},
		"base": {
			Name:       "base",
			Price:      cloud.Free,
			Use:        base.Use,
			Shutdown:   base.Shutdown,
			OwnsHealth: true,
			Prefixes:   manifest.PrefixesFor("base"),
		},
		"flag": {
			Name:       "flag",
			Price:      cloud.Free,
			Use:        flags.Use,
			Shutdown:   flags.Shutdown,
			OwnsHealth: true,
		},
		"settings": {
			Name:     "settings",
			Price:    cloud.Free,
			Use:      settings.Use,
			Shutdown: settings.Shutdown,
		},
		"allowance": {
			Name:     "allowance",
			Price:    cloud.Free,
			Use:      allowance.Use,
			Shutdown: allowance.Shutdown,
		},
		// Tier-1 embedded lightweight capabilities (lazy store initialization on
		// first real invocation for request-driven capabilities; in-process
		// background consumers/feeders preserved for Eager capabilities). Setting
		// CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN opts any subsystem out to an
		// external process.
		"prompt": {
			Name:     "prompt",
			Price:    cloud.Free,
			Use:      prompt.Use,
			Shutdown: cloud.CtxShutdown(prompt.Shutdown),
		},
		"webhook": {
			Name:     "webhook",
			Price:    cloud.Free,
			Use:      webhook.Use,
			Shutdown: webhook.Shutdown,
		},
		"usage": {
			Name:  "usage",
			Price: cloud.Free,
			Use:   usage.Use,
		},
		"destination": {
			Name:     "destination",
			Price:    cloud.Free,
			Use:      destination.Use,
			Shutdown: cloud.CtxShutdown(destination.Shutdown),
		},
		"pref": {
			Name:     "pref",
			Price:    cloud.Free,
			Use:      pref.Use,
			Shutdown: pref.Shutdown,
		},
		"devices": {
			Name:     "devices",
			Price:    cloud.Free,
			Use:      device.Use,
			Shutdown: device.Shutdown,
		},
		"notify": {
			Name:       "notify",
			Price:      cloud.Free,
			Use:        notify.Use,
			Shutdown:   cloud.CtxShutdown(notify.Shutdown),
			OwnsHealth: true,
			Prefixes:   manifest.PrefixesFor("notify"),
		},
		"entitlement": {
			Name:     "entitlement",
			Price:    cloud.Free,
			Use:      entitlement.Use,
			Shutdown: entitlement.Shutdown,
		},
		"registry": {
			Name:  "registry",
			Price: cloud.Free,
			Use:   registry.Use,
		},
		"compliance": {
			Name:       "compliance",
			Price:      cloud.Metered,
			Use:        compliance.Use,
			Shutdown:   cloud.CtxShutdown(compliance.Shutdown),
			OwnsHealth: true,
		},
		"reward": {
			Name:       "reward",
			Price:      cloud.Free,
			Use:        reward.Use,
			Shutdown:   reward.Shutdown,
			OwnsHealth: true,
			Prefixes:   manifest.PrefixesFor("reward"),
		},
		"triage": {
			Name:     "triage",
			Price:    cloud.Free,
			Use:      triage.Use,
			Shutdown: triage.Shutdown,
			Prefixes: manifest.PrefixesFor("triage"),
		},
		// Heavy trusted Go subsystems + Turn-path capabilities embedded natively
		// in-process to eliminate redundant Go runtimes and child binary RSS while
		// preserving strict process isolation for security/infra boundaries (kms,
		// sandbox, pubsub, function, engine). Setting CLOUD_<NAME>_ADDR or
		// CLOUD_<NAME>_BIN opts any subsystem back out to a standalone process.
		"o11y": {
			Name:       "o11y",
			Price:      cloud.Free,
			Use:        o11y.Use,
			Shutdown:   o11y.ShutdownO11y,
			OwnsHealth: true,
		},
		"s3": {
			Name:       "s3",
			Price:      cloud.Metered,
			Use:        s3.Use,
			OwnsHealth: true,
		},
		"agent": {
			Name:     "agent",
			Price:    cloud.Metered,
			Use:      agentcompose.Use,
			Shutdown: agentcompose.Shutdown,
		},
		"environment": {
			Name:     "environment",
			Price:    cloud.Free,
			Use:      environment.Use,
			Shutdown: environment.Shutdown,
		},
		"git": {
			Name:     "git",
			Price:    cloud.Free,
			Prefixes: manifest.PrefixesFor("git"),
			Use:      git.Use,
			Shutdown: cloud.CtxShutdown(git.Shutdown),
		},
		"transport": {
			Name:     "transport",
			Price:    cloud.Free,
			Use:      transport.Use,
			Shutdown: transport.Shutdown,
		},
		"websearch": {
			Name:  "websearch",
			Price: cloud.Metered,
			Use:   websearch.Use,
		},
		"crawl": {
			Name:     "crawl",
			Price:    cloud.Metered,
			Prefixes: manifest.PrefixesFor("crawl"),
			Use:      crawl.Use,
		},
		"research": {
			Name:     "research",
			Price:    cloud.Free,
			Use:      research.Use,
			Shutdown: cloud.CtxShutdown(research.Shutdown),
		},
		"science": {
			Name:       "science",
			Price:      cloud.Free,
			OwnsHealth: true,
			Use:        science.Use,
			Shutdown:   cloud.CtxShutdown(science.Shutdown),
		},
		"train": {
			Name:     "train",
			Price:    cloud.Metered,
			Prefixes: manifest.PrefixesFor("train"),
			Use:      train.Use,
			Shutdown: cloud.CtxShutdown(train.Shutdown),
		},
		"tool": {
			Name:     "tool",
			Price:    cloud.Metered,
			Prefixes: manifest.PrefixesFor("tool"),
			Use:      tools.Use,
			Shutdown: tools.Shutdown,
			Offer:    tools.Offer(),
		},
		"ai": {
			Name:     "ai",
			Price:    cloud.Metered,
			Prefixes: manifest.PrefixesFor("ai"),
			Root: func(app *zip.App, deps cloud.Deps) error {
				sub := zip.New(zip.Config{
					AppName:               "ai",
					Logger:                app.Logger(),
					ErrorHandler:          cloud.ErrorHandler,
					DisableStartupMessage: true,
				})
				if err := ai.Use(sub, deps); err != nil {
					return err
				}
				app.Use(sub)
				return nil
			},
			Shutdown: ai.Shutdown,
		},
	}
)

// RegisterEmbedded registers a native in-process plugin spec onto the Cloud
// host so any manifest.App marked Embedded: true (and not externally overridden
// via CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN) mounts directly inside the single
// /cloud process without spawning a child OS process.
func RegisterEmbedded(p cloud.Plugin) {
	if p.Name == "" {
		panic("host.RegisterEmbedded: empty plugin name")
	}
	embeddedMu.Lock()
	defer embeddedMu.Unlock()
	embeddedRegistry[p.Name] = p
}

// activeEmbedded resolves which manifest rows run natively in-process for this
// process launch. Returns the name set and ordered plugin slice (in manifest
// mount order). Rows with CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN set are
// excluded so explicit distributed hosted topologies continue to mount via
// zip.Load.
func activeEmbedded(apps []manifest.App) (map[string]bool, []cloud.Plugin) {
	embeddedMu.RLock()
	defer embeddedMu.RUnlock()

	names := make(map[string]bool)
	var specs []cloud.Plugin
	for _, a := range apps {
		if a.Coresident || !a.InProcess() {
			continue
		}
		spec, ok := embeddedRegistry[a.Name]
		if !ok {
			continue
		}
		names[a.Name] = true
		specs = append(specs, spec)
	}
	return names, specs
}
