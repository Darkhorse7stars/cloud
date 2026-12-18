// Copyright 2026 Hanzo AI, Inc. All rights reserved.

package plane

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"zap-proto.io/zip"
)

func TestBeginActivityCancellationAlwaysReleases(t *testing.T) {
	var (
		mu     sync.Mutex
		events []ActivityIn
	)
	unreg := RegisterActivityHook(func(in ActivityIn) ActivityAck {
		mu.Lock()
		events = append(events, in)
		mu.Unlock()
		return ActivityAck{Known: true, Running: true}
	})
	defer unreg()

	ctx, cancel := context.WithCancel(context.Background())
	end := BeginActivity(ctx, "search", ActivityPlane)
	cancel() // Cancel caller context mid-flight before releasing.
	end()
	end() // Idempotent: second release must be a no-op.

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("got %d activity events, want 2 (+1 and -1): %+v", len(events), events)
	}
	if events[0] != (ActivityIn{App: "search", Kind: ActivityPlane, Delta: 1}) {
		t.Errorf("event[0] = %+v, want +1 plane", events[0])
	}
	if events[1] != (ActivityIn{App: "search", Kind: ActivityPlane, Delta: -1}) {
		t.Errorf("event[1] = %+v, want -1 plane", events[1])
	}
}

func TestTrackStreamAndTrackJobPinAndRelease(t *testing.T) {
	var (
		mu     sync.Mutex
		events []ActivityIn
	)
	unreg := RegisterActivityHook(func(in ActivityIn) ActivityAck {
		mu.Lock()
		events = append(events, in)
		mu.Unlock()
		return ActivityAck{Known: true, Running: true}
	})
	defer unreg()

	endStream := TrackStream(context.Background(), "agent")
	endJob := TrackJob(context.Background(), "studio")
	endStream()
	endJob()

	mu.Lock()
	defer mu.Unlock()
	want := []ActivityIn{
		{App: "agent", Kind: ActivityStream, Delta: 1},
		{App: "studio", Kind: ActivityJob, Delta: 1},
		{App: "agent", Kind: ActivityStream, Delta: -1},
		{App: "studio", Kind: ActivityJob, Delta: -1},
	}
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d: %+v", len(events), len(want), events)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Errorf("event[%d] = %+v, want %+v", i, events[i], want[i])
		}
	}
}

func TestPlaneCallAccountsActivityInProcess(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "pa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("ZIP_RUNTIME_DIR", dir)
	Unbind()
	t.Cleanup(Unbind)

	var (
		mu       sync.Mutex
		inFlight int64
		seenPeak int64
	)
	unreg := RegisterActivityHook(func(in ActivityIn) ActivityAck {
		mu.Lock()
		inFlight += int64(in.Delta)
		if inFlight > seenPeak {
			seenPeak = inFlight
		}
		cur := inFlight
		mu.Unlock()
		return ActivityAck{Known: true, Running: true, Active: cur}
	})
	defer unreg()

	srv := zip.New(zip.Config{AppName: "probe-inproc", DisableStartupMessage: true})
	var activeInside int64
	srv.Post("/ping", func(context.Context, *StartIn) (*Started, error) {
		mu.Lock()
		activeInside = inFlight
		mu.Unlock()
		return &Started{Addr: "ok", Known: true}, nil
	}, zip.WithOperationID("probe_ping"))

	// Serve via real unix socket in temp dir so Call exercises the plane wire.
	sock := zip.SocketPath("probe-inproc")
	done := make(chan struct{})
	go func() { _ = srv.Listen(sock); close(done) }()
	t.Cleanup(func() { _ = srv.Shutdown(); <-done })

	// Wait for socket to accept.
	for range 200 {
		if up, _ := Listening(sock); up {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	out, err := Call[StartIn, Started](context.Background(), "probe-inproc", "probe_ping", &StartIn{App: "probe-inproc"})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if out == nil || out.Addr != "ok" {
		t.Fatalf("Call output = %+v, want ok", out)
	}
	if activeInside != 1 {
		t.Fatalf("in-flight plane count inside handler = %d, want 1", activeInside)
	}
	mu.Lock()
	finalInFlight := inFlight
	mu.Unlock()
	if finalInFlight != 0 {
		t.Fatalf("in-flight plane count after Call = %d, want 0 (leaked refcount)", finalInFlight)
	}
}
