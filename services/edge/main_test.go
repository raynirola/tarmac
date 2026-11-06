// Tests of the request path in main.go: replica order, route parsing, which
// failed requests may be retried, and failover to a live replica.

package main

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPickTriesEveryReplica checks that each pick orders every replica exactly once.
func TestPickTriesEveryReplica(t *testing.T) {
	r := parseRoute([]byte(`{"service":"s","deployment":"d","targets":["a:1","b:2","c:3"]}`))
	for range 4 {
		order := r.pick()
		seen := map[int]bool{}
		for _, i := range order {
			seen[i] = true
		}
		if len(order) != 3 || len(seen) != 3 {
			t.Fatalf("pick should order every replica once: %v", order)
		}
	}
}

// TestSleepingRouteParses checks that a sleeping route without targets stays in
// the table, and an awake one without targets doesn't.
func TestSleepingRouteParses(t *testing.T) {
	if parseRoute([]byte(`{"service":"s","deployment":"d","targets":[],"sleeping":true}`)) == nil {
		t.Error("a sleeping route must stay in the table so requests can wake it")
	}
	if parseRoute([]byte(`{"service":"s","deployment":"d","targets":[]}`)) != nil {
		t.Error("an awake route with no targets has nothing to serve")
	}
}

// TestRetryable checks which failed requests may go to another replica.
func TestRetryable(t *testing.T) {
	dial := &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	post := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x"))
	if !retryable(post, dial) {
		t.Error("a request that never reached the app can go to another replica")
	}
	if retryable(post, errors.New("read: connection reset")) {
		t.Error("a POST the app may have received mustn't be sent twice")
	}
	if !retryable(httptest.NewRequest(http.MethodGet, "/", nil), errors.New("EOF")) {
		t.Error("a GET without a body is safe to retry")
	}
}

// TestServeFailsOver checks that a replica that refuses connections is skipped
// for the next one.
func TestServeFailsOver(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	defer up.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	deadAddr := strings.TrimPrefix(dead.URL, "http://")
	dead.Close()
	r := parseRoute([]byte(`{"service":"s","deployment":"d","targets":["` + deadAddr + `","` + strings.TrimPrefix(up.URL, "http://") + `"]}`))
	for range 4 {
		rec := httptest.NewRecorder()
		serve(r, rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body")))
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("got %d %q; the live replica should have served", rec.Code, rec.Body.String())
		}
	}
}
