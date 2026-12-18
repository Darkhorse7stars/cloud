// Copyright 2026 Hanzo AI, Inc. All rights reserved.

package plane

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"zap-proto.io/zip"
)

// HostActivity is the host router's unified activity-accounting op on [HostApp].
// Every direct plane call, long-lived stream, wire connection, and durable job
// reports begin (+1) and end (-1) through this contract so the host never evicts
// a plugin while work is active and promotes frequently reused plugins across
// adaptive retention tiers.
const HostActivity = "host_activity"

// ActivityKind identifies which execution path holds a live reference on a
// capability plugin.
type ActivityKind string

const (
	ActivityHTTP   ActivityKind = "http"
	ActivityPlane  ActivityKind = "plane"
	ActivityStream ActivityKind = "stream"
	ActivityWire   ActivityKind = "wire"
	ActivityJob    ActivityKind = "job"
)

// ActivityIn reports one active-reference transition (+1 begin, -1 end) or
// touch (0) for a named capability plugin.
type ActivityIn struct {
	App   string       `json:"app"`
	Kind  ActivityKind `json:"kind"`
	Delta int32        `json:"delta"`
}

// ActivityAck reports the host's view after recording the activity transition.
type ActivityAck struct {
	Known     bool  `json:"known"`
	Running   bool  `json:"running"`
	NeedsWake bool  `json:"needsWake"`
	Active    int64 `json:"active"`
}

// ActivityHook intercepts activity notifications in-process when running inside
// the host process itself, avoiding a unix-socket hop.
type ActivityHook func(in ActivityIn) ActivityAck

var activityHook atomic.Pointer[ActivityHook]

// RegisterActivityHook installs the host's in-process activity handler and
// returns an idempotent unregister function.
func RegisterActivityHook(fn ActivityHook) func() {
	if fn == nil {
		return func() {}
	}
	h := new(ActivityHook)
	*h = fn
	prev := activityHook.Swap(h)
	var once sync.Once
	return func() {
		once.Do(func() {
			if !activityHook.CompareAndSwap(h, prev) && prev == nil {
				activityHook.CompareAndSwap(h, nil)
			}
		})
	}
}

const activityTimeout = 500 * time.Millisecond

var (
	hostActMu   sync.Mutex
	hostActPath string
	hostActConn *zip.Conn
)

func closeHostActivityConn() {
	hostActMu.Lock()
	c := hostActConn
	hostActConn = nil
	hostActPath = ""
	hostActMu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func dialHostActivity(sock string) (*zip.Conn, error) {
	hostActMu.Lock()
	defer hostActMu.Unlock()
	if hostActConn != nil && hostActPath == sock {
		return hostActConn, nil
	}
	if hostActConn != nil {
		_ = hostActConn.Close()
		hostActConn = nil
		hostActPath = ""
	}
	c, err := zip.DialApp(HostApp)
	if err != nil {
		return nil, err
	}
	hostActConn = c
	hostActPath = sock
	return c, nil
}

func reportActivity(ctx context.Context, in ActivityIn) (ActivityAck, bool) {
	if strings.TrimSpace(in.App) == "" {
		return ActivityAck{}, false
	}
	if h := activityHook.Load(); h != nil && *h != nil {
		return (*h)(in), true
	}
	Bind()
	sock := zip.SocketPath(HostApp)
	if _, err := os.Stat(sock); err != nil {
		return ActivityAck{}, false
	}
	c, err := dialHostActivity(sock)
	if err != nil {
		return ActivityAck{}, false
	}
	// Release transitions (Delta < 0) ALWAYS use a detached context so mid-flight
	// caller cancellation never leaks a pinned reference on the host.
	callCtx := ctx
	if callCtx == nil || in.Delta < 0 {
		callCtx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(callCtx, activityTimeout)
	defer cancel()

	ack, err := zip.Call[ActivityIn, ActivityAck](callCtx, c, HostActivity, &in)
	if err != nil {
		// Invalidate the cached connection on transport failure; fail-soft so an
		// older host without host_activity or a transient socket reset never
		// breaks peer calls.
		closeHostActivityConn()
		return ActivityAck{}, false
	}
	if ack == nil {
		return ActivityAck{}, true
	}
	return *ack, true
}

// beginActivity pins app for kind (+1) and returns an idempotent release
// function (-1) plus whether the host indicated the plugin needs a wake.
func beginActivity(ctx context.Context, app string, kind ActivityKind) (end func(), needsWake bool) {
	ack, ok := reportActivity(ctx, ActivityIn{App: app, Kind: kind, Delta: 1})
	if !ok {
		return func() {}, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_, _ = reportActivity(context.Background(), ActivityIn{App: app, Kind: kind, Delta: -1})
		})
	}, ack.NeedsWake
}

// BeginActivity records the start of active work of kind against app and
// returns an idempotent release function that MUST be called when the work
// finishes (even on error or context cancellation).
func BeginActivity(ctx context.Context, app string, kind ActivityKind) func() {
	end, _ := beginActivity(ctx, app, kind)
	return end
}

// TrackStream pins app against idle and memory-pressure eviction for the full
// lifetime of an active SSE, WebSocket, or ZAP stream.
func TrackStream(ctx context.Context, app string) func() {
	return BeginActivity(ctx, app, ActivityStream)
}

// TrackJob pins app against idle and memory-pressure eviction while a durable
// task or scheduled job executes.
func TrackJob(ctx context.Context, app string) func() {
	return BeginActivity(ctx, app, ActivityJob)
}
