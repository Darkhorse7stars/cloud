package session

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
	"time"
)

// Two tenants' streams interleave on one connection with messages of every size around
// a frame; each must read back exactly its own bytes, under -race. Frame buffers and the
// write queue are reused, so a mix-up between streams would show as foreign bytes.
func TestTwoTenantsInterleavedReadOnlyTheirOwnBytes(t *testing.T) {
	srv, c := pair(t, Config{})
	srv.Handle("echo", echo)
	sizes := []int{1, 100, maxFrame - 1, maxFrame, maxFrame + 1, 3*maxFrame + 7, 300 << 10}
	var wg sync.WaitGroup
	for _, tenant := range []byte{'A', 'B', 'C', 'D'} {
		st, err := c.Open(ctx(t), "echo", []byte{tenant})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Recv(ctx(t)); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := 0; round < 20; round++ {
				for _, n := range sizes {
					msg := bytes.Repeat([]byte{tenant}, n)
					errc := make(chan error, 1)
					go func() { errc <- st.Send(ctx(t), msg) }()
					got, err := st.Recv(ctx(t))
					if err != nil || !bytes.Equal(got, msg) {
						t.Errorf("tenant %c: %d bytes back for %d sent (%v)", tenant, len(got), n, err)
						return
					}
					if err := <-errc; err != nil {
						t.Error(err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

// TestSessionNumbers prints a call's latency (open a stream, read the reply) at one and
// sixty-four callers, and the rate of a 64 MiB one-way transfer. SESSION_BENCH=1 to run.
func TestSessionNumbers(t *testing.T) {
	if os.Getenv("SESSION_BENCH") == "" {
		t.Skip("set SESSION_BENCH=1")
	}
	srv, c := pair(t, Config{})
	srv.Handle("noop", func(_ context.Context, _ Peer, _ []byte, st *Stream) {
		_ = st.Send(st.Context(), []byte("ok"))
		_ = st.Close()
	})
	chunk := make([]byte, 1<<20)
	srv.Handle("down", func(_ context.Context, _ Peer, _ []byte, st *Stream) {
		for range 64 {
			if st.Send(st.Context(), chunk) != nil {
				return
			}
		}
		_ = st.Close()
	})
	call := func() time.Duration {
		began := time.Now()
		st, err := c.Open(ctx(t), "noop", nil)
		if err != nil {
			t.Error(err)
			return 0
		}
		if _, err := st.Recv(ctx(t)); err != nil {
			t.Error(err)
		}
		return time.Since(began)
	}
	for _, callers := range []int{1, 64} {
		per := 4000 / callers
		var mu sync.Mutex
		var lat []time.Duration
		var wg sync.WaitGroup
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range per {
					d := call()
					mu.Lock()
					lat = append(lat, d)
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
		q := func(p int) time.Duration { return lat[len(lat)*p/100] }
		fmt.Printf("NOOP callers=%d p50=%v p95=%v p99=%v\n", callers, q(50), q(95), q(99))
	}
	for range 3 {
		began := time.Now()
		st, err := c.Open(ctx(t), "down", nil)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for {
			m, err := st.Recv(ctx(t))
			if err != nil {
				break
			}
			n += len(m)
		}
		el := time.Since(began)
		fmt.Printf("DOWNLOAD %d MiB in %v = %.0f MiB/s\n", n>>20, el.Round(time.Millisecond), float64(n>>20)/el.Seconds())
	}
}
