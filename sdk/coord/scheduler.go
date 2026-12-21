package coord

import (
	"context"
	"time"
)

// Wake signals an event-driven leader loop without blocking. Paired with a
// buffered(1) channel, bursts of mutations coalesce cleanly into a single
// wake-up instead of queuing redundant passes.
func Wake(ch chan<- struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// RunAsLeader executes fn strictly on the single replica holding leaseKey.
//
// Event-driven first: whenever wake receives a signal, RunAsLeader immediately
// invokes fn under the deployment lease and resets any safety timer so steady
// event traffic never triggers redundant idle sweeps. safetyInterval is a slow
// fallback used only when completely idle; pass safetyInterval <= 0 for a
// strictly event-driven loop with zero timers.
//
// If c is nil, coord.Default() is used. If both wake is nil and
// safetyInterval <= 0, RunAsLeader returns immediately.
func RunAsLeader(
	ctx context.Context,
	c *Coord,
	leaseKey string,
	wake <-chan struct{},
	safetyInterval time.Duration,
	fn func(context.Context),
) {
	if fn == nil || (wake == nil && safetyInterval <= 0) {
		return
	}
	if c == nil {
		c = Default()
	}
	lead := c.Lead(leaseKey)

	var timer *time.Timer
	var timerC <-chan time.Time
	if safetyInterval > 0 {
		timer = time.NewTimer(safetyInterval)
		defer timer.Stop()
		timerC = timer.C
	}

	resetSafety := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(safetyInterval)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-wake:
			if !ok {
				wake = nil
				if timer == nil {
					return
				}
				continue
			}
			_ = lead.Do(ctx, fn)
			resetSafety()
		case <-timerC:
			_ = lead.Do(ctx, fn)
			resetSafety()
		}
	}
}

// RunAsLeader runs fn under leaseKey on this coordinator, waking immediately on
// wake and falling back to safetyInterval only while idle.
func (c *Coord) RunAsLeader(
	ctx context.Context,
	leaseKey string,
	wake <-chan struct{},
	safetyInterval time.Duration,
	fn func(context.Context),
) {
	RunAsLeader(ctx, c, leaseKey, wake, safetyInterval, fn)
}
