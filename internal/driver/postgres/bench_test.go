package postgres_test

import (
	"bufio"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/internal/sqltest"
	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"
)

// benchHost is what a benchmark child is started under: how its environment names the
// server and how the host learns who it is. It is nil when the child dials for itself.
type benchHost interface {
	env() []string
	register(pid int, app string)
}

var makeBenchHost func(t *testing.T) benchHost

const benchHold = 8 * time.Second

// TestSessionBenchChild is one child of the benchmark: it opens a store, runs its first
// query, times a thousand more and holds what it has.
func TestSessionBenchChild(t *testing.T) {
	if os.Getenv("SQL_BENCH_CHILD") == "" {
		t.Skip("run by TestBenchSixtyChildren")
	}
	dir := t.TempDir()
	began := time.Now()
	db, err := locus.Open(namespace.MustOrg("acme"), os.Getenv("SQL_BENCH_SUB"), dir)
	if err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
	var one int
	if err := db.QueryRow(`SELECT id FROM thing WHERE id = $1`, 1).Scan(&one); err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
	fmt.Println("FIRST", time.Since(began).Microseconds())
	// Every child measures its steady queries together, after all have made their first.
	fmt.Println("WARM")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	lat := make([]int64, 0, 1000)
	if every, err := time.ParseDuration(os.Getenv("SQL_BENCH_EVERY")); err == nil && every > 0 {
		// Open loop: queries arrive on a fixed schedule whether or not the last one has
		// answered, and each is timed from its scheduled arrival, so a slow answer
		// cannot hide by delaying the next question.
		var mu sync.Mutex
		var wg sync.WaitGroup
		start := time.Now().Add(50 * time.Millisecond)
		for i := 0; i < 400; i++ {
			at := start.Add(time.Duration(i) * every)
			time.Sleep(time.Until(at))
			wg.Add(1)
			go func() {
				defer wg.Done()
				var id int
				if err := db.QueryRow(`SELECT id FROM thing WHERE id = $1`, 1).Scan(&id); err != nil {
					fmt.Println("FAIL", err)
					os.Exit(1)
				}
				mu.Lock()
				lat = append(lat, time.Since(at).Microseconds())
				mu.Unlock()
			}()
		}
		wg.Wait()
	} else {
		for i := 0; i < 1000; i++ {
			s := time.Now()
			if err := db.QueryRow(`SELECT id FROM thing WHERE id = $1`, 1).Scan(&one); err != nil {
				fmt.Println("FAIL", err)
				os.Exit(1)
			}
			lat = append(lat, time.Since(s).Microseconds())
		}
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	fmt.Println("P50", lat[len(lat)/2])
	fmt.Println("P99", lat[len(lat)*99/100])
	fmt.Println("READY")
	time.Sleep(benchHold)
}

func TestBenchSixtyChildren(t *testing.T) {
	if os.Getenv("SQL_BENCH") == "" {
		t.Skip("set SQL_BENCH=1")
	}
	dsn := sqltest.Server(t)
	// One child per app, as in the fleet: each opens a subsystem its own app owns.
	owned := map[string]string{}
	for sub, app := range manifest.SQLStores {
		if manifest.SQLRefRequired(app) {
			continue // the benchmark's children run no request a reference could name
		}
		if cur, ok := owned[app]; !ok || sub < cur {
			owned[app] = sub
		}
	}
	apps := make([]string, 0, len(owned))
	for app := range owned {
		apps = append(apps, app)
	}
	sort.Strings(apps)
	for _, app := range apps {
		db, err := locus.Open(namespace.MustOrg("acme"), owned[app], t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE thing (id BIGINT PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO thing VALUES (1)`); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	backends := func() int {
		var n int
		_ = admin.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() AND backend_type = 'client backend'`).Scan(&n)
		return n
	}
	before := backends()

	var host benchHost
	if makeBenchHost != nil {
		host = makeBenchHost(t)
	}
	n := 60
	if v, err := strconv.Atoi(os.Getenv("SQL_BENCH_N")); err == nil {
		n = v
	}
	type result struct{ first, p50, p99 int64 }
	var (
		mu      sync.Mutex
		results []result
		ready   sync.WaitGroup
		done    sync.WaitGroup
	)
	if n > len(apps) {
		t.Fatalf("only %d apps own stores", len(apps))
	}
	var ins []io.WriteCloser
	var warm sync.WaitGroup
	for i := 0; i < n; i++ {
		app := apps[i]
		warm.Add(1)
		cmd := exec.Command(os.Args[0], "-test.run=^TestSessionBenchChild$", "-test.timeout=5m")
		env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.Getenv("TMPDIR"),
			"SQL_BENCH_CHILD=1", "SQL_BENCH_SUB=" + owned[app], "CLOUD_ENV=test", "CLOUD_SQL_CONNS=4", "ZIP_ADDR=/unused.sock", "SQL_BENCH_EVERY=" + os.Getenv("SQL_BENCH_EVERY")}
		if host != nil {
			env = append(env, host.env()...)
		} else {
			env = append(env, "CLOUD_SQL_DSN="+os.Getenv(locus.Env))
			if d := os.Getenv("SQL_BENCH_DIAL"); d != "" {
				env = append(env, "CLOUD_SQL_DIAL_TIMEOUT="+d)
			}
		}
		cmd.Env = env
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		ins = append(ins, in)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if host != nil {
			host.register(cmd.Process.Pid, app)
		}
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			var r result
			signalled, warmed := false, false
			sc := bufio.NewScanner(out)
			for sc.Scan() {
				f := strings.Fields(sc.Text())
				if len(f) == 0 {
					continue
				}
				v := int64(0)
				if len(f) > 1 {
					v, _ = strconv.ParseInt(f[1], 10, 64)
				}
				switch f[0] {
				case "FIRST":
					r.first = v
				case "P50":
					r.p50 = v
				case "P99":
					r.p99 = v
				case "FAIL":
					t.Error(sc.Text())
				case "WARM":
					warm.Done()
					warmed = true
				case "READY":
					mu.Lock()
					results = append(results, r)
					mu.Unlock()
					ready.Done()
					signalled = true
				}
			}
			if !warmed {
				warm.Done()
			}
			if !signalled {
				ready.Done()
			}
			_ = cmd.Wait()
		}()
	}
	warm.Wait()
	peak := 0
	stopSample := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			if b := backends(); b > peak {
				peak = b
			}
			select {
			case <-stopSample:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	for _, in := range ins {
		_, _ = io.WriteString(in, "go\n")
	}
	ready.Wait()
	close(stopSample)
	<-sampled
	atReady := backends()
	time.Sleep(3 * time.Second)
	later := backends()
	done.Wait()

	pct := func(f func(result) int64, q int) int64 {
		xs := make([]int64, len(results))
		for i, r := range results {
			xs[i] = f(r)
		}
		sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
		return xs[min(len(xs)-1, len(xs)*q/100)]
	}
	t.Logf("BENCH children=%d first_query_us p50=%d p95=%d max=%d | query_us p50(median child)=%d p99(median child)=%d p99(worst child)=%d | backends before=%d peak_during_queries=%d at_ready=%d 3s_later=%d",
		len(results),
		pct(func(r result) int64 { return r.first }, 50), pct(func(r result) int64 { return r.first }, 95), pct(func(r result) int64 { return r.first }, 100),
		pct(func(r result) int64 { return r.p50 }, 50), pct(func(r result) int64 { return r.p99 }, 50), pct(func(r result) int64 { return r.p99 }, 100),
		before, peak, atReady, later)
}
