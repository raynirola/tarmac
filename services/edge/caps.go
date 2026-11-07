// Caps on what clients hold open at the edge: connections, shared by the HTTP and HTTPS
// listeners, and requests in flight (each may hold a connection to an app, and over
// HTTP/2 one connection carries many), in all, per client, per client network and per
// app (in all, and per client of the app). Who counts as a client is in clients.go.
//
// A connection over a cap is accepted and closed at once, rather than left waiting, so
// a client at its own cap can never hold up everyone else's. When a cap is full, a
// connection that isn't serving a request may make way: one idle between requests (a
// keep-alive connection costs its client nothing to open again), or one that has been
// open for a while (newConnGrace) without sending a whole first request, which is what
// a client holding places by dribbling a TLS handshake or headers looks like. Only a
// connection under every full cap the newcomer is under can make way for it, so a
// client at its own cap (or its network's, or the proxies') only ever displaces its
// own connections, never anyone else's.
//
// A request over a cap is answered at once (429 for one client, 503 for the edge or an
// app). A request stops counting once its connection is taken over (a websocket, which
// the connection caps still bound), and against its app's caps once the app has
// started answering: the app caps are about requests waiting on the app, so long
// streams and websockets don't use up an app's share.

package main

import (
	"bufio"
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// defaultNewConnGrace is how long a new connection has to send a whole first request
// before it may make way for others while the edge (or its client's share) is full.
const defaultNewConnGrace = 5 * time.Second

// connCaps counts the edge's open connections, across every listener it wraps.
type connCaps struct {
	caps  clientCaps
	grace time.Duration // a connection without a whole first request after this may make way

	mu    sync.Mutex
	open  counts
	spare map[*limitedConn]struct{} // not serving a request: new, or idle between requests
}

// newConnCaps caps connections at total in all and perClient from one client.
func newConnCaps(total, perClient int) *connCaps {
	return &connCaps{caps: newClientCaps(total, perClient), grace: defaultNewConnGrace, open: counts{}, spare: map[*limitedConn]struct{}{}}
}

// listen opens a TCP listener on addr under the caps.
func (c *connCaps) listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return c.wrap(ln), nil
}

// wrap puts ln's connections under the caps.
func (c *connCaps) wrap(ln net.Listener) net.Listener { return &cappedListener{Listener: ln, caps: c} }

// cappedListener is a listener whose connections count against caps.
type cappedListener struct {
	net.Listener
	caps *connCaps
}

// Accept returns the next connection that fits under the caps, closing any that don't.
func (l *cappedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		keys := l.caps.caps.keys(peerIP(c.RemoteAddr().String()))
		lc := &limitedConn{Conn: c, keys: keys, caps: l.caps}
		if l.caps.admit(lc) {
			return lc, nil
		}
		c.Close()
	}
}

// admit counts lc, unless it's over a cap and no spare connection under every cap it's
// over can make way.
func (c *connCaps) admit(lc *limitedConn) bool {
	now := time.Now()
	c.mu.Lock()
	var full []string
	for _, k := range lc.keys {
		if c.open[k.key] >= k.max {
			full = append(full, k.key)
		}
	}
	var evict *limitedConn
	if len(full) > 0 {
		if evict = c.makeWay(full, now); evict == nil {
			c.mu.Unlock()
			return false
		}
		delete(c.spare, evict)
	}
	c.open.add(lc.keys, 1)
	lc.state, lc.since = http.StateNew, now
	c.spare[lc] = struct{}{}
	c.mu.Unlock()
	if evict != nil {
		evict.Close() // frees its place; until then, there's one over
	}
	return true
}

// makeWay is the connection to close for a newcomer over the caps full: one under every
// one of them (so closing it frees a place under each, and a client at its own cap can
// only displace its own), idle or new for longer than the grace period, the one waiting
// longest. It's nil if there's none.
func (c *connCaps) makeWay(full []string, now time.Time) *limitedConn {
	var pick *limitedConn
	for lc := range c.spare {
		if !lc.spareAt(now, c.grace) || (pick != nil && !lc.since.Before(pick.since)) {
			continue
		}
		if lc.underAll(full) {
			pick = lc
		}
	}
	return pick
}

// release forgets a closed connection.
func (c *connCaps) release(lc *limitedConn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	lc.closed = true
	delete(c.spare, lc)
	c.open.add(lc.keys, -1)
}

// connState is the servers' ConnState hook: it notes which connections are serving
// requests, and since when the others have been idle (they may make way for new ones).
func (c *connCaps) connState(conn net.Conn, state http.ConnState) {
	if tc, ok := conn.(*tls.Conn); ok {
		conn = tc.NetConn()
	}
	lc, ok := conn.(*limitedConn)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if lc.closed || state == http.StateNew { // a new one is noted as admitted
		return
	}
	lc.state, lc.since = state, time.Now()
	if state == http.StateIdle {
		c.spare[lc] = struct{}{}
	} else {
		delete(c.spare, lc)
	}
}

// limitedConn is an accepted connection that frees its place once, when it's closed.
type limitedConn struct {
	net.Conn
	keys []capKey
	caps *connCaps
	once sync.Once

	// guarded by caps.mu
	closed bool
	state  http.ConnState // as last noted: new (from being admitted), idle, active or hijacked
	since  time.Time      // when it entered that state
}

// spareAt reports whether the connection may make way at now: it's idle between
// requests, or has been open longer than grace without a whole first request.
func (lc *limitedConn) spareAt(now time.Time, grace time.Duration) bool {
	return lc.state == http.StateIdle || lc.state == http.StateNew && now.Sub(lc.since) >= grace
}

// underAll reports whether the connection counts under every one of keys.
func (lc *limitedConn) underAll(keys []string) bool {
	for _, key := range keys {
		found := false
		for _, k := range lc.keys {
			if k.key == key {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Close closes the connection and frees its place.
func (lc *limitedConn) Close() error {
	err := lc.Conn.Close()
	lc.once.Do(func() { lc.caps.release(lc) })
	return err
}

// requestCaps counts requests in flight: in all and per client, and per app in all and
// per client of the app.
type requestCaps struct {
	caps clientCaps // in all, per client, network and the proxies
	apps clientCaps // the same within each app

	mu   sync.Mutex
	open counts
}

// newRequestCaps caps requests in flight at total in all, perClient from one client,
// perApp to one app and perAppClient to one app from one client.
func newRequestCaps(total, perClient, perApp, perAppClient int) *requestCaps {
	perApp = min(perApp, total)
	return &requestCaps{caps: newClientCaps(total, perClient), apps: newClientCaps(perApp, min(perAppClient, perApp)), open: counts{}}
}

// take counts one more request under keys, returning the func that counts it done, or
// the cap it's over.
func (c *requestCaps) take(keys []capKey) (done func(), over capKey, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k, full := c.open.full(keys); full {
		return nil, k, false
	}
	c.open.add(keys, 1)
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.open.add(keys, -1)
		})
	}, capKey{}, true
}

// shared reports whether a cap is one everyone shares (in all, an app's in all, or the
// proxies'), so going over it is the service being busy rather than one client asking
// too much.
func shared(k capKey) bool {
	return k.key == "*" || k.key == "proxies" || strings.HasSuffix(k.key, " *") || strings.HasSuffix(k.key, " proxies")
}

// limit wraps h so each request counts against the caps for its client while it runs,
// or until its connection is taken over for a websocket.
func (c *requestCaps) limit(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		done, over, ok := c.take(c.caps.keys(clientIP(r)))
		if !ok {
			w.Header().Set("Retry-After", "5")
			if shared(over) {
				http.Error(w, "This service is busy right now. Try again in a moment.", http.StatusServiceUnavailable)
			} else {
				http.Error(w, "Too many requests at once from your network. Try again in a moment.", http.StatusTooManyRequests)
			}
			return
		}
		defer done()
		h.ServeHTTP(&releaser{ResponseWriter: w, done: done}, r)
	})
}

// app counts one more request to the app service from the client at ip, returning the
// func that counts it done, or the cap it's over. The request then counts until done,
// or until the app starts answering it or it's taken over for a websocket, if w (from
// the returned writer, which the request should be answered through) sees that first.
func (c *requestCaps) app(service string, ip net.IP, w http.ResponseWriter) (http.ResponseWriter, func(), capKey, bool) {
	if c == nil {
		return w, func() {}, capKey{}, true
	}
	keys := c.apps.keys(ip)
	for i := range keys {
		keys[i].key = "app " + service + " " + keys[i].key
	}
	done, over, ok := c.take(keys)
	if !ok {
		return w, nil, over, false
	}
	return &releaser{ResponseWriter: w, done: done, onHeaders: true}, done, capKey{}, true
}

// releaser is a response that stops counting its request against a cap (done) once its
// connection is taken over, and with onHeaders once its headers are written.
type releaser struct {
	http.ResponseWriter
	done      func()
	onHeaders bool
}

// WriteHeader writes the headers, done with the request once they're final.
func (w *releaser) WriteHeader(code int) {
	if w.onHeaders && (code >= 200 || code == http.StatusSwitchingProtocols) {
		w.done()
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write writes the body, the headers being final by then.
func (w *releaser) Write(p []byte) (int, error) {
	if w.onHeaders {
		w.done()
	}
	return w.ResponseWriter.Write(p)
}

// Hijack takes the connection over, done with the request.
func (w *releaser) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.done()
	}
	return conn, brw, err
}

// FlushError flushes what's written, the headers being final by then.
func (w *releaser) FlushError() error {
	if w.onHeaders {
		w.done()
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Flush is FlushError for handlers that want an http.Flusher.
func (w *releaser) Flush() { w.FlushError() }

// Unwrap returns the wrapped ResponseWriter, for deadlines.
func (w *releaser) Unwrap() http.ResponseWriter { return w.ResponseWriter }
