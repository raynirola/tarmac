// Command edge is the neocloud edge router. It sends <app>.<APPS_DOMAIN> traffic to the
// app's live container, following the routes the API publishes to the NATS "routes" bucket.
// It keeps serving its last-known routes if the API or NATS goes away.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type routeTable struct {
	mu     sync.RWMutex
	routes map[string]*httputil.ReverseProxy // app name → proxy to its live container
}

func main() {
	ctx := context.Background()

	nc, err := nats.Connect(env("NATS_URL", nats.DefaultURL), nats.MaxReconnects(-1))
	if err != nil {
		fatal("nats connect", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		fatal("jetstream", err)
	}
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "routes"})
	if err != nil {
		fatal("routes bucket", err)
	}
	watcher, err := kv.WatchAll(ctx)
	if err != nil {
		fatal("watch routes", err)
	}

	t := &routeTable{routes: map[string]*httputil.ReverseProxy{}}
	go t.follow(watcher)

	suffix := "." + env("APPS_DOMAIN", "localhost")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		app, ok := strings.CutSuffix(host, suffix)
		if !ok {
			http.Error(w, fmt.Sprintf("neocloud edge: apps are served at <app>%s; the dashboard is at http://localhost:8080", suffix), http.StatusNotFound)
			return
		}
		proxy := t.get(app)
		if proxy == nil {
			http.Error(w, fmt.Sprintf("neocloud edge: no live app named %q", app), http.StatusNotFound)
			return
		}
		proxy.ServeHTTP(w, r)
	})

	addr := env("EDGE_ADDR", ":80")
	slog.Info("edge listening", "addr", addr, "apps", "*"+suffix)
	if err := http.ListenAndServe(addr, handler); err != nil {
		fatal("serve", err)
	}
}

func (t *routeTable) follow(w jetstream.KeyWatcher) {
	for e := range w.Updates() {
		if e == nil { // end of the initial snapshot
			t.mu.RLock()
			slog.Info("routes loaded", "count", len(t.routes))
			t.mu.RUnlock()
			continue
		}
		t.mu.Lock()
		if e.Operation() == jetstream.KeyValuePut {
			t.routes[e.Key()] = newProxy(string(e.Value()))
			slog.Info("route set", "app", e.Key(), "target", string(e.Value()))
		} else {
			delete(t.routes, e.Key())
			slog.Info("route removed", "app", e.Key())
		}
		t.mu.Unlock()
	}
}

func (t *routeTable) get(app string) *httputil.ReverseProxy {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.routes[app]
}

func newProxy(target string) *httputil.ReverseProxy {
	u := &url.URL{Scheme: "http", Host: target}
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u)
			r.Out.Host = r.In.Host
			r.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("upstream error", "host", r.Host, "err", err)
			http.Error(w, "neocloud edge: the app isn't responding", http.StatusBadGateway)
		},
	}
}

func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	os.Exit(1)
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
