// Postgres storage for authentication: accounts, password checks, sessions, API
// tokens, and finding the user behind a request.

package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// newAccount is an account to make.
type newAccount struct {
	Email, Name string
	Password    string // empty makes one without a password (signed up through GitHub)
	Verified    bool   // the email is already proved (GitHub's verified primary email, or the first account)
	// CreatesWorkspaces lets the account create workspaces of its own when signups are by
	// invitation only: the first account, and anyone who signed up uninvited.
	CreatesWorkspaces bool
}

// createUser makes an account, stored with its mailbox (mailboxKey). An unconfirmed
// password account is refused (errMailboxSignups) once its mailbox got signupsPerMailbox
// of them in signupWindow: counted and inserted under the mailbox's lock, so parallel
// sign-ups can't all slip under. One without a password can get one through a password
// reset.
func (s *server) createUser(ctx context.Context, a newAccount) (User, error) {
	var hash *string
	if a.Password != "" {
		h, err := hashPassword(ctx, a.Password)
		if err != nil {
			return User{}, err
		}
		hash = &h
	}
	u := User{ID: "usr_" + newID(), Email: a.Email, Name: a.Name, EmailVerified: a.Verified, CreatedAt: time.Now().UTC()}
	// An unconfirmed password signup may not be its address's owner's (recoverAccount).
	recoverable := !a.Verified && hash != nil
	mailbox := mailboxKey(a.Email)
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if recoverable {
			if err := lockMailKeys(ctx, tx, "signup:"+mailbox); err != nil {
				return err
			}
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE mailbox = $1 AND NOT email_verified AND password_hash IS NOT NULL
				AND created_at > now() - $2::interval`, mailbox, signupWindow).Scan(&n); err != nil {
				return err
			}
			if n >= signupsPerMailbox {
				return errMailboxSignups
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO users (id, email, name, password_hash, email_verified, creates_workspaces, created_at, recoverable, mailbox)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT DO NOTHING`, u.ID, a.Email, a.Name, hash, a.Verified, a.CreatesWorkspaces, u.CreatedAt, recoverable, mailbox)
		if err == nil && tag.RowsAffected() == 0 {
			err = errExists
		}
		return err
	})
	return u, err
}

// userByEmail finds the account with this email (lowercased); errNotFound if none.
func (s *server) userByEmail(ctx context.Context, email string) (User, error) {
	var u User
	err := s.db.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE email = $1`, strings.ToLower(strings.TrimSpace(email))).Scan(scanUser(&u)...)
	return u, notFound(err)
}

// errMailboxSignups refuses another unconfirmed account for an inbox that has a few.
var errMailboxSignups = &apiError{http.StatusTooManyRequests, "a few accounts were just made with this email; confirm one, or try again in an hour"}

// authenticateUser checks a password. Unknown emails, accounts without a password and
// wrong passwords fail the same way (errBadLogin), after a bcrypt comparison either
// way, so timing doesn't tell them apart. Attempts on one email from the client at ip,
// and on it in all, are limited (authLimits) before anything is looked up or hashed;
// from loopback, failures are counted after.
func (s *server) authenticateUser(ctx context.Context, email, password, ip string) (User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if err := s.authLimits.login(email, ip); err != nil {
		return User{}, err
	}
	var u User
	var hash string
	err := s.db.QueryRow(ctx, `SELECT `+userColumns+`, COALESCE(password_hash, '') FROM users WHERE email = $1`,
		email).Scan(append(scanUser(&u), &hash)...)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && hash == "") { // no account, or one without a password
		if _, err := passwordMatches(ctx, string(dummyHash), password); err != nil {
			return User{}, err
		}
		return User{}, s.authLimits.failed(email, ip, errBadLogin)
	}
	if err != nil {
		return u, err
	}
	match, err := passwordMatches(ctx, hash, password)
	if err != nil {
		return User{}, err
	}
	if !match {
		return u, s.authLimits.failed(email, ip, errBadLogin)
	}
	return u, nil
}

// errBadLogin is the one answer to a failed sign-in, whatever failed.
var errBadLogin = &apiError{http.StatusUnauthorized, "wrong email or password"}

// createSession starts a dashboard session for u, bound to scope (sessionScope) and
// lasting sessionLifetime, and returns its secret token (only the hash of the bound
// token is stored). It's refused (errCredentialsChanged) if u was signed out everywhere
// since it was read.
func (s *server) createSession(ctx context.Context, u User, scope string) (string, error) {
	token, _ := newSecret("tms_")
	return token, insertSession(ctx, s.db, u, hashSecret(boundSession(scope, token)), time.Now().Add(sessionLifetime))
}

// createAPIToken makes a named API token for u, with g's scope and expiry, and returns
// its ID and secret (only its hash is stored). It's refused (errCredentialsChanged) if u
// was signed out everywhere since it was read.
func (s *server) createAPIToken(ctx context.Context, u User, name string, g tokenGrant) (id, token string, err error) {
	token, hash := newSecret("tarmac_")
	id = "tok_" + newID()
	return id, token, insertAPIToken(ctx, s.db, u, newToken{ID: id, Name: name, Hash: hash, Scope: g.Scope, Expires: g.Expires, VerifiedAt: g.VerifiedAt})
}

// credential is what a request was signed in with: its user, how they came in (api, cli
// or dashboard), the API token (its ID) or dashboard session (its hash) used, what it
// may do, when it expires, and when its user last proved both factors for it (zero if
// never). Pending marks a browser's sign-in still waiting for its second factor
// (pending_signin.go), PendingHash being its hash: it acts on nothing but the
// second-factor pages (pendingRoutes).
type credential struct {
	User        User
	Via         string
	TokenID     string
	Session     string
	Scope       tokenScope
	Expires     time.Time
	VerifiedAt  time.Time
	Pending     bool
	PendingHash string
}

// credentialFor finds the credential a request was signed in with: a bearer token, else
// the session cookie, else a sign-in waiting for its second factor. A missing, unknown
// or expired one is errNotFound. A token's use is recorded.
func (s *server) credentialFor(r *http.Request) (credential, error) {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return s.tokenCredential(r, strings.TrimPrefix(auth, "Bearer "))
	}
	c, err := s.sessionCredential(r)
	if errors.Is(err, errNotFound) {
		return s.pendingCredential(r)
	}
	return c, err
}

// The statements that find a credential: an unexpired API token by its hash (recording
// its use), and an unexpired dashboard session by its hash.
const (
	tokenCredentialSQL = `UPDATE api_tokens t SET last_used_at = now() FROM users u
		WHERE t.token_hash = $1 AND t.expires_at > now() AND u.id = t.user_id
		RETURNING ` + userColumnsU + `, t.id, t.scope, t.expires_at, t.verified_at`
	sessionCredentialSQL = `SELECT ` + userColumnsU + `, s.expires_at, s.verified_at FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > now()`
)

// tokenCredential finds the API token whose secret this is.
func (s *server) tokenCredential(r *http.Request, secret string) (credential, error) {
	var c credential
	var verified *time.Time
	err := s.db.QueryRow(r.Context(), tokenCredentialSQL, hashSecret(secret)).
		Scan(append(scanUser(&c.User), &c.TokenID, &c.Scope, &c.Expires, &verified)...)
	if verified != nil {
		c.VerifiedAt = *verified
	}
	c.Via = "api"
	if strings.HasPrefix(r.UserAgent(), "tarmac-cli") {
		c.Via = "cli"
	}
	return c, notFound(err)
}

// sessionCredential finds the dashboard session in the request's cookie, ignoring any
// bearer token.
func (s *server) sessionCredential(r *http.Request) (credential, error) {
	var c credential
	token := requestSession(r)
	if token == "" {
		return c, errNotFound
	}
	c.Via, c.Scope, c.Session = "dashboard", scopeFull, hashSecret(token)
	err := s.db.QueryRow(r.Context(), sessionCredentialSQL, c.Session).Scan(append(scanUser(&c.User), &c.Expires, &c.VerifiedAt)...)
	return c, notFound(err)
}

// publicUser finds who a request to a public route (one protect doesn't check) is
// signed in as, for the route to act for them. A dashboard route takes only the session
// cookie: a page a browser is sent to never acts for a bearer token, whose scope and
// lifetime no page checks. An API route takes a session or a full token, never a
// read-only one. Anything else is errNotFound, as if no one were signed in.
func (s *server) publicUser(r *http.Request, dashboard bool) (User, error) {
	find := s.credentialFor
	if dashboard {
		find = s.sessionCredential
	}
	c, err := find(r)
	if err != nil {
		return User{}, err
	}
	if !actsOnPublicRoute(c, dashboard) {
		return User{}, errNotFound
	}
	return c.User, nil
}

// actsOnPublicRoute reports whether credential c may act for its user on a public
// route: a dashboard one only for a session, an API one for anything but a read-only
// token.
func actsOnPublicRoute(c credential, dashboard bool) bool {
	if dashboard {
		return c.Session != "" && c.TokenID == ""
	}
	return c.Scope == scopeFull
}

// The columns a User is read from, in scanUser's order: from users, and from users
// aliased u.
const (
	userColumns  = `id, email, name, email_verified, created_at, credentials_epoch`
	userColumnsU = `u.id, u.email, u.name, u.email_verified, u.created_at, u.credentials_epoch`
)

// scanUser is where to scan userColumns into.
func scanUser(u *User) []any {
	return []any{&u.ID, &u.Email, &u.Name, &u.EmailVerified, &u.CreatedAt, &u.Epoch}
}

// workspacesFor lists the workspaces a user is a member of, oldest first, with their
// role in each; never a suspended one (suspend.go).
func (s *server) workspacesFor(ctx context.Context, userID string) ([]Workspace, error) {
	rows, err := s.db.Query(ctx,
		`SELECT w.id, w.slug, w.name, m.role, w.created_at FROM memberships m JOIN workspaces w ON w.id = m.workspace_id
		 WHERE m.user_id = $1 AND w.suspended_at IS NULL ORDER BY w.created_at`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Workspace, error) {
		var w Workspace
		return w, row.Scan(&w.ID, &w.Slug, &w.Name, &w.Role, &w.CreatedAt)
	})
}
