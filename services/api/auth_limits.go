// Limits on the account endpoints anyone can call, so they can't be used to burn the
// control plane's CPU on password hashing: each client (clientKey: an IPv4 address or an
// IPv6 /56, as the edge counts it), each client network (networkKey: an IPv4 /24 or an
// IPv6 /48, with four clients' worth) and each account get token buckets, checked
// before any hashing, and all bcrypt work goes through a fixed number of slots. A
// request that would go over is refused (429), and one that can't get a slot soon
// enough is told to come back (503).
//
// Sign-ins are limited per account and client address, so nobody can lock someone else
// out by guessing at their account; a ceiling per account, from every address together,
// is ten times higher. Sign-ups are counted apart from sign-ins.
//
// Requests from loopback (the CLI, or a tunnel or proxy on this machine that isn't in
// TRUSTED_PROXIES, whether in front of the API or of the edge) can't be told apart, so
// they share limits of their own: one larger bucket for all of them together, at most
// half the hash slots, and a cap on the passwords hashed for them a minute, so they can
// never keep every slot busy or burn unbounded CPU. Sign-ins from loopback count only
// failures per account: everyone behind the tunnel shares the address, so counting
// every attempt would let anyone lock anyone out, while a correct password is never
// refused for others' failures (guessing stays bounded by the account's ceiling and the
// shared bucket). The API warns at startup, and once when it first happens, that such
// traffic arrives without TRUSTED_PROXIES.
//
// AUTH_RATE_PER_IP and AUTH_RATE_PER_ACCOUNT are attempts a minute (default 10 and 5),
// in bursts of up to three times that; AUTH_RATE_PER_ACCOUNT_ALL is the ceiling (default
// ten times AUTH_RATE_PER_ACCOUNT); AUTH_RATE_LOOPBACK is loopback's shared attempts a
// minute (default ten times AUTH_RATE_PER_IP); AUTH_LOOPBACK_HASHES_PER_MINUTE is the
// passwords hashed a minute for loopback (default 60, bursts of three times that);
// AUTH_HASH_CONCURRENCY is how many passwords are hashed at once (default half the CPUs,
// at least one).

package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/bcrypt"
	"tarmac/shared/clientaddr"
)

// throttledRoutes are the routes whose callers are limited per client address: the ones
// that hash a password, send email, start a sign-in or check a second factor, for
// anyone who asks.
var throttledRoutes = map[string]bool{
	"POST /v1/auth/signup": true, "POST /v1/auth/login": true, "POST /v1/auth/password/forgot": true,
	"POST /v1/auth/password/reset": true, "POST /v1/auth/verify": true, "POST /v1/invitations/accept": true,
	"POST /v1/me/password": true, "POST /v1/auth/github/device": true,
	"POST /login": true, "POST /signup": true, "POST /forgot": true, "POST /reset/{token}": true,
	"POST /verify/{token}": true, "POST /invite/{token}": true, "POST /account/password": true,
	"POST /v1/auth/login/second-factor": true, "POST /v1/auth/login/enroll": true, "POST /v1/auth/login/enroll/confirm": true,
	"POST /v1/auth/login/enroll/email": true, "POST /v1/auth/login/enroll/email/send": true,
	"POST /v1/auth/cli": true, "POST /login/2fa": true, "POST /login/enroll/totp/confirm": true,
	"POST /login/passkey/options": true, "POST /login/passkey": true, "POST /account/confirm": true,
	"POST /login/enroll/email": true, "POST /login/enroll/resend": true, "POST /cli/approve": true,
}

// bcryptCost is the cost passwords are hashed at.
const bcryptCost = 12

// errTooManyAttempts refuses a request over a client's or an account's limit.
var errTooManyAttempts = &apiError{http.StatusTooManyRequests, "too many attempts; wait a minute and try again"}

// errHashBusy refuses a request that waited too long for a slot to hash its password in.
var errHashBusy = &apiError{http.StatusServiceUnavailable, "we're busy right now; try again in a moment"}

// authLimits are the per-address and per-account buckets.
type authLimits struct {
	perIP      *tokenBuckets // per client address
	perNet     *tokenBuckets // per client network (networkKey): networkClients clients' worth
	perAccount *tokenBuckets // per account and client address (sign-ins), or per account (the rest)
	accountAll *tokenBuckets // per account, sign-ins from every address together
	signups    *tokenBuckets // per mailbox signed up with (mailboxKey)
	loopback   *tokenBuckets // every request from loopback together (one key)
	failures   *tokenBuckets // failed sign-ins per account from loopback
	// secondFactors are second-factor attempts per account from every address together:
	// only someone past the first factor makes them, so the ceiling is as low as one
	// address's.
	secondFactors *tokenBuckets
}

// newAuthLimits reads the rates from the environment, and warns when loopback requests
// will have to share their limits.
func newAuthLimits() *authLimits {
	perIP, perAccount := envPositive("AUTH_RATE_PER_IP", 10), envPositive("AUTH_RATE_PER_ACCOUNT", 5)
	if clientaddr.Err != nil {
		slog.Warn("counting clients by the default prefixes", "err", clientaddr.Err)
	}
	if len(trustedProxies) == 0 {
		slog.Warn("TRUSTED_PROXIES is unset: requests from loopback (the CLI, or a tunnel or proxy on this machine in front of the API or edge) " +
			"can't be told apart, so they share one sign-in limit and a capped share of password hashing; " +
			"list such a proxy in TRUSTED_PROXIES (e.g. 127.0.0.1) so its clients are limited one by one")
	}
	return &authLimits{
		perIP:      newTokenBuckets(perIP, time.Minute),
		perNet:     newTokenBuckets(networkClients*perIP, time.Minute),
		perAccount: newTokenBuckets(perAccount, time.Minute),
		accountAll: newTokenBuckets(envPositive("AUTH_RATE_PER_ACCOUNT_ALL", 10*perAccount), time.Minute),
		signups:    newTokenBuckets(perAccount, time.Minute),
		loopback:   newTokenBuckets(envPositive("AUTH_RATE_LOOPBACK", 10*perIP), time.Minute),
		failures:   newTokenBuckets(perAccount, time.Minute),

		secondFactors: newTokenBuckets(perAccount, time.Minute),
	}
}

// sharedAddress reports whether ip is one that many clients may share and that can't be
// told apart: loopback, or no address at all.
func sharedAddress(ip string) bool {
	parsed := net.ParseIP(ip)
	return parsed == nil || parsed.IsLoopback()
}

// allowIP takes an attempt from ip's client bucket and its network's, reporting whether
// both had one (one the network refuses still counts against the client). Loopback
// shares one larger bucket (see the top of the file). Without limits (a server built
// for a test), everything is allowed.
func (l *authLimits) allowIP(ip string) bool {
	if l == nil {
		return true
	}
	if sharedAddress(ip) {
		return l.loopback.take("loopback")
	}
	return l.perIP.take(clientKey(ip)) && l.perNet.take(networkKey(ip))
}

// account takes an attempt from the bucket of the account with user ID key, or refuses
// it with errTooManyAttempts.
func (l *authLimits) account(key string) error {
	if l != nil && !l.perAccount.take(accountKey(key)) {
		return errTooManyAttempts
	}
	return nil
}

// login takes a sign-in attempt on the account with email from the client at ip: from
// the bucket for that account and address, then from the account's ceiling. Either
// empty refuses it with errTooManyAttempts. From loopback only the ceiling is taken
// here: its failures are counted afterwards (failed).
func (l *authLimits) login(email, ip string) error {
	if l == nil {
		return nil
	}
	key := accountKey(email)
	if !sharedAddress(ip) && !l.perAccount.take(key+"|"+clientKey(ip)) || !l.accountAll.take(key) {
		return errTooManyAttempts
	}
	return nil
}

// failed counts a wrong password for the account with email from the client at ip,
// returning errTooManyAttempts in place of the failure once loopback has failed on the
// account too often (it can't tell its clients apart, so a correct password still gets
// through). Elsewhere every attempt was already counted, so it's the failure as it is.
func (l *authLimits) failed(email, ip string, failure error) error {
	if l != nil && sharedAddress(ip) && !l.failures.take(accountKey(email)) {
		return errTooManyAttempts
	}
	return failure
}

// secondFactor takes a second-factor attempt (a code or a passkey) on the account with
// user ID userID from the client at ip: from the bucket for that account and address
// (but for loopback, which can't tell its clients apart), then from the account's
// second-factor ceiling. Either empty refuses it with errTooManyAttempts. They're
// counted apart from passwords: only someone past the first factor gets this far.
func (l *authLimits) secondFactor(userID, ip string) error {
	if l == nil {
		return nil
	}
	key := "2fa|" + accountKey(userID)
	if !sharedAddress(ip) && !l.perAccount.take(key+"|"+clientKey(ip)) || !l.secondFactors.take(key) {
		return errTooManyAttempts
	}
	return nil
}

// signup takes a sign-up attempt with email, counted by its mailbox (mailboxKey), or
// refuses it with errTooManyAttempts.
func (l *authLimits) signup(email string) error {
	if l != nil && !l.signups.take(mailboxKey(email)) {
		return errTooManyAttempts
	}
	return nil
}

// accountKey is an email or user ID as accounts are limited by: trimmed and lowercased.
func accountKey(key string) string { return strings.ToLower(strings.TrimSpace(key)) }

// proxyWarning is logged once, the first time a request resolves to loopback while it
// came through a proxy: one on this machine with an X-Forwarded-For the API doesn't
// believe, or the edge, saying it got the request from loopback.
var proxyWarning sync.Once

// sharedKey marks a request context whose client can't be told apart from others
// (sharedAddress), so its password hashing comes out of loopback's share.
type sharedKey struct{}

// throttle wraps a route in throttledRoutes with its caller's per-address limit, checked
// before anything else the request costs; other routes are returned as they are.
func (s *server) throttle(pattern string, h http.HandlerFunc) http.HandlerFunc {
	if !throttledRoutes[pattern] {
		return h
	}
	dashboard := !strings.HasPrefix(strings.SplitN(pattern, " ", 2)[1], "/v1/")
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		if sharedAddress(ip) {
			if r.Header.Get("X-Forwarded-For") != "" {
				proxyWarning.Do(func() {
					slog.Error("sign-in requests arrive through a proxy on loopback (a tunnel in front of the API or edge) that isn't in TRUSTED_PROXIES: " +
						"every client behind it shares one limit; add it to TRUSTED_PROXIES (for the edge, and the API if it's in front of the API)")
				})
			}
			r = r.WithContext(context.WithValue(r.Context(), sharedKey{}, true))
		}
		if !s.authLimits.allowIP(ip) {
			w.Header().Set("Retry-After", "60")
			if dashboard {
				pageErr(w, errTooManyAttempts)
			} else {
				writeErr(w, errTooManyAttempts)
			}
			return
		}
		h(w, r)
	}
}

// clientKey is the client every per-address limit counts ip as: its IPv4 address, or
// its IPv6 prefix (CLIENT_IPV6_PREFIX, default /56), the same as the edge counts it
// (tarmac/shared/clientaddr). Anything that isn't an address is itself.
func clientKey(ip string) string { return clientaddr.Default.ClientOf(ip) }

// networkClients is how many clients' worth a network's limits hold, as at the edge.
const networkClients = 4

// networkKey is the network ip's neighbours share, as the edge counts it: its IPv4 /24
// or IPv6 prefix (NETWORK_IPV6_PREFIX, default /48). Anything that isn't an address is
// itself.
func networkKey(ip string) string {
	if parsed := net.ParseIP(ip); parsed != nil {
		return clientaddr.Default.Network(parsed)
	}
	return ip
}

// tokenBuckets gives each key a bucket of burst attempts that refills at rate per
// period. Full buckets are forgotten, so many keys don't add up.
type tokenBuckets struct {
	perSecond float64
	burst     float64
	now       func() time.Time // time.Now, but for tests

	mu        sync.Mutex
	buckets   map[string]bucket
	lastSweep time.Time
}

// bucket is one key's attempts left, as of at.
type bucket struct {
	tokens float64
	at     time.Time
}

// newTokenBuckets allows rate attempts per period, in bursts of up to three times that.
func newTokenBuckets(rate int, period time.Duration) *tokenBuckets {
	return &tokenBuckets{perSecond: float64(rate) / period.Seconds(), burst: float64(3 * rate), now: time.Now, buckets: map[string]bucket{}}
}

// take uses one attempt from key's bucket, reporting whether there was one.
func (b *tokenBuckets) take(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if now.Sub(b.lastSweep).Seconds()*b.perSecond >= b.burst {
		b.sweep(now)
	}
	tokens := b.level(key, now)
	if tokens < 1 {
		b.buckets[key] = bucket{tokens, now}
		return false
	}
	b.buckets[key] = bucket{tokens - 1, now}
	return true
}

// level is how many attempts key has at now.
func (b *tokenBuckets) level(key string, now time.Time) float64 {
	bk, ok := b.buckets[key]
	if !ok {
		return b.burst
	}
	return min(b.burst, bk.tokens+now.Sub(bk.at).Seconds()*b.perSecond)
}

// sweep forgets the keys whose buckets have filled up again.
func (b *tokenBuckets) sweep(now time.Time) {
	for key := range b.buckets {
		if b.level(key, now) >= b.burst {
			delete(b.buckets, key)
		}
	}
	b.lastSweep = now
}

// hashSlots bounds how many passwords are hashed at once. A request waits at most
// hashWait for a slot (or until its client goes away).
var hashSlots = make(chan struct{}, envPositive("AUTH_HASH_CONCURRENCY", max(1, runtime.NumCPU()/2)))

// sharedHashSlots are the most of hashSlots requests from loopback take at once: half.
var sharedHashSlots = make(chan struct{}, max(1, cap(hashSlots)/2))

// sharedHashes caps the passwords hashed a minute for requests from loopback, in all.
var sharedHashes = newTokenBuckets(envPositive("AUTH_LOOPBACK_HASHES_PER_MINUTE", 60), time.Minute)

// hashesRun counts the passwords hashed or compared, for tests to check that a refused
// request hashed nothing.
var hashesRun atomic.Int64

// hashWait is the longest a request waits for a slot to hash a password in.
const hashWait = 10 * time.Second

// withHashSlot runs f in one of hashSlots, or returns errHashBusy if none frees up in
// time. A request from loopback (sharedKey) also needs one of sharedHashSlots and a
// hash from sharedHashes, refused at once if they've run out this minute.
func withHashSlot(ctx context.Context, f func()) error {
	t := time.NewTimer(hashWait)
	defer t.Stop()
	if shared, _ := ctx.Value(sharedKey{}).(bool); shared {
		if !sharedHashes.take("loopback") {
			return errHashBusy
		}
		select {
		case sharedHashSlots <- struct{}{}:
		case <-t.C:
			return errHashBusy
		case <-ctx.Done():
			return errHashBusy
		}
		defer func() { <-sharedHashSlots }()
	}
	select {
	case hashSlots <- struct{}{}:
	case <-t.C:
		return errHashBusy
	case <-ctx.Done():
		return errHashBusy
	}
	defer func() { <-hashSlots }()
	hashesRun.Add(1)
	f()
	return nil
}

// hashPassword hashes a password for storing, in a hash slot.
func hashPassword(ctx context.Context, password string) (string, error) {
	var hash []byte
	var err error
	if serr := withHashSlot(ctx, func() { hash, err = bcrypt.GenerateFromPassword([]byte(password), bcryptCost) }); serr != nil {
		return "", serr
	}
	return string(hash), err
}

// passwordMatches reports whether password is hash's, comparing in a hash slot.
func passwordMatches(ctx context.Context, hash, password string) (bool, error) {
	var match bool
	err := withHashSlot(ctx, func() { match = bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil })
	return match, err
}

// envPositive is the positive number in environment variable key, or fallback.
func envPositive(key string, fallback int) int {
	n, err := strconv.Atoi(env(key, ""))
	if err != nil || n < 1 {
		return fallback
	}
	return n
}
