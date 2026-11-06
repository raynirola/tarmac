// Stall diagnostics: what's waiting, and for how long, so a request that hangs says
// where. API requests and the Docker requests that should answer promptly are tracked
// while in progress. One still waiting after a minute is logged (once); an API request
// still running after five minutes also gets every goroutine's stack written to
// var/stalls, at most once every ten minutes, to see what it's stuck on.

package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// stallEntry is one thing in progress: an API request, or a Docker request.
type stallEntry struct {
	what   string
	api    bool
	start  time.Time
	warned atomic.Bool
}

// What's in progress, and when every goroutine's stack was last written.
var (
	inflight sync.Map // *stallEntry → struct{}
	lastDump atomic.Int64
)

// When something in progress is logged, when a stalled API request gets a dump, and
// when a finished request counts as slow.
const (
	stallWarn = time.Minute
	stallDump = 5 * time.Minute
	slowAPI   = 30 * time.Second
)

// track records something in progress until the returned func is called.
func track(what string, api bool) func() {
	p := &stallEntry{what: what, api: api, start: time.Now()}
	inflight.Store(p, struct{}{})
	return func() { inflight.Delete(p) }
}

// longLived are requests that stay open by design: live streams, followed logs,
// terminals.
func longLived(r *http.Request) bool {
	if r.Header.Get("Upgrade") != "" || r.URL.Query().Get("follow") != "" {
		return true
	}
	for _, s := range []string{"/stream", "/logs", "/terminal", "/console", "/events"} {
		if strings.Contains(r.URL.Path, s) {
			return true
		}
	}
	return false
}

// watchRequests tracks the API's requests, and logs those that took over 30 seconds.
func watchRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if longLived(r) {
			next.ServeHTTP(w, r)
			return
		}
		what := r.Method + " " + r.URL.Path
		done := track(what, true)
		start := time.Now()
		defer func() {
			done()
			if took := time.Since(start); took > slowAPI {
				slog.Warn("slow request", "request", what, "took", took.Round(time.Millisecond))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// watchStalls checks what's in progress every 30 seconds.
func watchStalls() {
	for range time.Tick(30 * time.Second) {
		dump := false
		inflight.Range(func(k, _ any) bool {
			p := k.(*stallEntry)
			age := time.Since(p.start)
			if age > stallWarn && p.warned.CompareAndSwap(false, true) {
				slog.Warn("still waiting", "for", p.what, "since", age.Round(time.Second))
			}
			dump = dump || (p.api && age > stallDump)
			return true
		})
		if dump && time.Since(time.Unix(0, lastDump.Load())) > 10*time.Minute {
			lastDump.Store(time.Now().UnixNano())
			if path, err := dumpGoroutines(); err == nil {
				slog.Warn("a request has run over five minutes; wrote every goroutine's stack", "file", path)
			} else {
				slog.Warn("writing a stall dump", "err", err)
			}
		}
	}
}

// dumpGoroutines writes what's in progress and every goroutine's stack to a new file
// in var/stalls, returning its path.
func dumpGoroutines() (string, error) {
	dir := filepath.Join(dataDir, "stalls")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, time.Now().Format("2006-01-02T15-04-05")+".txt")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	inflight.Range(func(k, _ any) bool {
		p := k.(*stallEntry)
		fmt.Fprintf(f, "in progress %s: %s\n", time.Since(p.start).Round(time.Second), p.what)
		return true
	})
	fmt.Fprintln(f)
	return path, pprof.Lookup("goroutine").WriteTo(f, 2)
}
