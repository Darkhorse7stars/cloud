package reward

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	rewardmod "hanzo.ai/reward"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk"
)

//go:generate go run zap-proto.io/zip/cmd/zipdoc

// Intervals of the feeders' loops.
const (
	feedEvery = 15 * time.Minute
	postEvery = time.Hour
)

// mounted is what Shutdown stops.
var mounted struct {
	sync.Mutex
	stop  func()
	state *state
}

// Use mounts the module on app, opens its store, registers this app's own
// operations and starts the feeders.
func Use(app cloud.Router, deps cloud.Deps) error {
	// Register internal plane ops synchronously before any store I/O so
	// concurrent/retried embedded mounts never race in zip.registerTyped or
	// attempt to mutate a frozen cloud.Plane().
	exposePlane()
	b := cloud.NewBase(deps, "reward")
	db, closeDB, err := openStore(b.DataDir)
	if err != nil {
		return fmt.Errorf("reward: open the store: %w", err)
	}
	badges := newRewardBadgeCache()
	app.Use(zip.H(badges.middleware))
	eng, err := rewardmod.Mount(app, rewardmod.Config{DB: db, Log: slog.Default().With("subsystem", "reward")})
	if err != nil {
		_ = closeDB()
		return err
	}
	s := &state{eng: eng, db: db, base: b}
	if err := ready(db); err != nil {
		_ = closeDB()
		return err
	}
	s.routes(app)
	stop := s.start()
	mounted.Lock()
	prevStop := mounted.stop
	mounted.stop, mounted.state = func() { stop(); _ = closeDB() }, s
	planeState.Store(s)
	mounted.Unlock()
	if prevStop != nil {
		prevStop()
	}
	b.Log.Info("reward mounted", "prefix", "/v1/reward", "admin", "/v1/admin/reward")
	return nil
}

// Shutdown stops the feeders and closes the store. Idempotent.
func Shutdown(context.Context) error {
	mounted.Lock()
	stop := mounted.stop
	mounted.stop = nil
	mounted.state = nil
	planeState.Store(nil)
	mounted.Unlock()
	if stop != nil {
		stop()
	}
	return nil
}

// start runs the feeder loops under their deployment leases on a single coalesced
// timer goroutine (instead of one ticker goroutine per loop), and returns the func
// that stops it and waits for any pass in flight.
func (s *state) start() func() {
	done := make(chan struct{})
	var wg sync.WaitGroup

	type job struct {
		name  string
		every time.Duration
		next  time.Time
		lead  interface {
			Do(context.Context, func(context.Context)) error
		}
		passes []func(context.Context) error
	}
	now := time.Now()
	jobs := []*job{
		{
			name:   "usage",
			every:  feedEvery,
			next:   now.Add(feedEvery),
			lead:   s.base.Coord.Lead("reward:usage"),
			passes: []func(context.Context) error{s.sweepUsage, s.sweepModels, s.sweepReferrals},
		},
		{
			name:   "milestones",
			every:  postEvery,
			next:   now.Add(postEvery),
			lead:   s.base.Coord.Lead("reward:milestones"),
			passes: []func(context.Context) error{s.daily("tenure", s.sweepTenure), s.daily("streak", s.sweepStreaks), s.daily("founders", s.sweepFounders)},
		},
		{
			name:   "posts",
			every:  postEvery,
			next:   now.Add(postEvery),
			lead:   s.base.Coord.Lead("reward:posts"),
			passes: []func(context.Context) error{func(ctx context.Context) error { s.sweepPosts(ctx); return nil }},
		},
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			earliest := jobs[0].next
			for _, j := range jobs[1:] {
				if j.next.Before(earliest) {
					earliest = j.next
				}
			}
			wait := time.Until(earliest)
			if wait < 0 {
				wait = 0
			}
			t := time.NewTimer(wait)
			select {
			case <-done:
				t.Stop()
				return
			case <-t.C:
			}
			now := time.Now()
			for _, j := range jobs {
				if now.Before(j.next) {
					continue
				}
				_ = j.lead.Do(context.Background(), func(ctx context.Context) {
					for _, pass := range j.passes {
						if err := pass(ctx); err != nil {
							s.base.Log.Warn("reward: a feeder pass failed; it is tried again", "loop", j.name, "err", err)
						}
					}
				})
				j.next = time.Now().Add(j.every)
			}
		}
	}()
	return func() { close(done); wg.Wait() }
}
