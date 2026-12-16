// Copyright (C) 2020-2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package base

import (
	"context"
	"testing"

	baseapp "hanzo.ai/base"
	"hanzo.ai/base/core"
)

// Embedded Base owns the same logger and watcher as standalone Base. Both
// must receive OnTerminate while the stores are still open, including on
// eviction where there is no process shutdown to stop background workers.
func TestEmbeddedBaseTerminationBeforeReset(t *testing.T) {
	mountApp(t)
	p := mounted.pool
	p.maxOpen = 1
	p.idleTTL = 0 // only explicit eviction and shutdown may close these apps

	watch := func(label string, app *baseapp.Base) func() {
		t.Helper()
		if app == nil || !app.IsBootstrapped() {
			t.Fatalf("%s did not bootstrap", label)
		}
		calls := 0
		app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
			calls++
			if e.App != app || !e.App.IsBootstrapped() {
				t.Errorf("%s terminated with the wrong app or already closed stores", label)
			}
			return e.Next()
		})
		return func() {
			t.Helper()
			if calls != 1 || app.IsBootstrapped() {
				t.Errorf("%s: terminate calls = %d, bootstrapped = %t", label, calls, app.IsBootstrapped())
			}
		}
	}

	checkPlatform := watch("platform", mounted.platform)
	first, err := p.appFor("first")
	if err != nil {
		t.Fatal(err)
	}
	checkEvicted := watch("evicted", first)
	second, err := p.appFor("second")
	if err != nil {
		t.Fatal(err)
	}
	checkEvicted()
	checkPooled := watch("pooled", second)
	for range 2 {
		if err := Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	checkPlatform()
	checkPooled()
}
