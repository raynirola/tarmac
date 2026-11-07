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
	"golang.org/x/crypto/bcrypt"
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

// createUser makes an account. One without a password can get one through a password
// reset.
func (s *server) createUser(ctx context.Context, a newAccount) (User, error) {
	var hash *string
	if a.Password != "" {
		b, err := bcrypt.GenerateFromPassword([]byte(a.Password), 12)
		if err != nil {
			return User{}, err
		}
		h := string(b)
		hash = &h
	}
	u := User{ID: "usr_" + newID(), Email: a.Email, Name: a.Name, EmailVerified: a.Verified, CreatedAt: time.Now().UTC()}
	tag, err := s.db.Exec(ctx, `INSERT INTO users (id, email, name, password_hash, email_verified, creates_workspaces, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`, u.ID, a.Email, a.Name, hash, a.Verified, a.CreatesWorkspaces, u.CreatedAt)
	if err == nil && tag.RowsAffected() == 0 {
		err = errExists
	}
	return u, err
}

// authenticateUser checks a password. Unknown emails, accounts without a password and
// wrong passwords fail the same way (errBadLogin), after a bcrypt comparison either
// way, so timing doesn't tell them apart.
func (s *server) authenticateUser(ctx context.Context, email, password string) (User, error) {
	var u User
	var hash string
	err := s.db.QueryRow(ctx, `SELECT `+userColumns+`, COALESCE(password_hash, '') FROM users WHERE email = $1`,
		strings.ToLower(strings.TrimSpace(email))).Scan(&u.ID, &u.Email, &u.Name, &u.EmailVerified, &u.CreatedAt, &hash)
	if errors.Is(err, pgx.ErrNoRows) || hash == "" { // no account, or one without a password
		bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return User{}, errBadLogin
	}
	if errors.Is(err, pgx.ErrNoRows) {
		bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return u, errBadLogin
	}
	if err != nil {
		return u, err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return u, errBadLogin
	}
	return u, nil
}

// errBadLogin is the one answer to a failed sign-in, whatever failed.
var errBadLogin = &apiError{http.StatusUnauthorized, "wrong email or password"}

// createSession starts a dashboard session for a user, lasting sessionLifetime, and
// returns its secret token (only its hash is stored).
func (s *server) createSession(ctx context.Context, userID string) (string, error) {
	token, hash := newSecret("tms_")
	_, err := s.db.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		hash, userID, time.Now().Add(sessionLifetime))
	return token, err
}

// createAPIToken makes a named API token for a user and returns its ID and secret
// (only its hash is stored).
func (s *server) createAPIToken(ctx context.Context, userID, name string) (id, token string, err error) {
	token, hash := newSecret("tarmac_")
	id = "tok_" + newID()
	_, err = s.db.Exec(ctx, `INSERT INTO api_tokens (id, user_id, name, token_hash) VALUES ($1, $2, $3, $4)`, id, userID, name, hash)
	return id, token, err
}

// userForRequest finds the user behind a bearer token or session cookie, and says how
// they came in (api, cli or dashboard) and which token they used. A missing, unknown
// or expired credential is errNotFound. A token's use is recorded.
func (s *server) userForRequest(r *http.Request) (User, string, string, error) {
	var u User
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		var tokenID string
		err := s.db.QueryRow(r.Context(),
			`UPDATE api_tokens t SET last_used_at = now() FROM users u
			 WHERE t.token_hash = $1 AND u.id = t.user_id RETURNING `+userColumnsU+`, t.id`,
			hashSecret(strings.TrimPrefix(auth, "Bearer "))).Scan(&u.ID, &u.Email, &u.Name, &u.EmailVerified, &u.CreatedAt, &tokenID)
		via := "api"
		if strings.HasPrefix(r.UserAgent(), "tarmac-cli") {
			via = "cli"
		}
		return u, via, tokenID, notFound(err)
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return u, "", "", errNotFound
	}
	err = s.db.QueryRow(r.Context(),
		`SELECT `+userColumnsU+` FROM sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = $1 AND s.expires_at > now()`, hashSecret(c.Value)).Scan(scanUser(&u)...)
	return u, "dashboard", "", notFound(err)
}

// The columns a User is read from, in scanUser's order: from users, and from users
// aliased u.
const (
	userColumns  = `id, email, name, email_verified, created_at`
	userColumnsU = `u.id, u.email, u.name, u.email_verified, u.created_at`
)

// scanUser is where to scan userColumns into.
func scanUser(u *User) []any {
	return []any{&u.ID, &u.Email, &u.Name, &u.EmailVerified, &u.CreatedAt}
}

// workspacesFor lists the workspaces a user is a member of, oldest first, with their
// role in each.
func (s *server) workspacesFor(ctx context.Context, userID string) ([]Workspace, error) {
	rows, err := s.db.Query(ctx,
		`SELECT w.id, w.slug, w.name, m.role, w.created_at FROM memberships m JOIN workspaces w ON w.id = m.workspace_id
		 WHERE m.user_id = $1 ORDER BY w.created_at`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Workspace, error) {
		var w Workspace
		return w, row.Scan(&w.ID, &w.Slug, &w.Name, &w.Role, &w.CreatedAt)
	})
}
