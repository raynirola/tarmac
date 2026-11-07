// Tests of auth_limits.go: token buckets refill and forget full keys, client addresses
// group IPv6 /64s, throttled routes refuse a client over its limit before the handler
// runs, and hashing gives up when no slot frees.

package main

import (
	"context"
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

// TestAddressKey checks that IPv4 addresses stand alone and IPv6 ones group by /64.
func TestAddressKey(t *testing.T) {
	if addressKey("2001:db8:1:2::1") != addressKey("2001:db8:1:2:ffff::9") {
		t.Error("one /64 should be one client")
	}
	if addressKey("2001:db8:1:2::1") == addressKey("2001:db8:1:3::1") {
		t.Error("different /64s are different clients")
	}
	if addressKey("192.0.2.1") != "192.0.2.1" || addressKey("192.0.2.1") == addressKey("192.0.2.2") {
		t.Error("IPv4 addresses stand alone")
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
