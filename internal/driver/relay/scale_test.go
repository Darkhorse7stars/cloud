package relay

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	kvc "github.com/hanzokv/go/v9"

	"hanzo.ai/cloud/internal/driver/kv/kvtest"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
)

const children = 60

// connections is how many clients the KV at url has open, this one excluded.
func connections(t *testing.T, url string) int {
	t.Helper()
	opt, err := kvc.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	c := kvc.NewClient(opt)
	defer c.Close()
	list, err := c.ClientList(context.Background()).Result()
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimSpace(list), "\n")) - 1
}

func pct(d []time.Duration, p float64) time.Duration {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[min(int(float64(len(d))*p), len(d)-1)]
}

// work is what one child does: take its place, read the live set, listen on a
// channel, and then spend from a window every child shares.
func work(t *testing.T, c *coord.Coord, i int, spends int) (first time.Duration, ops []time.Duration) {
	ctx := context.Background()
	t0 := time.Now()
	c.Start(ctx)
	c.Spend(ctx, "w", []string{"k"}, []int{1}, 1<<30, time.Minute)
	first = time.Since(t0)
	stop := c.Subscribe("topic", func(string, []byte) {}, nil)
	t.Cleanup(stop)
	for range spends {
		t1 := time.Now()
		c.Spend(ctx, "w", []string{"k"}, []int{1}, 1<<30, time.Minute)
		ops = append(ops, time.Since(t1))
	}
	return first, ops
}

// TestScale puts the same 60 children on the KV directly and through the host
// and says what each costs: connections held, time from a fresh child to its
// first answer, and the latency of an operation with every child busy. It
// prints; what it asserts is that the host's connections do not grow with the
// children.
func TestScale(t *testing.T) {
	url := kvtest.KV(t)
	base := connections(t, url)
	hostURL := kvtest.KV(t) // its own server: a Coord does not close the KV client it opened
	cfg := func(url string) coord.Config {
		return coord.Config{URL: url, Deployment: "test", Self: coord.Member{ID: "pod", Addr: "pod:8443"}, Instance: "pod", Secret: coordtest.Secret, Periods: coord.Periods{Refresh: 200 * time.Millisecond}}
	}
	run := func(name, url string, base int, mk func(i int) *coord.Coord) int {
		var (
			mu     sync.Mutex
			firsts []time.Duration
			ops    []time.Duration
			wg     sync.WaitGroup
			cs     []*coord.Coord
		)
		for i := range children {
			c := mk(i)
			cs = append(cs, c)
		}
		for i, c := range cs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f, o := work(t, c, i, 200)
				mu.Lock()
				firsts, ops = append(firsts, f), append(ops, o...)
				mu.Unlock()
			}()
		}
		wg.Wait()
		time.Sleep(300 * time.Millisecond)
		n := connections(t, url) - base
		t.Logf("%-7s %d children: %d KV connections; first answer p50 %v p99 %v; op p50 %v p99 %v",
			name, children, n, pct(firsts, .5), pct(firsts, .99), pct(ops, .5), pct(ops, .99))
		for _, c := range cs {
			c.Close(context.Background())
		}
		return n
	}

	direct := run("direct", url, base, func(i int) *coord.Coord {
		c, err := coord.New(cfg(url))
		if err != nil {
			t.Fatal(err)
		}
		return c
	})

	hbase := connections(t, hostURL)
	root, err := coord.New(cfg(hostURL))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close(context.Background()) })
	b, bus := root.Backing()
	srv := New(b, bus, root.Prefix())
	h := &host{srv: srv}
	viaHost := run("relay", hostURL, hbase, func(i int) *coord.Coord {
		return coord.OnBackend(NewClient(&child{h: h, peer: Peer{App: "app" + strconv.Itoa(i), PID: 1000 + i}}), cfg(hostURL))
	})
	if viaHost >= direct || viaHost > 20 {
		t.Fatalf("the host held %d connections for %d children; direct held %d", viaHost, children, direct)
	}
}
