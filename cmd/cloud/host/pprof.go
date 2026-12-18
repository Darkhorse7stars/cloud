package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"runtime"
	"strings"
	"sync"
	"time"

	luxlog "lux.network/log"
)

// startPprof binds a diagnostic net/http/pprof listener strictly on a loopback
// address when addr is non-empty, leaving http.DefaultServeMux untouched.
func startPprof(ctx context.Context, addr string, log luxlog.Logger) (func(context.Context), error) {
	stop, _, err := startPprofListen(ctx, addr, log)
	return stop, err
}

func startPprofListen(ctx context.Context, addr string, log luxlog.Logger) (func(context.Context), string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, "", nil
	}
	if err := validateLoopbackAddr(addr); err != nil {
		return nil, "", err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, "", fmt.Errorf("pprof listen %s: %w", addr, err)
	}

	runtime.SetMutexProfileFraction(5)
	runtime.SetBlockProfileRate(10000)

	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	var once sync.Once
	stop := func(stopCtx context.Context) {
		once.Do(func() {
			if stopCtx == nil {
				stopCtx = context.Background()
			}
			c, cancel := context.WithTimeout(stopCtx, 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(c)
		})
	}

	go func() {
		<-ctx.Done()
		stop(context.Background())
	}()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && log != nil {
			log.Warn("pprof server exited", "addr", ln.Addr().String(), "err", err)
		}
	}()

	if log != nil {
		log.Info("pprof loopback listener started", "addr", ln.Addr().String())
	}
	return stop, ln.Addr().String(), nil
}

func validateLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("pprof address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("pprof address %q refused: must bind to a loopback host (127.0.0.1, ::1, or localhost)", addr)
	}
	return nil
}
