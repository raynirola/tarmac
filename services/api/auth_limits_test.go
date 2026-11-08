// Tests of auth_limits.go: token buckets refill and forget full keys, client addresses
// group IPv6 /64s, throttled routes refuse a client over its limit before the handler
// runs, and hashing gives up when no slot frees.

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestTokenBuckets checks bursts, refills, separate keys and forgetting full buckets.
func TestTokenBuckets(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := newTokenBuckets(1, time.Minute) // 1 a minute, bursts of 3
	b.now = func() time.Time { return now }
	for i := range 3 {
		if !b.take("a") {
			t.Fatalf("attempt %d of a burst refused", i+1)
		}
	}
	if b.take("a") {
		t.Error("a fourth attempt at once should be refused")
	}
	if !b.take("b") {
		t.Error("another key has its own bucket")
	}
	now = now.Add(time.Minute)
	if !b.take("a") || b.take("a") {
		t.Error("a minute later, one more attempt")
	}
	now = now.Add(time.Hour)
	b.take("c")
	if len(b.buckets) != 1 {
		t.Errorf("full buckets should be forgotten, have %v", b.buckets)
	}
}

// TestClientKey checks that every per-address limit counts clients as the edge does:
// IPv4 addresses alone (also written as IPv6), IPv6 by /56 by default.
func TestClientKey(t *testing.T) {
	if clientKey("2001:db8:1:2::1") != clientKey("2001:db8:1:ff:ffff::9") {
		t.Error("one /56 should be one client")
	}
	if clientKey("2001:db8:1:100::1") == clientKey("2001:db8:1:200::1") {
		t.Error("different /56s are different clients")
	}
	if clientKey("192.0.2.1") != "192.0.2.1" || clientKey("192.0.2.1") == clientKey("192.0.2.2") || clientKey("::ffff:192.0.2.1") != "192.0.2.1" {
		t.Error("IPv4 addresses stand alone")
	}
	if clientKey("not an address") != "not an address" {
		t.Error("anything else stands for itself")
	}
}

// TestLimitersShareClients checks that the sign-in, failed sign-in and mail limiters
// all count two addresses of one IPv6 /56 as one client.
func TestLimitersShareClients(t *testing.T) {
	a, b := "2001:db8:5:10::1", "2001:db8:5:20::2"
	l := &authLimits{perIP: newTokenBuckets(1, time.Hour), perNet: newTokenBuckets(4, time.Hour), perAccount: newTokenBuckets(1, time.Hour), accountAll: newTokenBuckets(100, time.Hour)}
	if !l.allowIP(a) || !l.allowIP(a) || !l.allowIP(a) || l.allowIP(b) {
		t.Error("the sign-in limit should count both addresses as one client")
	}
	for range 3 {
		l.login("x@example.com", a)
	}
	if l.login("x@example.com", b) == nil {
		t.Error("the per-account sign-in limit should count both addresses as one client")
	}
	ll := &loginLimiter{fails: map[string][]time.Time{}}
	ra := httptest.NewRequest("POST", "/login", nil)
	ra.RemoteAddr = "[" + a + "]:1234"
	rb := httptest.NewRequest("POST", "/login", nil)
	rb.RemoteAddr = "[" + b + "]:1234"
	if ll.key(ra, "X@example.com") != ll.key(rb, "x@example.com ") {
		t.Error("failed sign-ins should count both addresses as one client")
	}
	w := newWindowLimiter(1, time.Hour)
	if !w.take(a) || w.take(b) {
		t.Error("the mail limits should count both addresses as one client")
	}
}

// TestAllowIPNetworks checks that the per-address limit on sign-ups and sign-ins counts
// a client's network too: four clients' worth from one IPv6 /48, however many /56s.
func TestAllowIPNetworks(t *testing.T) {
	l := testAuthLimits(1) // bursts of 3 per client, 12 per network
	for i := range 4 {
		for range 3 {
			if !l.allowIP(fmt.Sprintf("2001:db8:9:%x00::1", i)) {
				t.Fatalf("client %d refused within its share", i)
			}
		}
	}
	if l.allowIP("2001:db8:9:ff00::1") {
		t.Error("a fifth client of the same /48 should be refused")
	}
	if !l.allowIP("2001:db8:a::1") {
		t.Error("another network is counted apart")
	}
}

// TestThrottle checks that a throttled route refuses a client over its limit without
// running the handler, other clients still get through, and other routes aren't limited.
func TestThrottle(t *testing.T) {
	s := &server{authLimits: testAuthLimits(1)}
	ran := 0
	ok := func(w http.ResponseWriter, r *http.Request) { ran++ }
	call := func(h http.HandlerFunc, path, ip string) int {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		r.RemoteAddr = ip + ":1234"
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}
	for _, pattern := range []string{"POST /v1/auth/login", "POST /verify/{token}"} {
		ran = 0
		h := s.throttle(pattern, ok)
		path := "/" + pattern[len("POST /"):]
		for range 3 {
			call(h, path, "198.51.100.7")
		}
		if code := call(h, path, "198.51.100.7"); code != http.StatusTooManyRequests || ran != 3 {
			t.Errorf("%s: over the limit got %d after %d runs", pattern, code, ran)
		}
		if call(h, path, "203.0.113.9") != http.StatusOK {
			t.Errorf("%s: another client should get through", pattern)
		}
		s.authLimits.perIP = newTokenBuckets(1, time.Minute)
	}
	free := s.throttle("GET /v1/me", ok)
	for range 10 {
		if call(free, "/v1/me", "198.51.100.7") != http.StatusOK {
			t.Fatal("routes that aren't throttled aren't limited")
		}
	}
	if err := s.authLimits.account("Someone@Example.com"); err != nil {
		t.Fatal(err)
	}
	s.authLimits.account("someone@example.com ")
	s.authLimits.account("SOMEONE@example.com")
	if s.authLimits.account("someone@example.com") != errTooManyAttempts {
		t.Error("an account's attempts count however its email is written")
	}
	var none *authLimits
	if !none.allowIP("x") || none.account("x") != nil {
		t.Error("without limits, everything is allowed")
	}
}

// TestHashSlotBusy checks that hashing gives up when no slot is free and the request
// has gone, and runs when one is.
func TestHashSlotBusy(t *testing.T) {
	for range cap(hashSlots) {
		hashSlots <- struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ran := false
	err := withHashSlot(ctx, func() { ran = true })
	for range cap(hashSlots) {
		<-hashSlots
	}
	if err != errHashBusy || ran {
		t.Errorf("with no slot free: %v, ran %v", err, ran)
	}
	if err := withHashSlot(context.Background(), func() { ran = true }); err != nil || !ran {
		t.Errorf("with a slot free: %v, ran %v", err, ran)
	}
}
