// Tests of caps.go and clients.go: connections over a cap are closed at once (also when
// the edge is full), idle ones make way, loopback can't take everything, clients are
// grouped by network, a trusted proxy's clients are told apart, and requests in flight
// are capped per client, also over HTTP/2.

package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeListener hands out the connections queued on it.
type fakeListener struct{ conns chan net.Conn }

func (l fakeListener) Accept() (net.Conn, error) {
	c, ok := <-l.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l fakeListener) Close() error   { return nil }
func (l fakeListener) Addr() net.Addr { return &net.TCPAddr{} }

// fakeConn is a connection from addr that records being closed.
type fakeConn struct {
	net.Conn
	addr   net.Addr
	closed atomic.Bool
}

func (c *fakeConn) RemoteAddr() net.Addr { return c.addr }
func (c *fakeConn) Close() error         { c.closed.Store(true); return nil }

// from is a fake connection from ip.
func from(ip string) *fakeConn { return &fakeConn{addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 1}} }

// acceptAll accepts n connections from ln, failing the test on an error.
func acceptAll(t *testing.T, ln net.Listener, n int) []net.Conn {
	t.Helper()
	var got []net.Conn
	for range n {
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, c)
	}
	return got
}

// TestConnCapsPerClient checks that a client over its cap is closed at once, other
// clients still get through, closing one frees its place, and loopback has a cap of
// its own rather than none.
func TestConnCapsPerClient(t *testing.T) {
	conns := make(chan net.Conn, 20)
	caps := newConnCaps(10, 2)
	ln := caps.wrap(fakeListener{conns})
	a1, a2, a3, b := from("203.0.113.5"), from("203.0.113.5"), from("203.0.113.5"), from("198.51.100.1")
	for _, c := range []net.Conn{a1, a2, a3, b} {
		conns <- c
	}
	got := acceptAll(t, ln, 3)
	if !a3.closed.Load() {
		t.Error("a third connection from one client should be closed")
	}
	if got[2].(*limitedConn).Conn != b {
		t.Error("another client should still get through")
	}
	got[0].Close()
	got[0].Close() // closing twice frees one place
	conns <- from("203.0.113.5")
	acceptAll(t, ln, 1)
	var los []*fakeConn
	for range 6 {
		lo := from("127.0.0.1")
		los = append(los, lo)
		conns <- lo
	}
	conns <- from("192.0.2.9")
	acceptAll(t, ln, 6) // five from loopback (half of ten), then 192.0.2.9
	if los[4].closed.Load() || !los[5].closed.Load() {
		t.Error("loopback should get half the connections, and no more")
	}
}

// TestConnCapsGroupNetworks checks that one IPv6 /56 is one client, and that a client's
// neighbours share a cap.
func TestConnCapsGroupNetworks(t *testing.T) {
	if clientKey(net.ParseIP("2001:db8:0:1::1")) != clientKey(net.ParseIP("2001:db8:0:ff:ffff::9")) {
		t.Error("one IPv6 /56 should be one client")
	}
	if clientKey(net.ParseIP("2001:db8:0:100::1")) == clientKey(net.ParseIP("2001:db8:0:200::1")) {
		t.Error("different /56s are different clients")
	}
	conns := make(chan net.Conn, 20)
	ln := newConnCaps(100, 1).wrap(fakeListener{conns}) // four a network
	var cs []*fakeConn
	for i := range 5 {
		c := from(net.IPv4(198, 51, 100, byte(i+1)).String())
		cs = append(cs, c)
		conns <- c
	}
	conns <- from("198.51.101.1")
	acceptAll(t, ln, 5)
	if !cs[4].closed.Load() {
		t.Error("a fifth client from one /24 should be closed")
	}
}

// TestConnCapsFull checks that with every place taken, more connections are closed at
// once rather than waiting (so a client's own cap still applies), and that an idle one
// makes way for a newcomer.
func TestConnCapsFull(t *testing.T) {
	conns := make(chan net.Conn, 20)
	caps := newConnCaps(4, 2)
	ln := caps.wrap(fakeListener{conns})
	for i := range 4 {
		conns <- from(net.IPv4(byte(10+i), 0, 0, 1).String())
	}
	held := acceptAll(t, ln, 4)
	late := from("198.51.100.1")
	conns <- late
	conns <- from("198.51.100.2")
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	waitFor(t, late.closed.Load) // closed at once, not left waiting
	select {
	case <-accepted:
		t.Fatal("accepted past the cap with nothing idle")
	case <-time.After(50 * time.Millisecond):
	}
	caps.connState(held[1], http.StateIdle)
	conns <- from("198.51.100.3")
	select {
	case c := <-accepted:
		if c == nil {
			t.Fatal("no connection")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an idle connection should make way")
	}
	if !held[1].(*limitedConn).Conn.(*fakeConn).closed.Load() || held[0].(*limitedConn).Conn.(*fakeConn).closed.Load() {
		t.Error("the idle connection, and only it, should be closed")
	}
	caps.mu.Lock()
	defer caps.mu.Unlock()
	if caps.open["*"] != 4 {
		t.Errorf("open connections: %v", caps.open)
	}
}

// TestManyClientsAtCap checks that many clients filling the edge together leave it
// working: freeing places lets others in, while a client at its own cap is still
// refused.
func TestManyClientsAtCap(t *testing.T) {
	conns := make(chan net.Conn, 300)
	caps := newConnCaps(64, 4)
	ln := caps.wrap(fakeListener{conns})
	for i := range 16 {
		for range 4 {
			conns <- from(net.IPv4(10, byte(i), 0, 1).String())
		}
	}
	held := acceptAll(t, ln, 64)
	over := from("10.0.0.1")
	conns <- over
	for _, c := range held[4:8] { // another client's
		c.Close()
	}
	conns <- from("192.0.2.1")
	acceptAll(t, ln, 1)
	if !over.closed.Load() {
		t.Error("a client at its cap should still be refused")
	}
}

// TestForwardedClient checks that X-Forwarded-For is believed only from a trusted
// proxy, which client it names, and what's passed on.
func TestForwardedClient(t *testing.T) {
	p := parseProxies("127.0.0.1, 10.1.0.0/16, nonsense")
	if len(p) != 2 || !p.trusts(net.ParseIP("10.1.2.3")) || p.trusts(net.ParseIP("10.2.0.1")) {
		t.Fatalf("proxies: %v", p)
	}
	req := func(peer, xff string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = peer + ":1234"
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	if _, ok := p.forwardedClient(req("198.51.100.1", "203.0.113.9")); ok {
		t.Error("only a trusted proxy's header is believed")
	}
	ip, ok := p.forwardedClient(req("127.0.0.1", "1.2.3.4, 203.0.113.9, 10.1.0.5"))
	if !ok || !ip.Equal(net.ParseIP("203.0.113.9")) {
		t.Errorf("the last address that isn't a proxy: %v %v", ip, ok)
	}
	if _, ok := p.forwardedClient(req("127.0.0.1", "203.0.113.9, junk")); ok {
		t.Error("a header that isn't addresses isn't guessed past")
	}
	if _, ok := p.forwardedClient(req("127.0.0.1", "")); ok {
		t.Error("no header, no client")
	}

	defer func(old proxies) { trustedProxies = old }(trustedProxies)
	trustedProxies = p
	in := req("127.0.0.1", "203.0.113.9")
	out := in.Clone(in.Context())
	out.Header.Del("X-Forwarded-For")
	setForwarded(&httputil.ProxyRequest{In: in, Out: out})
	if got := out.Header.Get("X-Forwarded-For"); got != "203.0.113.9" {
		t.Errorf("X-Forwarded-For should end with the client, not the proxy: %q", got)
	}
	trustedProxies = nil
	out.Header.Del("X-Forwarded-For")
	setForwarded(&httputil.ProxyRequest{In: in, Out: out})
	if got := out.Header.Get("X-Forwarded-For"); got != "127.0.0.1" {
		t.Errorf("an untrusted peer is passed on as the client, its header dropped: %q", got)
	}
}

// TestRequestCapsHTTP2 checks that requests in flight are capped per client even when
// they all come as streams on one HTTP/2 connection, through a trusted proxy that
// names each client, and that another client still gets through.
func TestRequestCapsHTTP2(t *testing.T) {
	defer func(old proxies) { trustedProxies = old }(trustedProxies)
	trustedProxies = parseProxies("127.0.0.1")
	release := make(chan struct{})
	var running atomic.Int32
	reqs := newRequestCaps(100, 3, 100, 100)
	lim := limits{MaxStreams: 50, Stall: time.Minute}
	srv := httptest.NewUnstartedServer(nil)
	srv.Config = lim.newServer("", reqs.limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("not HTTP/2: %s", r.Proto)
		}
		running.Add(1)
		<-release
	})), nil)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	client := srv.Client()
	get := func(xff string) int {
		r, _ := http.NewRequest("GET", srv.URL, nil)
		r.Header.Set("X-Forwarded-For", xff)
		resp, err := client.Do(r)
		if err != nil {
			t.Error(err)
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	var wg sync.WaitGroup
	codes := make(chan int, 11)
	for range 10 {
		wg.Go(func() { codes <- get("203.0.113.9") })
	}
	waitFor(t, func() bool { return running.Load() == 3 && len(codes) == 7 })
	wg.Go(func() { codes <- get("198.51.100.1") })
	waitFor(t, func() bool { return running.Load() == 4 })
	close(release)
	wg.Wait()
	close(codes)
	count := map[int]int{}
	for c := range codes {
		count[c]++
	}
	if count[http.StatusOK] != 4 || count[http.StatusTooManyRequests] != 7 {
		t.Errorf("3 of one client's 10 and the other's 1 should run: %v", count)
	}
}

// TestAppCap checks that requests waiting on one app are capped in all and per client,
// others' aren't, and that a request stops counting against its app once the app
// answers.
func TestAppCap(t *testing.T) {
	reqs := newRequestCaps(100, 100, 2, 2)
	a := net.ParseIP("203.0.113.9")
	take := func(svc string, ip net.IP) (func(), bool) {
		_, done, _, ok := reqs.app(svc, ip, httptest.NewRecorder())
		return done, ok
	}
	d1, ok1 := take("svc_a", a)
	_, ok2 := take("svc_a", net.ParseIP("198.51.100.1"))
	_, ok3 := take("svc_a", net.ParseIP("192.0.2.1"))
	_, okB := take("svc_b", a)
	if !ok1 || !ok2 || ok3 || !okB {
		t.Fatalf("cap of 2 an app: %v %v %v %v", ok1, ok2, ok3, okB)
	}
	d1()
	d1()
	if _, ok := take("svc_a", a); !ok {
		t.Error("a finished request frees a place")
	}
	if _, ok := take("svc_a", a); ok {
		t.Error("finishing twice frees one place")
	}
	w, _, _, ok := (*requestCaps)(nil).app("x", a, httptest.NewRecorder())
	if !ok || w == nil {
		t.Error("without caps, everything is allowed")
	}
}

// TestAppCapPerClient checks that a few clients holding slow requests can't fill an
// app: each gets a small share of it (and is told it's its own fault, 429), while
// others still get through.
func TestAppCapPerClient(t *testing.T) {
	reqs := newRequestCaps(1000, 100, 40, 3)
	for i := range 3 {
		if _, _, _, ok := reqs.app("svc", net.ParseIP("203.0.113.9"), httptest.NewRecorder()); !ok {
			t.Fatalf("request %d within the client's share refused", i+1)
		}
	}
	_, _, over, ok := reqs.app("svc", net.ParseIP("203.0.113.9"), httptest.NewRecorder())
	if ok || shared(over) {
		t.Errorf("a client over its share of an app should be refused for itself: %v %+v", ok, over)
	}
	if _, _, _, ok := reqs.app("svc", net.ParseIP("198.51.100.1"), httptest.NewRecorder()); !ok {
		t.Error("another client should still reach the app")
	}
}

// TestAppCapReleasedOnAnswer checks that a request stops counting against its app once
// the app starts answering (a long stream doesn't hold the app's place), while it still
// counts against the request caps until it ends.
func TestAppCapReleasedOnAnswer(t *testing.T) {
	reqs := newRequestCaps(100, 100, 1, 1)
	answered := make(chan struct{})
	finish := make(chan struct{})
	srv := httptest.NewServer(reqs.limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w, done, _, ok := reqs.app("svc", clientIP(r), w)
		if !ok {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		defer done()
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(answered)
		<-finish
	})))
	defer srv.Close()
	go func() {
		if resp, err := http.Get(srv.URL); err == nil {
			resp.Body.Close()
		}
	}()
	<-answered
	reqs.mu.Lock()
	app, all := reqs.open["app svc *"], reqs.open["*"]
	reqs.mu.Unlock()
	close(finish)
	if app != 0 || all != 1 {
		t.Errorf("an answered request: app count %d (want 0), request count %d (want 1)", app, all)
	}
}

// TestHijackedNotCounted checks that a connection taken over for a websocket stops
// counting as a request in flight (and against its app), while it still counts as a
// connection.
func TestHijackedNotCounted(t *testing.T) {
	reqs := newRequestCaps(100, 100, 100, 100)
	conns := newConnCaps(100, 100)
	hijacked := make(chan net.Conn, 1)
	srv := httptest.NewUnstartedServer(reqs.limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w, done, _, _ := reqs.app("svc", clientIP(r), w)
		defer done()
		rec := &recorder{ResponseWriter: w} // as the edge's handler wraps it
		c, brw, err := http.NewResponseController(rec).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		brw.Flush()
		hijacked <- c
	})))
	srv.Listener = conns.wrap(srv.Listener)
	srv.Config.ConnState = conns.connState
	srv.Start()
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	server := <-hijacked
	defer server.Close()
	reqs.mu.Lock()
	open := len(reqs.open)
	reqs.mu.Unlock()
	conns.mu.Lock()
	connCount := conns.open["*"]
	conns.mu.Unlock()
	if open != 0 || connCount != 1 {
		t.Errorf("a websocket: %d request counts (want none), %d connections (want 1)", open, connCount)
	}
}

// admitFrom offers caps a connection from ip, returning it and whether it was let in.
func admitFrom(caps *connCaps, ip string) (*limitedConn, bool) {
	lc := &limitedConn{Conn: from(ip), keys: caps.caps.keys(net.ParseIP(ip)), caps: caps}
	return lc, caps.admit(lc)
}

// closed reports whether a connection admitFrom made was closed.
func closed(lc *limitedConn) bool { return lc.Conn.(*fakeConn).closed.Load() }

// TestConnCapsOwnCapWhenFull checks that with the edge full and other clients' connections
// idle, a client at its own cap still can't get in by displacing them: it may only give
// up one of its own idle connections. Likewise for loopback's shared cap.
func TestConnCapsOwnCapWhenFull(t *testing.T) {
	caps := newConnCaps(8, 2) // two a client, four a network or loopback
	var mine, theirs []*limitedConn
	for range 2 {
		lc, _ := admitFrom(caps, "203.0.113.5")
		caps.connState(lc, http.StateActive) // holding requests
		mine = append(mine, lc)
	}
	for i := range 6 {
		lc, ok := admitFrom(caps, net.IPv4(byte(10+i), 0, 0, 1).String())
		if !ok {
			t.Fatal("refused under the caps")
		}
		caps.connState(lc, http.StateIdle)
		theirs = append(theirs, lc)
	}
	for range 5 {
		if _, ok := admitFrom(caps, "203.0.113.5"); ok {
			t.Fatal("a client at its cap got in by displacing others' idle connections")
		}
	}
	for _, lc := range theirs {
		if closed(lc) {
			t.Fatal("another client's idle connection was closed for a client at its cap")
		}
	}
	caps.connState(mine[0], http.StateIdle)
	if _, ok := admitFrom(caps, "203.0.113.5"); !ok || !closed(mine[0]) {
		t.Error("a client at its cap may swap its own idle connection for a new one")
	}
	if _, ok := admitFrom(caps, "198.51.100.1"); !ok || !closed(theirs[0]) {
		t.Error("a client under its caps should displace the longest idle connection while the edge is full")
	}

	lo := newConnCaps(8, 2) // loopback: four
	var los []*limitedConn
	for range 4 {
		lc, _ := admitFrom(lo, "127.0.0.1")
		lo.connState(lc, http.StateActive)
		los = append(los, lc)
	}
	var others []*limitedConn
	for i := range 4 {
		lc, _ := admitFrom(lo, net.IPv4(byte(10+i), 0, 0, 1).String())
		lo.connState(lc, http.StateIdle)
		others = append(others, lc)
	}
	if _, ok := admitFrom(lo, "127.0.0.1"); ok {
		t.Error("loopback at its cap got in by displacing others")
	}
	lo.connState(los[2], http.StateIdle)
	if _, ok := admitFrom(lo, "127.0.0.1"); !ok || !closed(los[2]) {
		t.Error("loopback at its cap may swap its own idle connection")
	}
	for _, lc := range others {
		if closed(lc) {
			t.Error("others' connections should be left alone for loopback")
		}
	}
}

// TestConnCapsStaleNewMakesWay checks that connections that never send a whole request
// (a TLS handshake or headers dribbled out to hold places) make way once they're past
// the grace period while the edge is full, and that connections serving requests never
// do.
func TestConnCapsStaleNewMakesWay(t *testing.T) {
	caps := newConnCaps(4, 1)
	caps.grace = 30 * time.Millisecond
	var held []*limitedConn
	for i := range 4 {
		lc, _ := admitFrom(caps, net.IPv4(byte(10+i), 0, 0, 1).String())
		held = append(held, lc)
	}
	caps.connState(held[0], http.StateActive)
	caps.connState(held[2], http.StateHijacked)
	if _, ok := admitFrom(caps, "198.51.100.1"); ok {
		t.Fatal("fresh connections shouldn't make way")
	}
	time.Sleep(50 * time.Millisecond)
	for _, ip := range []string{"198.51.100.1", "198.51.101.1"} {
		if _, ok := admitFrom(caps, ip); !ok {
			t.Fatal("a stale connection without a request should make way")
		}
	}
	if !closed(held[1]) || !closed(held[3]) || closed(held[0]) || closed(held[2]) {
		t.Error("only the connections that never sent a request should be closed")
	}
	if _, ok := admitFrom(caps, "192.0.2.1"); ok {
		t.Error("connections serving requests (or websockets) never make way")
	}
}

// TestDefaultSharesNeedManyClients checks that by default it takes many clients, in
// many networks, to fill the edge's connections or one app's requests.
func TestDefaultSharesNeedManyClients(t *testing.T) {
	for _, fds := range []int{0, 1024, 10240, 1 << 20} {
		l := limitsFromEnv(func(string) string { return "" }, fds)
		if l.MaxConnsPerIP > 64 || l.MaxRequestsPerIP > 64 || // at most 64, or 16 for small totals
			l.MaxConns/l.MaxConnsPerIP < 40 && l.MaxConnsPerIP > 16 || l.MaxRequests/l.MaxRequestsPerIP < 40 && l.MaxRequestsPerIP > 16 {
			t.Errorf("fds %d: %d connections a client of %d, %d requests of %d", fds, l.MaxConnsPerIP, l.MaxConns, l.MaxRequestsPerIP, l.MaxRequests)
		}
		if l.MaxRequestsApp/l.MaxRequestsAppIP < 16 && l.MaxRequestsAppIP > 4 {
			t.Errorf("fds %d: %d requests to an app a client of %d", fds, l.MaxRequestsAppIP, l.MaxRequestsApp)
		}
	}
}
