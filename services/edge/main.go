// The edge router's entry point and request path: the route table it follows
// from NATS, proxying to replicas with failover, and the access log. Waking
// sleeping apps is in wake.go, timeouts in limits.go, caps on connections and
// requests in caps.go (who a client is in clients.go), HTTPS certificates in
// tls.go, the SOCKS dialer for remote nodes in socks.go.

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"tarmac/shared/clientaddr"
)

// route is a routes-bucket value (see services/api/routes.go).
type route struct {
	Service    string   `json:"service"`
	Deployment string   `json:"deployment"`
	Targets    []string `json:"targets"`
	Sleeping   bool     `json:"sleeping,omitempty"` // stopped while idle: wake it first
}

// liveRoute is a route in the table, with a reverse proxy per replica target
// and a round-robin counter.
type liveRoute struct {
	route
	proxies []*httputil.ReverseProxy
	next    atomic.Uint32
}

// pick round-robins across the deployment's replicas. It returns the order to try them
// in: the next one first, then the others, for retrying a replica that doesn't answer.
func (r *liveRoute) pick() []int {
	n := len(r.proxies)
	first := int(r.next.Add(1)) % n
	order := make([]int, n)
	for i := range order {
		order[i] = (first + i) % n
	}
	return order
}

// routeTable is the edge's live routes, safe for concurrent use.
type routeTable struct {
	mu     sync.RWMutex
	routes map[string]*liveRoute // hostname or generated domain label → route
	suffix string                // "." + APPS_DOMAIN
}

// get finds a host's route: a generated domain by its label (web-shop for
// web-shop.localhost), else a custom domain by its full name. The label comes first so
// a custom domain can never take over an app's generated domain.
func (t *routeTable) get(host string) *liveRoute {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if label, ok := strings.CutSuffix(host, t.suffix); ok && !strings.Contains(label, ".") {
		if r, ok := t.routes[label]; ok {
			return r
		}
	}
	return t.routes[host]
}

// follow applies the routes bucket's updates to the table as they arrive; it
// blocks until the watcher stops.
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
				slog.Info("route set", "host", e.Key(), "deployment", r.Deployment, "replicas", len(r.Targets), "sleeping", r.Sleeping)
			}
		} else {
			delete(t.routes, e.Key())
			slog.Info("route removed", "host", e.Key())
		}
		t.mu.Unlock()
	}
}

// parseRoute turns a routes-bucket value into a live route with its proxies. It
// returns nil for an awake route with no targets, which has nothing to serve.
func parseRoute(value []byte) *liveRoute {
	var r route
	if err := json.Unmarshal(value, &r); err != nil {
		r = route{Targets: []string{string(value)}} // pre-replica routes were a bare host:port
	}
	if len(r.Targets) == 0 && !r.Sleeping {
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
	t.ResponseHeaderTimeout = osLimits().ResponseHeader // an app that never answers frees its connection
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

// newProxy is a reverse proxy to one replica at target (host:port). On an error
// it hands a retryable request to the next replica, if serve gave it one, and
// otherwise answers 502.
func newProxy(target string) *httputil.ReverseProxy {
	u := &url.URL{Scheme: "http", Host: target}
	return &httputil.ReverseProxy{
		Transport: upstreams,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u)
			r.Out.Host = r.In.Host
			setForwarded(r)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("upstream error", "host", r.Host, "target", target, "err", err)
			// Another replica can take a request nothing was sent for yet: one that
			// couldn't connect (a replica being drained or restarted), or one without a body.
			if next, ok := r.Context().Value(retryKey{}).(func() bool); ok && retryable(r, err) && next() {
				return
			}
			http.Error(w, "This app isn't responding right now. Try again in a moment.", http.StatusBadGateway)
		},
	}
}

// retryKey is the request context key under which serve puts the func that
// tries the next replica.
type retryKey struct{}

// retryable reports whether a request that failed with err can safely go to
// another replica: nothing reached the app, or it's a GET, HEAD or OPTIONS
// without a body.
func retryable(r *http.Request, err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true // nothing reached the app
	}
	return (r.Body == nil || r.Body == http.NoBody) && (r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions)
}

// serve proxies to a route's replicas, trying the next if one doesn't answer. It returns
// the target that served.
func serve(rt *liveRoute, w http.ResponseWriter, r *http.Request) string {
	order := rt.pick()
	i := 0
	served := rt.Targets[order[0]]
	var next func() bool
	next = func() bool {
		i++
		if i >= len(order) {
			return false
		}
		served = rt.Targets[order[i]]
		rt.proxies[order[i]].ServeHTTP(w, r)
		return true
	}
	r = r.WithContext(context.WithValue(r.Context(), retryKey{}, next))
	rt.proxies[order[0]].ServeHTTP(w, r)
	return served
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

// WriteHeader records the first status code written and passes it on.
func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

// Write passes b on and counts the bytes written; a body without a status
// written first is a 200.
func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

// Unwrap returns the wrapped ResponseWriter.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// main connects to NATS, follows the routes bucket, and serves HTTPS (EDGE_TLS_ADDR)
// and HTTP (EDGE_ADDR) until either listener fails, which exits 1.
func main() {
	nc, watcher := watchRoutes(context.Background())
	defer nc.Close()

	domain := env("APPS_DOMAIN", "localhost")
	t := &routeTable{routes: map[string]*liveRoute{}, suffix: "." + domain}
	go t.follow(watcher)
	wk := newWaker(nc, envInt(os.Getenv, "EDGE_WAKE_WAITERS", 500))
	lim := osLimits()
	logLimits(lim)
	if clientaddr.Err != nil {
		slog.Warn("counting clients by the default prefixes", "err", clientaddr.Err)
	}
	conns := newConnCaps(lim.MaxConns, lim.MaxConnsPerIP) // one count for both listeners
	conns.grace = lim.NewConnGrace
	reqs := newRequestCaps(lim.MaxRequests, lim.MaxRequestsPerIP, lim.MaxRequestsApp, lim.MaxRequestsAppIP)
	tlsAddr, addr := env("EDGE_TLS_ADDR", ":443"), env("EDGE_ADDR", ":80")
	dash := newDashboard(os.Getenv, addr, tlsAddr)
	handler := reqs.limit(withDashboard(dash, newHandler(t, wk, nc, domain, reqs)))
	if hosts := slices.Sorted(maps.Keys(dash.hosts)); len(hosts) > 0 && os.Getenv("EDGE_SECRET") == "" {
		slog.Error("EDGE_SECRET is unset (scripts/env-keys.sh generates it): not serving the dashboard", "hosts", hosts)
	} else if len(hosts) > 0 && dash.secret != "" {
		slog.Info("dashboard through the edge (https)", "hosts", hosts)
	}

	if a := newAnnouncer(t, dash.hosts); a != nil { // .local names, for the local network
		go a.run(context.Background())
	}

	certs, err := newCertIssuer(env("EDGE_CA_DIR", "var/edge-ca"), func(host string) bool { return dash.owns(host) || t.get(host) != nil })
	if err != nil {
		fatal("local CA", err)
	}
	go serveHTTPS(lim, conns, tlsAddr, handler, certs)

	ln, err := conns.listen(addr)
	if err != nil {
		fatal("listen", err)
	}
	slog.Info("edge listening", "addr", addr, "apps", "*."+domain)
	if err := lim.newServer(addr, handler, conns).Serve(ln); err != nil {
		fatal("serve", err)
	}
}

// logLimits logs the caps in use, and warns when they leave too few file descriptors.
func logLimits(lim limits) {
	slog.Info("edge limits", "fd_limit", lim.FDLimit, "max_conns", lim.MaxConns, "max_conns_per_ip", lim.MaxConnsPerIP,
		"max_requests", lim.MaxRequests, "max_requests_per_ip", lim.MaxRequestsPerIP, "max_requests_per_app", lim.MaxRequestsApp,
		"max_requests_per_app_per_ip", lim.MaxRequestsAppIP, "new_conn_grace", lim.NewConnGrace, "trusted_proxies", len(trustedProxies))
	if lim.tight() {
		slog.Warn("EDGE_MAX_CONNS and EDGE_MAX_REQUESTS add up to most of the fd limit; the edge may run out of files", "fd_limit", lim.FDLimit)
	}
}

// watchRoutes connects to NATS (NATS_URL), reconnecting forever, and watches
// the routes bucket, creating it if it's new. It exits the process if any step fails.
func watchRoutes(ctx context.Context) (*nats.Conn, jetstream.KeyWatcher) {
	natsURL := env("NATS_URL", nats.DefaultURL)
	if err := checkNATSCredentials(natsURL, os.Getenv); err != nil {
		fatal("nats credentials", err)
	}
	nc, err := nats.Connect(natsURL, nats.MaxReconnects(-1))
	if err != nil {
		fatal("nats connect", err)
	}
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
	return nc, watcher
}

// checkNATSCredentials is nil when the NATS URL list carries credentials, the same ones
// the API connects with, or the operator allowed otherwise for development
// (PLATFORM_ALLOW_INSECURE=true, with a warning); else it's why the edge won't start.
func checkNATSCredentials(urls string, getenv func(string) string) error {
	if natsCredentialed(urls) {
		return nil
	}
	if strings.EqualFold(getenv("PLATFORM_ALLOW_INSECURE"), "true") {
		slog.Warn("PLATFORM_ALLOW_INSECURE is set: connecting to NATS without credentials")
		return nil
	}
	return errors.New("NATS_URL has no credentials (scripts/env-keys.sh generates them); PLATFORM_ALLOW_INSECURE=true runs without, for development only")
}

// natsCredentialed reports whether every server in a NATS URL list carries credentials:
// a user and password, or a token as the user.
func natsCredentialed(urls string) bool {
	for _, raw := range strings.Split(urls, ",") {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.User == nil {
			return false
		}
		secret, ok := u.User.Password()
		if !ok {
			secret = u.User.Username() // a token
		}
		if secret == "" {
			return false
		}
	}
	return true
}

// newHandler serves each request from the route for its host: 404 when there's
// none, 503 when its app is asleep and can't be woken, otherwise proxied to a
// replica, with an access log line published to nc. An app with as many requests
// waiting on it as reqs allows gets 503s until some are answered (429s for one client
// over its share of the app).
func newHandler(t *routeTable, wk *waker, nc *nats.Conn, domain string, reqs *requestCaps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		rt := t.get(host)
		if rt == nil {
			http.Error(w, fmt.Sprintf("There's no app at %s.", host), http.StatusNotFound)
			return
		}
		w, done, over, ok := reqs.app(rt.Service, clientIP(r), w)
		if !ok {
			w.Header().Set("Retry-After", "5")
			if shared(over) {
				http.Error(w, "This app is busy right now. Try again in a moment.", http.StatusServiceUnavailable)
			} else {
				http.Error(w, "Too many requests at once to this app from your network. Try again in a moment.", http.StatusTooManyRequests)
			}
			return
		}
		defer done()
		start := time.Now()
		if rt.Sleeping {
			woken, err := wk.wake(r.Context(), rt)
			if err != nil {
				if !errors.Is(err, errWakeBusy) && r.Context().Err() == nil { // a flood or a client leaving isn't worth a line each
					slog.Warn("waking an app", "host", host, "problem", err)
				}
				// The problem is for operators (it's logged above), not the app's visitors.
				http.Error(w, "This app is asleep and couldn't be started. Try again in a moment.", http.StatusServiceUnavailable)
				return
			}
			slog.Info("woke an app", "host", host, "in", time.Since(start).Round(time.Millisecond))
			rt = woken
		}
		rec := &recorder{ResponseWriter: w}
		target := serve(rt, rec, r)
		client := ""
		if ip := clientIP(r); ip != nil {
			client = ip.String()
		}
		line, _ := json.Marshal(accessLog{
			TS: start.UTC(), Service: rt.Service, Deployment: rt.Deployment, Host: host, Method: r.Method,
			Path: r.URL.Path, Status: rec.status, DurationMS: float64(time.Since(start).Microseconds()) / 1000,
			Bytes: rec.bytes, ClientIP: client, Upstream: target, TLS: r.TLS != nil,
		})
		nc.Publish("edge.access", line) // best effort: a NATS outage never blocks traffic
	}
}

// serveHTTPS serves handler over TLS on addr, within lim and conns, with certificates
// from certs. It blocks, and exits the process if the listener fails.
func serveHTTPS(lim limits, conns *connCaps, addr string, handler http.Handler, certs *certIssuer) {
	srv := lim.newServer(addr, handler, conns)
	srv.TLSConfig = &tls.Config{GetCertificate: certs.get, MinVersion: tls.VersionTLS12}
	ln, err := conns.listen(addr)
	if err != nil {
		fatal("listen https", err)
	}
	slog.Info("edge listening (https)", "addr", addr, "ca", certs.caFile)
	if err := srv.ServeTLS(ln, "", ""); err != nil {
		fatal("serve https", err)
	}
}

// fatal logs msg with err and exits 1.
func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	os.Exit(1)
}

// env is the environment variable key, or fallback when it's unset or empty.
func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
