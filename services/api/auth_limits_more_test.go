// More tests of auth_limits.go and trusted_proxies.go: every throttled route exists,
// sign-ins are limited per account and address so nobody can lock another person out,
// sign-ups count apart, loopback shares a larger bucket of its own (and a capped share of
// hashing) and counts only failures per account, proxies in TRUSTED_PROXIES
// name their clients, and a refused request is refused before anything is looked up or
// hashed.

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// testAuthLimits is limits of rate attempts a minute for everything, with a ceiling per
// account of twice that.
func testAuthLimits(rate int) *authLimits {
	return &authLimits{perIP: newTokenBuckets(rate, time.Minute), perNet: newTokenBuckets(networkClients*rate, time.Minute), perAccount: newTokenBuckets(rate, time.Minute),
		accountAll: newTokenBuckets(2*rate, time.Minute), signups: newTokenBuckets(rate, time.Minute),
		loopback: newTokenBuckets(2*rate, time.Minute), failures: newTokenBuckets(rate, time.Minute),
		secondFactors: newTokenBuckets(rate, time.Minute)}
}

// TestThrottledRoutesRegistered checks that every route throttledRoutes limits is one
// the server registers, so a typo or a renamed route can't silently drop its limit.
func TestThrottledRoutesRegistered(t *testing.T) {
	routes := allRoutes()
	for p := range throttledRoutes {
		if !slices.Contains(routes, p) {
			t.Errorf("throttledRoutes limits %q, which isn't a route", p)
		}
	}
}

// TestLoginLimits checks that one address using up its sign-ins on an account doesn't
// stop the account's owner signing in from elsewhere, that the account has a ceiling
// from every address together, and that sign-ups for the email don't count.
func TestLoginLimits(t *testing.T) {
	l := testAuthLimits(1) // bursts of 3 per account and address, 6 per account
	for range 3 {
		if err := l.login("Victim@Example.com", "203.0.113.9"); err != nil {
			t.Fatal(err)
		}
	}
	if l.login("victim@example.com", "203.0.113.9") != errTooManyAttempts {
		t.Error("an address's attempts on an account should run out")
	}
	for range 3 {
		if err := l.signup("victim@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	if l.signup("victim@example.com") != errTooManyAttempts {
		t.Error("sign-ups for an email should run out")
	}
	if err := l.login("victim@example.com", "198.51.100.1"); err != nil {
		t.Errorf("the owner, elsewhere, should still sign in: %v", err)
	}
	l.login("victim@example.com", "192.0.2.1")
	l.login("victim@example.com", "192.0.2.2")
	if l.login("victim@example.com", "192.0.2.3") != errTooManyAttempts {
		t.Error("an account's attempts from every address together should have a ceiling")
	}
	var none *authLimits
	if none.login("x", "y") != nil || none.signup("x") != nil {
		t.Error("without limits, everything is allowed")
	}
}

// TestThrottleLoopback checks that loopback, which every request through an unlisted
// proxy comes from, is still limited: by one shared bucket of its own, larger than an
// address's, which leaves other addresses alone, and that its requests are marked so
// their hashing comes out of loopback's share.
func TestThrottleLoopback(t *testing.T) {
	s := &server{authLimits: testAuthLimits(1)} // loopback: bursts of 6
	shared := 0
	h := s.throttle("POST /login", func(w http.ResponseWriter, r *http.Request) {
		if v, _ := r.Context().Value(sharedKey{}).(bool); v {
			shared++
		}
	})
	call := func(peer string) int {
		r := httptest.NewRequest(http.MethodPost, "/login", nil)
		r.RemoteAddr = peer + ":5555"
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}
	for i := range 6 {
		if code := call("127.0.0.1"); code != http.StatusOK {
			t.Fatalf("loopback attempt %d refused: %d", i+1, code)
		}
	}
	if call("::1") != http.StatusTooManyRequests {
		t.Error("loopback must not get unlimited attempts")
	}
	if call("198.51.100.1") != http.StatusOK || shared != 6 {
		t.Errorf("other addresses keep their own buckets, and only loopback is marked shared (%d)", shared)
	}
}

// TestLoopbackLoginCountsFailures checks that sign-ins from loopback (everyone behind a
// tunnel) count only failures per account: others' attempts don't use up the account's
// owner's, too many failures are refused, the account's ceiling still holds, and a
// failed sign-in from loopback doesn't block the address before the password check.
func TestLoopbackLoginCountsFailures(t *testing.T) {
	l := testAuthLimits(1) // failures: bursts of 3; ceiling: 6
	for i := range 5 {
		if err := l.login("victim@example.com", "127.0.0.1"); err != nil {
			t.Fatalf("attempt %d from loopback refused before any failure: %v", i+1, err)
		}
	}
	for i := range 3 {
		if err := l.failed("victim@example.com", "127.0.0.1", errBadLogin); err != errBadLogin {
			t.Fatalf("failure %d: %v", i+1, err)
		}
	}
	if l.failed("Victim@example.com", "127.0.0.1", errBadLogin) != errTooManyAttempts {
		t.Error("too many failures from loopback should be refused")
	}
	if err := l.login("victim@example.com", "127.0.0.1"); err != nil {
		t.Errorf("a correct password from loopback isn't refused for others' failures: %v", err)
	}
	if l.login("victim@example.com", "127.0.0.1") != errTooManyAttempts {
		t.Error("the account's ceiling still holds for loopback")
	}
	if l.failed("someone@example.com", "203.0.113.9", errBadLogin) != errBadLogin {
		t.Error("elsewhere a failure is just the failure (every attempt was counted already)")
	}
	r := httptest.NewRequest(http.MethodPost, "/login", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	logins := &loginLimiter{fails: map[string][]time.Time{}}
	key := logins.key(r, "victim@example.com")
	for range 20 {
		logins.fail(key)
	}
	if logins.blocked(key) {
		t.Error("loopback's failures shouldn't block the address before the password check")
	}
}

// TestSharedHashBudget checks that requests from loopback hash at most their budget a
// minute, while everyone else's hashing isn't affected.
func TestSharedHashBudget(t *testing.T) {
	defer func(old *tokenBuckets) { sharedHashes = old }(sharedHashes)
	sharedHashes = newTokenBuckets(1, time.Minute) // bursts of 3
	ctx := context.WithValue(context.Background(), sharedKey{}, true)
	for i := range 3 {
		if err := withHashSlot(ctx, func() {}); err != nil {
			t.Fatalf("hash %d within the budget: %v", i+1, err)
		}
	}
	if err := withHashSlot(ctx, func() { t.Error("hashed over the budget") }); err != errHashBusy {
		t.Errorf("over the budget: %v", err)
	}
	if err := withHashSlot(context.Background(), func() {}); err != nil {
		t.Errorf("others still hash: %v", err)
	}
	if cap(sharedHashSlots) > max(1, cap(hashSlots)/2) {
		t.Error("loopback should get at most half the hash slots")
	}
}

// TestTrustedProxies checks that a listed proxy's X-Forwarded-For names the client, and
// anyone else's is ignored.
func TestTrustedProxies(t *testing.T) {
	old := trustedProxies
	defer func() { trustedProxies = old }()
	trustedProxies = parseProxies("127.0.0.1, 10.0.0.0/8, junk")
	if len(trustedProxies) != 2 {
		t.Fatalf("proxies: %v", trustedProxies)
	}
	ip := func(peer, xff string) string {
		r := httptest.NewRequest(http.MethodPost, "/login", nil)
		r.RemoteAddr = peer + ":5555"
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return clientIP(r)
	}
	if got := ip("127.0.0.1", "6.6.6.6, 203.0.113.9, 10.1.2.3"); got != "203.0.113.9" {
		t.Errorf("a listed proxy names the last address that isn't a proxy: %s", got)
	}
	if got := ip("198.51.100.1", "203.0.113.9"); got != "198.51.100.1" {
		t.Errorf("an unlisted peer's header is ignored: %s", got)
	}
	if got := ip("127.0.0.1", "203.0.113.9, nonsense"); got != "127.0.0.1" {
		t.Errorf("a header that isn't addresses isn't guessed past: %s", got)
	}
	if got := ip("127.0.0.1", ""); got != "127.0.0.1" {
		t.Errorf("without a header, the proxy itself: %s", got)
	}
}

// TestRefusedBeforeHashing checks that a sign-in or password change over its limit is
// refused before the database is asked (the test server has none) and before anything
// is hashed.
func TestRefusedBeforeHashing(t *testing.T) {
	s := &server{authLimits: testAuthLimits(1)}
	for range 3 {
		s.authLimits.login("someone@example.com", "203.0.113.9")
		s.authLimits.account("usr_1")
	}
	before := hashesRun.Load()
	if _, err := s.authenticateUser(context.Background(), "someone@example.com", "a password", "203.0.113.9"); err != errTooManyAttempts {
		t.Errorf("sign-in over the limit: %v", err)
	}
	if err := s.changePassword(context.Background(), User{ID: "usr_1"}, "old password", "a new password", "", ""); err != errTooManyAttempts {
		t.Errorf("password change over the limit: %v", err)
	}
	if hashesRun.Load() != before {
		t.Error("a refused request shouldn't hash anything")
	}
}
