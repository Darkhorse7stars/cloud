// Copyright © 2026 Hanzo AI. MIT License.

// Package core composes the Core profile's in-process plugins: iam, base, o11y,
// s3, project, task, event, settings and ai. kms, the Core profile's custody
// broker, is a child process and has no descriptor here.
//
// cmd/cloud-core links this package and nothing else from apps/, so a core
// binary carries only these subsystems' code.
package core

import (
	"zap-proto.io/zip"

	"hanzo.ai/cloud/apps/ai"
	"hanzo.ai/cloud/apps/base"
	"hanzo.ai/cloud/apps/event"
	"hanzo.ai/cloud/apps/iam"
	"hanzo.ai/cloud/apps/o11y"
	"hanzo.ai/cloud/apps/projects"
	"hanzo.ai/cloud/apps/s3"
	"hanzo.ai/cloud/apps/settings"
	"hanzo.ai/cloud/apps/task"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
)

// plugins are the in-process descriptors this package links, each stated once.
// Setting CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN moves any of them to an external
// process instead.
var plugins = []cloud.Plugin{
	{
		Name:       "iam",
		Price:      cloud.Free,
		OwnsHealth: true,
		Required:   true,
		Use:        iam.Use,
		Shutdown:   cloud.CtxShutdown(iam.Shutdown),
		Prefixes:   manifest.PrefixesFor("iam"),
	},
	{
		Name:     "task",
		Price:    cloud.Metered,
		Use:      task.Use,
		Shutdown: cloud.CtxShutdown(task.Shutdown),
	},
	{
		Name:     "project",
		Price:    cloud.Metered,
		Use:      projects.Use,
		Shutdown: cloud.CtxShutdown(projects.Shutdown),
		Prefixes: manifest.PrefixesFor("project"),
	},
	{
		Name:       "event",
		Price:      cloud.Free,
		Use:        event.Use,
		OwnsHealth: true,
		Shutdown:   event.Shutdown,
	},
	{
		Name:       "base",
		Price:      cloud.Free,
		Use:        base.Use,
		Shutdown:   base.Shutdown,
		OwnsHealth: true,
		Prefixes:   manifest.PrefixesFor("base"),
	},
	{
		Name:     "settings",
		Price:    cloud.Free,
		Use:      settings.Use,
		Shutdown: settings.Shutdown,
	},
	{
		Name:       "o11y",
		Price:      cloud.Free,
		Use:        o11y.Use,
		Shutdown:   o11y.ShutdownO11y,
		OwnsHealth: true,
	},
	{
		Name:       "s3",
		Price:      cloud.Metered,
		Use:        s3.Use,
		OwnsHealth: true,
	},
	{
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

// Register hands every Core descriptor to add. Calling it more than once
// registers the same descriptors again, which leaves add's registry unchanged.
func Register(add func(cloud.Plugin)) {
	for _, p := range plugins {
		add(p)
	}
}
