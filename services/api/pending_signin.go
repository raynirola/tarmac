// Sign-ins waiting for their second factor. A right password, or GitHub, is only the
// first factor: it starts a pending sign-in, not a session or a token. In the browser
// that's a short-lived cookie of its own (tarmac_pending, bound to the host like the
// session cookie) that reaches only the second-factor and enrollment pages and signing
// out (pendingRoutes); for the API and CLI it's a challenge to answer with a code. Once
// the second factor is presented (or a first one enrolled, and its recovery codes seen)
// the pending sign-in is used up and a full session or token is made in its place. An
// account with no factor yet proves it has its address in the sign-in before it enrolls
// one (email_codes.go): starting such a sign-in emails it a code.
//
// A pending sign-in lasts pendingLifetime and allows maxSecondFactorFailures wrong codes;
// signing out everywhere ends it (signOutEverywhere), and it's only made while the
// account is at the credentials epoch it was read at, like any credential. Expired ones
// are reaped (reapSignIns), with what's left of sign-ins that never finished.

package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// Pending sign-in settings: the browser's cookie, how long one lasts, how many wrong
// codes it takes, and its kinds.
const (
	pendingCookie           = "tarmac_pending"
	pendingLifetime         = 10 * time.Minute
	maxSecondFactorFailures = 10
	pendingSession          = "session" // a browser's
	pendingAPI              = "api"     // an API or CLI challenge
	signInChallengePrefix   = "tmc_"
)

// The first factors a sign-in can start with.
const (
	viaPassword = "password"
	viaGitHub   = "github"
)

// pendingRoutes are the dashboard routes a pending sign-in may reach: the second-factor
// and enrollment pages and signing out. Every other dashboard route sends it to the
// second-factor page; API routes don't take it at all.
var pendingRoutes = map[string]bool{
	"GET /login/2fa": true, "POST /login/2fa": true, "GET /login/enroll": true,
	"POST /login/enroll/totp": true, "POST /login/enroll/totp/confirm": true,
	"POST /login/enroll/passkey/options": true, "POST /login/enroll/passkey": true,
	"POST /login/enroll/codes": true, "POST /login/finish": true, "POST /logout": true,
	"POST /login/enroll/email": true, "POST /login/enroll/resend": true,
}

// pendingGate decides where a dashboard request for route pattern, signed in with c,
// goes instead of its handler, if anywhere: a pending sign-in only reaches
// pendingRoutes (anything else goes to the second-factor page), and a full session has
// no business on the pages only a pending sign-in uses (it goes home).
func pendingGate(pattern string, c credential) (to string, redirect bool) {
	switch {
	case c.Pending && !pendingRoutes[pattern]:
		return "/login/2fa", true
	case !c.Pending && pendingRoutes[pattern] && pattern != "POST /logout":
		return "/", true
	}
	return "", false
}

// pendingSignIn is a sign-in waiting for its second factor: its stored hash, its user
// (at the epoch read with it), its kind, the first factor it started with, where the
// browser goes after, whether it proved its account's address (for enrolling a first
// factor), whether a first factor was just enrolled in it, and the wrong codes so far.
type pendingSignIn struct {
	Hash        string
	User        User
	Kind        string
	FirstFactor string
	Next        string
	EmailProved bool
	Enrolled    bool
	Failures    int
}

// insertPending stores a pending sign-in for u, if u is still at the epoch it was read
// at (credentials.go).
func insertPending(ctx context.Context, db querier, u User, p pendingSignIn, expires time.Time) error {
	tag, err := db.Exec(ctx, `INSERT INTO pending_sign_ins (token_hash, user_id, kind, first_factor, next, email_proved, expires_at)
		SELECT $1, id, $3, $4, $5, $6, $7 FROM users WHERE id = $2 AND credentials_epoch = $8 FOR SHARE`,
		p.Hash, u.ID, p.Kind, p.FirstFactor, p.Next, p.EmailProved, expires, u.Epoch)
	return credentialWritten(tag, err)
}

// startPending starts a pending sign-in for u in the browser r came from, after first
// factor first, and sets its cookie on w, ending any session the browser had. proved
// says the request itself proved u's address (it came with a link emailed there). It
// returns the page to send the browser to: the second-factor page, or enrollment for an
// account with no factor yet, which is emailed a code to prove its address with unless
// proved. Nobody signs in where sessions aren't accepted (sessionScope).
func (s *server) startPending(w http.ResponseWriter, r *http.Request, u User, first, next string, proved bool) (string, error) {
	scope, ok := sessionScope(r)
	if !ok {
		return "", badRequestf("sign in at %s", s.dashboardURL)
	}
	token, _ := newSecret("tmp_")
	p := pendingSignIn{Hash: hashSecret(boundSession(scope, token)), User: u, Kind: pendingSession, FirstFactor: first,
		Next: safeNext(next), EmailProved: proved && u.EmailVerified}
	if err := insertPending(r.Context(), s.db, u, p, time.Now().Add(pendingLifetime)); err != nil {
		return "", err
	}
	if err := s.offerEmailCode(r.Context(), p); err != nil {
		return "", err
	}
	setCookie(w, r, &http.Cookie{Name: pendingCookie, Value: token, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(pendingLifetime.Seconds())})
	// A session the browser still had would win over the pending sign-in: it ends.
	if old := requestSession(r); old != "" {
		var userID string
		if s.db.QueryRow(r.Context(), `DELETE FROM sessions WHERE token_hash = $1 RETURNING user_id`, hashSecret(old)).Scan(&userID) == nil {
			s.revoked(userID)
		}
		clearCookie(w, r, sessionCookie)
	}
	return s.secondFactorPage(r.Context(), u.ID)
}

// secondFactorPage is where a pending sign-in for user userID goes: the second-factor
// page, or enrollment if the account has no factor yet.
func (s *server) secondFactorPage(ctx context.Context, userID string) (string, error) {
	has, err := s.hasFactor(ctx, userID)
	if err != nil || !has {
		return "/login/enroll", err
	}
	return "/login/2fa", nil
}

// newChallenge starts a pending API sign-in for u after first factor first, and
// returns it (its challenge is the secret, only returned here) and when it expires.
func (s *server) newChallenge(ctx context.Context, u User, first string) (pendingSignIn, string, time.Time, error) {
	token, hash := newSecret(signInChallengePrefix)
	expires := time.Now().Add(pendingLifetime)
	p := pendingSignIn{Hash: hash, User: u, Kind: pendingAPI, FirstFactor: first, Next: "/"}
	err := insertPending(ctx, s.db, u, p, expires)
	return p, token, expires, err
}

// pendingSQL finds an unexpired pending sign-in of a kind by its hash, with its user.
const pendingSQL = `SELECT p.token_hash, p.kind, p.first_factor, p.next, p.email_proved, p.enrolled, p.failures, ` + userColumnsU + `
	FROM pending_sign_ins p JOIN users u ON u.id = p.user_id
	WHERE p.token_hash = $1 AND p.kind = $2 AND p.expires_at > now()`

// pendingByHash is the unexpired pending sign-in of kind with this hash, or errNotFound.
func (s *server) pendingByHash(ctx context.Context, hash, kind string) (pendingSignIn, error) {
	var p pendingSignIn
	err := s.db.QueryRow(ctx, pendingSQL, hash, kind).
		Scan(append([]any{&p.Hash, &p.Kind, &p.FirstFactor, &p.Next, &p.EmailProved, &p.Enrolled, &p.Failures}, scanUser(&p.User)...)...)
	return p, notFound(err)
}

// pendingChallenge is the pending API sign-in a challenge stands for, or an error
// saying to sign in again.
func (s *server) pendingChallenge(ctx context.Context, challenge string) (pendingSignIn, error) {
	p, err := s.pendingByHash(ctx, hashSecret(challenge), pendingAPI)
	if errors.Is(err, errNotFound) {
		return p, errChallengeGone
	}
	return p, err
}

// errChallengeGone answers a challenge that expired, was used, or never existed (410,
// so a client asking for a code again knows not to).
var errChallengeGone = &apiError{http.StatusGone, "that sign-in expired or was used; sign in again"}

// requestPending is the hash of the pending sign-in in r's cookie, bound to where r was
// sent, or "" if it has none where sessions are accepted.
func requestPending(r *http.Request) string {
	token, _ := requestCookie(r, pendingCookie)
	scope, ok := sessionScope(r)
	if token == "" || !ok {
		return ""
	}
	return hashSecret(boundSession(scope, token))
}

// pendingCredential finds the pending sign-in in the request's cookie, as a credential
// that only pendingRoutes take.
func (s *server) pendingCredential(r *http.Request) (credential, error) {
	hash := requestPending(r)
	if hash == "" {
		return credential{}, errNotFound
	}
	p, err := s.pendingByHash(r.Context(), hash, pendingSession)
	return credential{User: p.User, Via: "dashboard", Pending: true, PendingHash: p.Hash}, err
}

// pendingOf is the pending sign-in request r is signed in with, read again in full.
func (s *server) pendingOf(r *http.Request) (pendingSignIn, error) {
	pr, _ := principalFrom(r.Context())
	if !pr.Pending {
		return pendingSignIn{}, errNotFound
	}
	return s.pendingByHash(r.Context(), pr.PendingHash, pendingSession)
}

// failedSecondFactor counts a wrong code against pending sign-in p, returning how many
// it has now and whether that used it up (maxSecondFactorFailures), in which case it's
// gone and the first factor has to be presented again.
func (s *server) failedSecondFactor(ctx context.Context, p pendingSignIn) (failures int, exhausted bool, err error) {
	err = s.db.QueryRow(ctx, `UPDATE pending_sign_ins SET failures = failures + 1 WHERE token_hash = $1 RETURNING failures`, p.Hash).Scan(&failures)
	if errors.Is(err, pgx.ErrNoRows) {
		return p.Failures + 1, true, nil
	}
	if err != nil || failures < maxSecondFactorFailures {
		return failures, false, err
	}
	_, err = s.db.Exec(ctx, `DELETE FROM pending_sign_ins WHERE token_hash = $1`, p.Hash)
	return failures, true, err
}

// auditFailureNow reports whether the failures-th wrong code in a row is audited: the
// first and every fifth, each entry saying how many there have been, so a guessing run
// is summarized rather than logged code by code.
func auditFailureNow(failures int) bool { return failures == 1 || failures%5 == 0 }

// markEnrolled records that a first factor was enrolled in pending sign-in p.
func (s *server) markEnrolled(ctx context.Context, p pendingSignIn) error {
	_, err := s.db.Exec(ctx, `UPDATE pending_sign_ins SET enrolled = true WHERE token_hash = $1`, p.Hash)
	return err
}

// takePending uses up pending sign-in p, reporting whether it was still there: two
// requests completing one can't both get a session or token.
func (s *server) takePending(ctx context.Context, p pendingSignIn) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM pending_sign_ins WHERE token_hash = $1 AND expires_at > now()`, p.Hash)
	if err == nil && tag.RowsAffected() == 0 {
		return errChallengeGone
	}
	return err
}

// reapSignIns deletes what sign-ins leave behind once it's no use: expired pending
// sign-ins, emailed codes and authenticator apps never confirmed after a day, and
// expired CLI approvals and passkey ceremonies.
func reapSignIns(ctx context.Context, db querier) error {
	for _, q := range []string{
		`DELETE FROM pending_sign_ins WHERE expires_at < now()`,
		`DELETE FROM email_codes WHERE created_at < now() - interval '1 day'`,
		`DELETE FROM totp_devices WHERE confirmed_at IS NULL AND created_at < now() - interval '1 day'`,
		`DELETE FROM cli_approvals WHERE expires_at < now()`,
		`DELETE FROM passkey_ceremonies WHERE expires_at < now()`,
	} {
		if _, err := db.Exec(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// endPending removes the browser's pending sign-in, if any, and its cookie.
func (s *server) endPending(w http.ResponseWriter, r *http.Request) {
	if hash := requestPending(r); hash != "" {
		s.db.Exec(r.Context(), `DELETE FROM pending_sign_ins WHERE token_hash = $1`, hash)
	}
	if _, ok := requestCookie(r, pendingCookie); ok {
		clearCookie(w, r, pendingCookie)
	}
}
