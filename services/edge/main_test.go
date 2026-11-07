// Tests of the request path in main.go: replica order, route parsing, route lookup, which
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

// TestGeneratedDomainWins checks that a custom domain with the same hostname as an
// app's generated domain never takes its traffic, and that custom domains still route.
func TestGeneratedDomainWins(t *testing.T) {
	app := parseRoute([]byte(`{"service":"app","deployment":"d1","targets":["a:1"]}`))
	squat := parseRoute([]byte(`{"service":"squat","deployment":"d2","targets":["b:2"]}`))
	tbl := &routeTable{suffix: ".apps.test", routes: map[string]*liveRoute{
		"web-shop": app, "web-shop.apps.test": squat, "www.example.com": squat,
	}}
	if tbl.get("web-shop.apps.test") != app {
		t.Error("the generated domain's own app must serve it")
	}
	if tbl.get("www.example.com") != squat {
		t.Error("a custom domain should route by its full name")
	}
	if tbl.get("x.web-shop.apps.test") != nil || tbl.get("nope.apps.test") != nil {
		t.Error("names nobody routed have no route")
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

// TestCheckNATSCredentials checks the edge refuses NATS without credentials (or with the
// old shipped password) unless insecure services are allowed, and takes the API's.
func TestCheckNATSCredentials(t *testing.T) {
	none := func(string) string { return "" }
	allow := func(k string) string {
		if k == "PLATFORM_ALLOW_INSECURE" {
			return "true"
		}
		return ""
	}
	for _, u := range []string{"nats://tarmac:a1b2c3@localhost:4222", "nats://s3cr3ttoken@localhost:4222",
		"nats://u:p1@one:4222, nats://u:p1@two:4222"} {
		if err := checkNATSCredentials(u, none); err != nil {
			t.Errorf("%s refused: %v", u, err)
		}
	}
	for _, u := range []string{"nats://127.0.0.1:4222", "nats://tarmac:tarmac@localhost:4222", "nats://tarmac@localhost:4222",
		"nats://u:p1@one:4222,nats://two:4222"} {
		if err := checkNATSCredentials(u, none); err == nil {
			t.Errorf("%s accepted", u)
		}
		if err := checkNATSCredentials(u, allow); err != nil {
			t.Errorf("%s refused with PLATFORM_ALLOW_INSECURE=true: %v", u, err)
		}
	}
}
