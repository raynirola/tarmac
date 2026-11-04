// Command edge is the neocloud edge router. It serves apps over HTTP and HTTPS by
// hostname, following the routes the API publishes to the NATS "routes" bucket, and
// load-balances across each deployment's replicas. It publishes an access log line per
// request to the NATS subject "edge.access". It keeps serving its last-known routes if
// the API or NATS goes away.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// route is a routes-bucket value (see services/api/routes.go).
type route struct {
	Service    string   `json:"service"`
	Deployment string   `json:"deployment"`
	Targets    []string `json:"targets"`
}

type liveRoute struct {
	route
	proxies []*httputil.ReverseProxy
	next    atomic.Uint32
}

// pick round-robins across the deployment's replicas.
func (r *liveRoute) pick() (*httputil.ReverseProxy, string) {
	i := int(r.next.Add(1)) % len(r.proxies)
	return r.proxies[i], r.Targets[i]
}

type routeTable struct {
	mu     sync.RWMutex
	routes map[string]*liveRoute // hostname or generated domain label → route
	suffix string                // "." + APPS_DOMAIN
}

// get finds a host's route: a custom domain by its full name, else a generated domain by
// its label (web-shop for web-shop.localhost).
func (t *routeTable) get(host string) *liveRoute {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if r, ok := t.routes[host]; ok {
		return r
	}
	if label, ok := strings.CutSuffix(host, t.suffix); ok && !strings.Contains(label, ".") {
		return t.routes[label]
	}
	return nil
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
			if r := parseRoute(e.Value()); r != nil {
				t.routes[e.Key()] = r
				slog.Info("route set", "host", e.Key(), "deployment", r.Deployment, "replicas", len(r.Targets))
			}
		} else {
			delete(t.routes, e.Key())
			slog.Info("route removed", "host", e.Key())
		}
		t.mu.Unlock()
	}
}

func parseRoute(value []byte) *liveRoute {
	var r route
	if err := json.Unmarshal(value, &r); err != nil {
		r = route{Targets: []string{string(value)}} // pre-replica routes were a bare host:port
	}
	if len(r.Targets) == 0 {
		return nil
	}
	lr := &liveRoute{route: r}
	for _, target := range r.Targets {
		lr.proxies = append(lr.proxies, newProxy(target))
	}
	return lr
}

// upstreams dials apps: directly, or through the SOCKS proxy (EDGE_SOCKS) for those on
// remote nodes (addresses in EDGE_SOCKS_NETS, e.g. 192.168.64.0/24).
var upstreams = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	proxy := os.Getenv("EDGE_SOCKS")
	var nets []*net.IPNet
	for _, cidr := range strings.Split(os.Getenv("EDGE_SOCKS_NETS"), ",") {
		if _, n, err := net.ParseCIDR(strings.TrimSpace(cidr)); err == nil {
			nets = append(nets, n)
		}
	}
	var d net.Dialer
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if host, _, err := net.SplitHostPort(addr); err == nil && proxy != "" {
			if ip := net.ParseIP(host); ip != nil {
				for _, n := range nets {
					if n.Contains(ip) {
						return socksDial(ctx, proxy, addr)
					}
				}
			}
		}
		return d.DialContext(ctx, network, addr)
	}
	return t
}()

func newProxy(target string) *httputil.ReverseProxy {
	u := &url.URL{Scheme: "http", Host: target}
	return &httputil.ReverseProxy{
		Transport: upstreams,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u)
			r.Out.Host = r.In.Host
			r.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("upstream error", "host", r.Host, "target", target, "err", err)
			http.Error(w, "neocloud edge: the app isn't responding", http.StatusBadGateway)
		},
	}
}

// accessLog is one request, published to "edge.access" for the API to store.
type accessLog struct {
	TS         time.Time `json:"ts"`
	Service    string    `json:"service"`
	Deployment string    `json:"deployment"`
	Host       string    `json:"host"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Status     int       `json:"status"`
	DurationMS float64   `json:"duration_ms"`
	Bytes      int64     `json:"bytes"`
	ClientIP   string    `json:"client_ip"`
	Upstream   string    `json:"upstream"`
	TLS        bool      `json:"tls"`
}

// recorder captures the status and size of a response. Unwrap lets the proxy flush
// streams and hijack connections for websockets.
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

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

	domain := env("APPS_DOMAIN", "localhost")
	t := &routeTable{routes: map[string]*liveRoute{}, suffix: "." + domain}
	go t.follow(watcher)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		rt := t.get(host)
		if rt == nil {
			http.Error(w, fmt.Sprintf("neocloud edge: no live app at %s (apps are served at <app>.%s and their custom domains; the dashboard is at http://localhost:8080)", host, domain), http.StatusNotFound)
			return
		}
		proxy, target := rt.pick()
		rec := &recorder{ResponseWriter: w}
		start := time.Now()
		proxy.ServeHTTP(rec, r)
		client, _, _ := net.SplitHostPort(r.RemoteAddr)
		line, _ := json.Marshal(accessLog{
			TS: start.UTC(), Service: rt.Service, Deployment: rt.Deployment, Host: host, Method: r.Method,
			Path: r.URL.Path, Status: rec.status, DurationMS: float64(time.Since(start).Microseconds()) / 1000,
			Bytes: rec.bytes, ClientIP: client, Upstream: target, TLS: r.TLS != nil,
		})
		nc.Publish("edge.access", line) // best effort: a NATS outage never blocks traffic
	})

	certs, err := newCertIssuer(env("EDGE_CA_DIR", "var/edge-ca"), func(host string) bool { return t.get(host) != nil })
	if err != nil {
		fatal("local CA", err)
	}
	tlsAddr := env("EDGE_TLS_ADDR", ":443")
	go func() {
		srv := &http.Server{Addr: tlsAddr, Handler: handler, TLSConfig: &tls.Config{GetCertificate: certs.get, MinVersion: tls.VersionTLS12}}
		slog.Info("edge listening (https)", "addr", tlsAddr, "ca", certs.caFile)
		if err := srv.ListenAndServeTLS("", ""); err != nil {
			fatal("serve https", err)
		}
	}()

	addr := env("EDGE_ADDR", ":80")
	slog.Info("edge listening", "addr", addr, "apps", "*."+domain)
	if err := http.ListenAndServe(addr, handler); err != nil {
		fatal("serve", err)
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
