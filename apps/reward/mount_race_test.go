package reward

import (
	"context"
	"sync"
	"testing"

	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
)

func TestRewardMount_ConcurrentAndFrozenPlaneDeterministic(t *testing.T) {
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("IAM_STORE_BACKEND", "")
	cloud.ResetPlane()
	t.Cleanup(func() {
		_ = Shutdown(context.Background())
		cloud.ResetPlane()
	})

	// 1. Concurrent exposePlane + Use calls must never race in zip.registerTyped
	//    or duplicate-register plane ops on cloud.Plane().
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			exposePlane()
			app := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
			app.Use(cloud.Bridge())
			errs <- Use(app, cloud.Deps{})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Use: %v", err)
		}
	}

	// Build/freeze cloud.Plane() as ServePlanes does at boot.
	if err := cloud.Plane().Build(); err != nil {
		t.Fatalf("cloud.Plane().Build() after concurrent mounts: %v", err)
	}

	// 2. Verify plane op dispatches cleanly to the live mounted state.
	ctx := cloud.For(context.Background(), "admin")
	tbl, err := zip.Here[cloud.Unit, client.RewardLevelTable](ctx, cloud.Plane(), client.RewardLevels, &cloud.Unit{})
	if err != nil {
		t.Fatalf("zip.Here(RewardLevels): %v", err)
	}
	if tbl == nil || len(tbl.Levels) == 0 {
		t.Fatalf("expected non-empty level table, got %+v", tbl)
	}

	// 3. A subsequent degraded-retry Use after cloud.Plane() is frozen must NOT
	//    panic in zip.registerTyped.
	app2 := zip.New(zip.Config{Logger: luxlog.New("test"), DisableStartupMessage: true})
	app2.Use(cloud.Bridge())
	if err := Use(app2, cloud.Deps{}); err != nil {
		t.Fatalf("Use after frozen plane: %v", err)
	}
}
