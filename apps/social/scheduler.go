package social

import (
	"context"
	"time"

	"hanzo.ai/cloud/sdk/env"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/sdk"
)

// scheduler.go is the in-process scheduler: a periodic goroutine that advances every
// org's `scheduled → published` posts whose time has arrived, by invoking the ONE
// publish path (publishPost). It is the native, in-binary equivalent of the live stack's
// Temporal timer + hourly missing-post safety-net poller (github.com/hanzoai/social
// orchestrator) — folded to a single self-contained sweep, no external scheduler, no
// Redis, no Temporal. It mirrors clients/commerce/sweep.go (ticker + idempotent stop).

const (
	// schedulerIntervalEnv overrides the sweep cadence (Go duration; "0"/"off"/"false"
	// disables). Default is a tight cadence — scheduling granularity, not a money loop.
	schedulerIntervalEnv     = "CLOUD_SOCIAL_SCHEDULER_INTERVAL"
	defaultSchedulerInterval = 30 * time.Second

	// schedulerBatch bounds how many due posts one tick dispatches, so a large backlog
	// drains over several ticks rather than blocking a single tick unboundedly.
	schedulerBatch = 100

	// publishTimeout bounds one post's publish attempt inside a tick (a slow provider
	// edge never wedges the sweep).
	publishTimeout = 10 * time.Minute

	// publishStale is how long a post may be 'publishing' before the process that
	// claimed it is taken to be gone: twice the longest attempt a scheduler tick makes,
	// which also covers one made over HTTP (a request ends within the platform's
	// ceiling, 15 minutes).
	publishStale = 2 * publishTimeout
)

// schedulerInterval resolves the sweep cadence from env. "0"/"off"/"false" disables; an
// unparseable value disables (fail-safe — never silently pick a surprising cadence).
func schedulerInterval(log luxlog.Logger) time.Duration {
	raw := env.Or(schedulerIntervalEnv, "")
	switch raw {
	case "":
		return defaultSchedulerInterval
	case "0", "off", "false":
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Warn("invalid "+schedulerIntervalEnv+" — social scheduler disabled", "value", raw, "err", err)
		return 0
	}
	return d
}

// startScheduler launches the periodic due-post sweep and returns its stop function
// (never nil, idempotent).
//
// IT HAS NO ELECTION, and unlike its siblings it has nothing to elect on: this
// subsystem holds ONE system-namespace file (store.go) rather than a store per
// org, and sweepDue is a single cross-org query, so there is no namespace to ask
// OrgStore.Owned about. Do not read that as one scheduler per deployment — every
// pod mounts every subsystem, which is the premise apps/sync/scheduler.go records
// as false. Whether two replicas can reach one scheduled row turns on whether a
// system-namespace store is replicated at all, and that question is open.
func startScheduler(s *cloud.Service[state]) func() {
	interval := schedulerInterval(s.Log)
	if interval == 0 {
		s.Log.Info("social scheduler disabled", "env", schedulerIntervalEnv)
		return func() {}
	}
	lead := s.Coord.Lead(schedulerLoop)
	done := make(chan struct{})
	stopped := make(chan struct{})
	wake := make(chan struct{}, 1)
	signalWake := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	// Wake locally AND broadcast to peer replicas over the shared coordinator bus
	// whenever a scheduled post is written so idle replicas execute zero DB queries.
	s.State.store.setOnScheduled(func() {
		signalWake()
		if s.Coord != nil && s.Coord.Shared() {
			_ = s.Coord.Publish(schedulerWakeSubject, nil)
		}
	})
	var unsub func()
	if s.Coord != nil && s.Coord.Shared() {
		unsub = s.Coord.Subscribe(schedulerWakeSubject, func(string, []byte) {
			signalWake()
		}, func() {
			signalWake()
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(stopped)
		for {
			nextAt, hasScheduled, err := s.State.store.NextScheduledAt(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				// Transient DB error: retry after interval rather than spinning.
				t := time.NewTimer(interval)
				select {
				case <-done:
					t.Stop()
					return
				case <-wake:
					t.Stop()
				case <-t.C:
				}
				continue
			}
			if !hasScheduled {
				// Zero scheduled posts: suspend completely with zero timers and zero DB queries.
				select {
				case <-done:
					return
				case <-wake:
					continue
				}
			}
			wait := time.Until(time.Unix(nextAt, 0))
			if wait <= 0 {
				_ = lead.Do(ctx, func(context.Context) { sweepDue(s) })
				// If due posts remain (e.g. standby replica or retryable batch), wait interval
				// unless woken sooner so a non-leader pod never tight-loops on NextScheduledAt.
				t := time.NewTimer(interval)
				select {
				case <-done:
					t.Stop()
					return
				case <-wake:
					t.Stop()
				case <-t.C:
				}
				continue
			}
			t := time.NewTimer(wait)
			select {
			case <-done:
				t.Stop()
				return
			case <-wake:
				t.Stop()
			case <-t.C:
				_ = lead.Do(ctx, func(context.Context) { sweepDue(s) })
			}
		}
	}()
	s.Log.Info("social scheduler started (event-driven zero-idle)", "interval", interval, "batch", schedulerBatch)

	// stop signals the loop AND waits for an in-flight sweep to finish, so Shutdown never
	// closes the store out from under a running publish. Idempotent.
	var once bool
	return func() {
		if once {
			return
		}
		once = true
		s.State.store.setOnScheduled(nil)
		if unsub != nil {
			unsub()
		}
		cancel()
		close(done)
		<-stopped
	}
}

// schedulerLoop names the scheduler's lease: one process in the deployment publishes.
const (
	schedulerLoop        = "social:scheduler"
	schedulerWakeSubject = "social.scheduled"
)

// sweepDue publishes every due scheduled post (across orgs), one at a time, through the
// org-scoped publish path. A single post's failure never aborts the sweep — it is
// recorded on that post (publishPost) and the sweep moves on. A failed post drops out of
// 'scheduled', so it is never re-swept in a loop (a user retries it explicitly). Each
// post is fenced before it is published: a sweep that outlives this process's hold on
// the scheduler stops before its next post.
func sweepDue(s *cloud.Service[state]) {
	lead := s.Coord.Lead(schedulerLoop)
	if err := recoverStale(s); err != nil {
		s.Log.Error("social scheduler: recover interrupted publishes failed", "err", err)
	}
	due, err := s.State.store.DueScheduled(context.Background(), time.Now().Unix(), schedulerBatch)
	if err != nil {
		s.Log.Error("social scheduler: due query failed", "err", err)
		return
	}
	if len(due) == 0 {
		return
	}
	published, failed := 0, 0
	for _, d := range due {
		if lead.Hold(context.Background()) != nil {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
		post, perr := publishPost(ctx, s, d.Org, d.ID)
		cancel()
		if perr == nil && post.Status == statusPublished {
			published++
			continue
		}
		failed++ // not-configured / provider failure / vanished — recorded on the post
	}
	s.Log.Info("social scheduler sweep", "due", len(due), "published", published, "failed", failed)
}

// recoverStale fails the posts a process that is gone left 'publishing'. It runs at
// mount and at every sweep: a replica that dies mid-publish is found by whichever
// process leads the scheduler within publishStale, and not only by the next start.
func recoverStale(s *cloud.Service[state]) error {
	n, err := s.State.store.RecoverStuckPublishing(context.Background(), time.Now().Unix(), int64(publishStale.Seconds()))
	if err == nil && n > 0 {
		s.Log.Warn("social: reset interrupted publishes to failed", "count", n)
	}
	return err
}
