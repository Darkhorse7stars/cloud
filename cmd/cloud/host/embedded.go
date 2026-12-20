// Copyright © 2026 Hanzo AI. MIT License.

package host

import (
	"context"
	"fmt"
	"sync"
	"time"

	inthost "hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/manifest"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/readiness"
	"zap-proto.io/zip"
)

// The host links no apps/ package. A binary's composition package (cmd/cloud/core,
// cmd/cloud/full, or a distribution's own) hands its in-process descriptors to
// Register before Main; the host mounts the ones the selected profile names.
var (
	registryMu sync.RWMutex
	registry   = map[string]cloud.Plugin{}
)

// Register makes p the in-process descriptor for the catalog row p.Name. A row
// marked Embedded, selected for this process and not overridden by
// CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN mounts p inside the host instead of
// spawning a child. Registering under a name already present replaces it, so
// registering the same descriptor twice changes nothing.
func Register(p cloud.Plugin) {
	if p.Name == "" {
		panic("host.Register: empty plugin name")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[p.Name] = p
}

// Lookup returns the descriptor registered for name, so a distribution can wrap
// one instead of restating it.
func Lookup(name string) (cloud.Plugin, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	p, ok := registry[name]
	return p, ok
}

// activeEmbedded resolves which rows of apps run in-process for this launch:
// the name set and the descriptors, in apps' order. A row with no registered
// descriptor, or one moved out by CLOUD_<NAME>_ADDR or CLOUD_<NAME>_BIN, mounts
// as a child through zip.Load instead.
func activeEmbedded(apps []manifest.App) (map[string]bool, []cloud.Plugin) {
	registryMu.RLock()
	defer registryMu.RUnlock()

	names := make(map[string]bool)
	var specs []cloud.Plugin
	for _, a := range apps {
		if a.Coresident || !a.InProcess() {
			continue
		}
		spec, ok := registry[a.Name]
		if !ok {
			continue
		}
		names[a.Name] = true
		specs = append(specs, spec)
	}
	return names, specs
}

// VerifyRegistry composes selected into a fresh host router using the exact
// mountManaged + MountEmbedded path used by run() (without binding listeners or
// spawning lazy children) and validates zip's route registry and router build.
// It returns an error if mounting fails, app.Registry() panics on a duplicate
// method+path, or app.Build() fails.
func VerifyRegistry(selected []manifest.App) (err error) {
	app := zip.New(endpointConfig())
	embeddedSet, embeddedPlugins := activeEmbedded(selected)

	for _, a := range selected {
		if embeddedSet[a.Name] {
			continue
		}
		if merr := mountManaged(app, a); merr != nil {
			return merr
		}
	}
	health(app)
	if len(embeddedPlugins) > 0 {
		emb, merr := inthost.MountEmbedded(embeddedPlugins, inthost.EmbeddedOptions{
			Logger: app.Logger(),
		})
		if merr != nil {
			return fmt.Errorf("embedded: %w", merr)
		}
		app.Use(emb.Routes)
		app.OnShutdown(emb.Shutdown)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(ctx)
		for _, a := range selected {
			readiness.Clear(a.Name)
		}
		if r := recover(); r != nil {
			err = fmt.Errorf("registry panic: %v", r)
		}
	}()
	_ = app.Registry()
	return app.Build()
}
