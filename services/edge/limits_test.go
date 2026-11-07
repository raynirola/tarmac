// Tests of limits.go and wake.go: the limits read from the environment and the fd
// limit, a stalled or trickled request body being cut off while a steady one and a long
// response after a body aren't, a client that stops reading being cut off, and one wake
// shared by an app's requests, capped.

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestLimitsFromEnv checks the defaults, that they follow the fd limit, and that
// variables override them.
func TestLimitsFromEnv(t *testing.T) {
	def := limitsFromEnv(func(string) string { return "" }, 0)
	if def.ReadHeader != 10*time.Second || def.Idle == 0 || def.Stall == 0 || def.BodyMinRate == 0 || def.MaxHeaderBytes != 64<<10 ||
		def.MaxConns != defaultTotal || def.MaxConnsPerIP != 64 || def.MaxRequestsAppIP != 32 || def.NewConnGrace != defaultNewConnGrace || def.MaxRequests != defaultTotal || def.MaxStreams == 0 || def.MaxRequestsApp == 0 {
		t.Errorf("defaults: %+v", def)
	}
	mac := limitsFromEnv(func(string) string { return "" }, 10240)
	if mac.MaxConns != 2560 || mac.MaxRequests != 2560 || mac.tight() {
		t.Errorf("with 10240 files, conns and requests take half: %+v", mac)
	}
	vars := map[string]string{"EDGE_READ_HEADER_TIMEOUT": "3s", "EDGE_MAX_CONNS_PER_IP": "9", "EDGE_IDLE_TIMEOUT": "nonsense",
		"EDGE_RESPONSE_HEADER_TIMEOUT": "0", "EDGE_MAX_STREAMS": "8", "EDGE_MAX_CONNS": "9000"}
	got := limitsFromEnv(func(k string) string { return vars[k] }, 10240)
	if got.ReadHeader != 3*time.Second || got.MaxConnsPerIP != 9 || got.Idle != def.Idle || got.ResponseHeader != 0 || !got.tight() {
		t.Errorf("overrides: %+v", got)
	}
	conns := newConnCaps(10, 2)
	srv := got.newServer(":0", http.NotFoundHandler(), conns)
	if srv.ReadHeaderTimeout != 3*time.Second || srv.ReadTimeout != 0 || srv.WriteTimeout != 0 || srv.MaxHeaderBytes != 64<<10 {
		t.Errorf("server: header %v read %v write %v max %d", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.MaxHeaderBytes)
	}
	if srv.HTTP2 == nil || srv.HTTP2.MaxConcurrentStreams != 8 || srv.ConnState == nil {
		t.Errorf("HTTP/2 streams and idle tracking should be set: %+v", srv.HTTP2)
	}
	if fdLimit() <= 0 {
		t.Error("the fd limit should be known here")
	}
}

// sendBody starts a POST to srv announcing length bytes of body, and returns its
// connection for the caller to write the body to.
func sendBody(t *testing.T, srv *httptest.Server, length int) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", length)
	return c
}

// bodyReader is a server that reads each request's body and reports how that ended.
func bodyReader(t *testing.T, l limits) (*httptest.Server, chan error) {
	readErr := make(chan error, 1)
	srv := httptest.NewServer(withStallLimits(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		readErr <- err
	})))
	t.Cleanup(srv.Close)
	return srv, readErr
}

// TestStalledBodyIsCutOff checks that a client that stops sending its body in the
// middle loses the request once the body deadline passes.
func TestStalledBodyIsCutOff(t *testing.T) {
	srv, readErr := bodyReader(t, limits{Stall: 50 * time.Millisecond})
	io.WriteString(sendBody(t, srv, 10), "a")
	select {
	case err := <-readErr:
		if err == nil {
			t.Error("a stalled body should fail to read")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled body was never cut off")
	}
}

// TestTrickledBodyIsCutOff checks that a body sent a byte at a time, each well within
// the stall deadline, is cut off once it falls below the minimum rate, while one sent
// steadily above it gets through.
func TestTrickledBodyIsCutOff(t *testing.T) {
	l := limits{Stall: 200 * time.Millisecond, BodyMinRate: 1000}
	srv, readErr := bodyReader(t, l)
	c := sendBody(t, srv, 1000)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				io.WriteString(c, "a")
			}
		}
	}()
	select {
	case err := <-readErr:
		if err == nil {
			t.Error("a trickled body should fail to read")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a trickled body was never cut off")
	}

	srv2, readErr2 := bodyReader(t, l)
	steady := sendBody(t, srv2, 2000)
	for range 20 { // 100 bytes every 20ms: 5000 a second
		io.WriteString(steady, strings.Repeat("b", 100))
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-readErr2:
		if err != nil {
			t.Errorf("a steady body should get through: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a steady body never finished")
	}
}

// TestLongResponseAfterBody checks that once a body is read, the deadline is gone: a
// response that takes longer than it isn't cancelled.
func TestLongResponseAfterBody(t *testing.T) {
	srv := httptest.NewServer(withStallLimits(limits{Stall: 30 * time.Millisecond, BodyMinRate: 1}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		time.Sleep(150 * time.Millisecond)
		if r.Context().Err() != nil {
			http.Error(w, "cancelled", http.StatusInternalServerError)
			return
		}
		io.WriteString(w, "ok")
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond) // a pause between writes longer than the stall
		io.WriteString(w, "ok")
	})))
	defer srv.Close()
	c := sendBody(t, srv, 2)
	io.WriteString(c, "hi")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || err != nil || string(body) != "okok" {
		t.Errorf("a response after the body should finish, got %d %q %v", resp.StatusCode, body, err)
	}
}

// TestStalledReaderIsCutOff checks that a response to a client that stops reading it
// fails once the write deadline passes, rather than holding its connection forever.
func TestStalledReaderIsCutOff(t *testing.T) {
	writeErr := make(chan error, 1)
	srv := httptest.NewServer(withStallLimits(limits{Stall: 100 * time.Millisecond}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := []byte(strings.Repeat("x", 64<<10))
		for range 4096 { // 256 MiB: far more than socket buffers hold
			if _, err := w.Write(chunk); err != nil {
				writeErr <- err
				return
			}
		}
		writeErr <- nil
	})))
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n") // and never read the answer
	select {
	case err := <-writeErr:
		if err == nil {
			t.Error("writing to a client that doesn't read should fail")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a client that stopped reading was never cut off")
	}
}

// TestWakeIsShared checks that requests for a waking app share one wake, and that one
// over the cap is refused at once.
func TestWakeIsShared(t *testing.T) {
	release := make(chan struct{})
	var asks atomic.Int32
	wk := &waker{maxWaiters: 3, calls: map[string]*wakeCall{}, ask: func(string) ([]byte, error) {
		asks.Add(1)
		<-release
		return []byte(`{"service":"s","deployment":"d","targets":["a:1"]}`), nil
	}}
	rt := &liveRoute{route: route{Service: "s", Sleeping: true}}
	var wg sync.WaitGroup
	results := make(chan error, 3)
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			woken, err := wk.wake(context.Background(), rt)
			if err == nil && woken == nil {
				err = errors.New("no route")
			}
			results <- err
		}()
	}
	waitFor(t, func() bool {
		wk.mu.Lock()
		defer wk.mu.Unlock()
		return wk.calls["s"] != nil && wk.calls["s"].waiters == 3
	})
	if _, err := wk.wake(context.Background(), rt); !errors.Is(err, errWakeBusy) {
		t.Errorf("a fourth waiter should be refused, got %v", err)
	}
	close(release)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Error(err)
		}
	}
	if asks.Load() != 1 {
		t.Errorf("the API should be asked once, was asked %d times", asks.Load())
	}
}

// waitFor polls cond until it holds, failing after a few seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("timed out")
}

// TestHTTP2PausesAreNotStalls checks that over HTTP/2, where a stream's deadline fires
// whether or not anything is waiting, a response that pauses longer than the stall
// limit between flushes (server-sent events, a long poll) still reaches the client
// whole, and a body the handler is slow to read isn't cut off.
func TestHTTP2PausesAreNotStalls(t *testing.T) {
	const stall = 50 * time.Millisecond
	srv := httptest.NewUnstartedServer(nil)
	srv.Config = limits{Stall: stall}.newServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("not HTTP/2: %s", r.Proto)
		}
		if r.Method == http.MethodPost {
			first := make([]byte, 5)
			if _, err := io.ReadFull(r.Body, first); err != nil {
				t.Errorf("first read: %v", err)
			}
			time.Sleep(4 * stall) // an app slow to read
			rest, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			io.WriteString(w, string(first)+string(rest))
			return
		}
		io.WriteString(w, "first ")
		w.(http.Flusher).Flush()
		time.Sleep(4 * stall) // a pause between events
		io.WriteString(w, "second")
		w.(http.Flusher).Flush()
	}), nil)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(body) != "first second" || resp.ProtoMajor != 2 {
		t.Errorf("a paused HTTP/2 response should arrive whole: %q %v", body, err)
	}

	resp, err = srv.Client().Post(srv.URL, "text/plain", strings.NewReader("hello world"))
	if err != nil {
		t.Fatal(err)
	}
	body, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "hello world" {
		t.Errorf("a body read slowly over HTTP/2 should arrive whole: %d %q %v", resp.StatusCode, body, err)
	}
}
