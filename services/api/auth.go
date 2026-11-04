package main

// Authentication and authorization.
//
// People sign in with an email and password. The dashboard keeps a session cookie; the
// CLI and CI use API tokens (Authorization: Bearer tarmac_...). Only SHA-256 hashes of
// sessions and tokens are stored. Every request outside a few public routes needs one,
// acts in one workspace (X-Tarmac-Workspace header or the dashboard's workspace cookie;
// otherwise the user's first), and is limited by the user's role there:
//
//	viewer < developer < admin < owner
//
// Reads need viewer, changes need developer, and handlers ask for admin where it matters
// (approvals, protection, deleting environments and databases, restores, members).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/mail"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

type role int

const (
	roleViewer role = iota + 1
	roleDeveloper
	roleAdmin
	roleOwner
)

var roleNames = map[string]role{"viewer": roleViewer, "developer": roleDeveloper, "admin": roleAdmin, "owner": roleOwner}

func (r role) String() string {
	for name, v := range roleNames {
		if v == r {
			return name
		}
	}
	return "none"
}

const (
	sessionCookie   = "tarmac_session"
	workspaceCookie = "tarmac_workspace"
	sessionLifetime = 30 * 24 * time.Hour
	minPasswordLen  = 10
)

type User struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

type Workspace struct {
	ID        string    `json:"id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	Role      string    `json:"role,omitempty"` // the current user's
	CreatedAt time.Time `json:"created_at"`
}

// principal is who's making a request, and in which workspace.
type principal struct {
	User      User
	Workspace Workspace // empty for the few workspace-less routes
	Role      role
	Via       string // cli, dashboard, api
	TokenID   string // API token used, if any
}

type ctxKey int

const (
	principalKey ctxKey = iota
	systemWorkspaceKey
	auditKey
)

func principalFrom(ctx context.Context) (principal, bool) {
	p, ok := ctx.Value(principalKey).(principal)
	return p, ok
}

// withWorkspace lets background work (the reaper, the scheduler) act in a workspace.
func withWorkspace(ctx context.Context, wsID string) context.Context {
	return context.WithValue(ctx, systemWorkspaceKey, wsID)
}

// wsFrom is the workspace a request or background task acts in.
func wsFrom(ctx context.Context) string {
	if p, ok := principalFrom(ctx); ok && p.Workspace.ID != "" {
		return p.Workspace.ID
	}
	id, _ := ctx.Value(systemWorkspaceKey).(string)
	return id
}

// visible hides resources of other workspaces from a signed-in user (as not found, so
// their existence doesn't leak). Background work, with no principal, sees everything.
func visible(ctx context.Context, workspaceID string) error {
	if p, ok := principalFrom(ctx); ok && p.Workspace.ID != workspaceID {
		return errNotFound
	}
	return nil
}

// need fails unless the caller has at least role min in the current workspace.
func need(ctx context.Context, min role) error {
	p, ok := principalFrom(ctx)
	if !ok {
		return nil // background work
	}
	if p.Role < min {
		return &apiError{http.StatusForbidden, fmt.Sprintf("this needs the %s role; you're %s in %s", min, p.Role, p.Workspace.Slug)}
	}
	return nil
}

// --- secrets

func newSecret(prefix string) (plain, hash string) {
	b := make([]byte, 32)
	rand.Read(b)
	plain = prefix + base64.RawURLEncoding.EncodeToString(b)
	return plain, hashSecret(plain)
}

func hashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// dummyHash keeps login timing the same for unknown emails.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("not a real password"), 12)

// validEmail accepts a bare address (no display name), so it's safe in mail headers.
func validEmail(email string) bool {
	a, err := mail.ParseAddress(email)
	return err == nil && a.Address == email
}

func checkCredentials(email, password string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if !validEmail(email) {
		return "", badRequestf("%q isn't an email address", email)
	}
	if len(password) < minPasswordLen {
		return "", badRequestf("passwords are at least %d characters", minPasswordLen)
	}
	return email, nil
}

// --- store

// createUser makes an account. An empty password makes one without a password (signed
// up through GitHub); it can get one through a password reset.
func (s *server) createUser(ctx context.Context, email, name, password string) (User, error) {
	var hash *string
	if password != "" {
		b, err := bcrypt.GenerateFromPassword([]byte(password), 12)
		if err != nil {
			return User{}, err
		}
		h := string(b)
		hash = &h
	}
	u := User{ID: "usr_" + newID(), Email: email, Name: name}
	tag, err := s.db.Exec(ctx, `INSERT INTO users (id, email, name, password_hash) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
		u.ID, email, name, hash)
	if err == nil && tag.RowsAffected() == 0 {
		err = errExists
	}
	return u, err
}

// authenticateUser checks a password. Unknown emails and wrong passwords fail the same way.
func (s *server) authenticateUser(ctx context.Context, email, password string) (User, error) {
	var u User
	var hash string
	err := s.db.QueryRow(ctx, `SELECT id, email, name, created_at, COALESCE(password_hash, '') FROM users WHERE email = $1`,
		strings.ToLower(strings.TrimSpace(email))).Scan(&u.ID, &u.Email, &u.Name, &u.CreatedAt, &hash)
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

var errBadLogin = &apiError{http.StatusUnauthorized, "wrong email or password"}

func (s *server) createSession(ctx context.Context, userID string) (string, error) {
	token, hash := newSecret("tms_")
	_, err := s.db.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		hash, userID, time.Now().Add(sessionLifetime))
	return token, err
}

func (s *server) createAPIToken(ctx context.Context, userID, name string) (id, token string, err error) {
	token, hash := newSecret("tarmac_")
	id = "tok_" + newID()
	_, err = s.db.Exec(ctx, `INSERT INTO api_tokens (id, user_id, name, token_hash) VALUES ($1, $2, $3, $4)`, id, userID, name, hash)
	return id, token, err
}

// userForRequest finds the user behind a bearer token or session cookie.
func (s *server) userForRequest(r *http.Request) (User, string, string, error) {
	var u User
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		var tokenID string
		err := s.db.QueryRow(r.Context(),
			`UPDATE api_tokens t SET last_used_at = now() FROM users u
			 WHERE t.token_hash = $1 AND u.id = t.user_id RETURNING u.id, u.email, u.name, u.created_at, t.id`,
			hashSecret(strings.TrimPrefix(auth, "Bearer "))).Scan(&u.ID, &u.Email, &u.Name, &u.CreatedAt, &tokenID)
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
		`SELECT u.id, u.email, u.name, u.created_at FROM sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = $1 AND s.expires_at > now()`, hashSecret(c.Value)).Scan(&u.ID, &u.Email, &u.Name, &u.CreatedAt)
	return u, "dashboard", "", notFound(err)
}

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

// --- middleware

// Routes anyone may call.
var publicRoutes = map[string]bool{
	"GET /healthz": true, "POST /v1/auth/signup": true, "POST /v1/auth/login": true,
	"POST /v1/auth/password/forgot": true, "POST /v1/auth/password/reset": true,
	"GET /login": true, "POST /login": true, "GET /signup": true, "POST /signup": true, "GET /invite/{token}": true,
	"GET /forgot": true, "POST /forgot": true, "GET /reset/{token}": true, "POST /reset/{token}": true,
	"POST /webhooks/github": true, "GET /login/github": true, "GET /github/callback": true,
	"POST /v1/auth/github/device": true, "POST /v1/auth/github/device/poll": true, "GET /assets/live.js": true,
}

// Routes for a signed-in user that don't act in a workspace.
var userRoutes = map[string]bool{
	"GET /v1/me": true, "PATCH /v1/me": true, "POST /v1/me/password": true, "POST /v1/auth/logout": true, "GET /v1/workspaces": true, "POST /v1/workspaces": true,
	"POST /v1/invitations/accept": true, "GET /v1/tokens": true, "POST /v1/tokens": true, "DELETE /v1/tokens/{id}": true,
	"POST /invite/{token}": true, "POST /logout": true, "GET /workspaces/new": true, "POST /workspaces/new": true,
	"POST /workspace/switch": true, "POST /account/profile": true, "POST /account/password": true,
	"POST /account/tokens": true, "POST /account/tokens/{id}/revoke": true,
}

// protect wraps a route's handler with authentication, workspace selection and the
// default role check: viewer to read, developer to change anything.
func (s *server) protect(pattern string, h http.HandlerFunc) http.HandlerFunc {
	if publicRoutes[pattern] {
		return h
	}
	dashboard := !strings.HasPrefix(strings.SplitN(pattern, " ", 2)[1], "/v1/")
	return func(w http.ResponseWriter, r *http.Request) {
		user, via, tokenID, err := s.userForRequest(r)
		if errors.Is(err, errNotFound) {
			if dashboard {
				http.Redirect(w, r, "/login?next="+r.URL.RequestURI(), http.StatusSeeOther)
			} else {
				writeErr(w, &apiError{http.StatusUnauthorized, "sign in first: tarmac login (or set TARMAC_TOKEN)"})
			}
			return
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		p := principal{User: user, Via: via, TokenID: tokenID}
		if !userRoutes[pattern] {
			workspaces, err := s.workspacesFor(r.Context(), user.ID)
			if err != nil {
				writeErr(w, err)
				return
			}
			want := r.Header.Get("X-Tarmac-Workspace")
			fromCookie := false
			if c, err := r.Cookie(workspaceCookie); want == "" && err == nil {
				want, fromCookie = c.Value, true
			}
			for _, ws := range workspaces {
				if ws.Slug == want {
					p.Workspace, p.Role = ws, roleNames[ws.Role]
				}
			}
			// No choice, or a stale dashboard cookie: use the first workspace.
			if p.Workspace.ID == "" && (want == "" || fromCookie) && len(workspaces) > 0 {
				p.Workspace, p.Role = workspaces[0], roleNames[workspaces[0].Role]
			}
			if p.Workspace.ID == "" {
				if dashboard && len(workspaces) == 0 {
					http.Redirect(w, r, "/workspaces/new", http.StatusSeeOther)
					return
				}
				writeErr(w, &apiError{http.StatusForbidden, fmt.Sprintf("you're not a member of workspace %q (tarmac workspace list)", want)})
				return
			}
			min := roleDeveloper
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				min = roleViewer
			}
			if p.Role < min {
				if min > roleViewer { // denied changes are audited; denied reads aren't logged
					s.writeAudit(r, user, p.Workspace.ID, via, auditAction(pattern), auditTarget(pattern, r), http.StatusForbidden, nil)
				}
				writeErr(w, &apiError{http.StatusForbidden, fmt.Sprintf("this needs the %s role; you're %s in %s", min, p.Role, p.Workspace.Slug)})
				return
			}
		}
		h(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	}
}

// --- login rate limiting: 10 failures per email and IP in 10 minutes

type loginLimiter struct {
	mu    sync.Mutex
	fails map[string][]time.Time
}

func (l *loginLimiter) key(r *http.Request, email string) string {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	return ip + "|" + strings.ToLower(email)
}

func (l *loginLimiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	recent := l.fails[key][:0]
	for _, t := range l.fails[key] {
		if time.Since(t) < 10*time.Minute {
			recent = append(recent, t)
		}
	}
	l.fails[key] = recent
	return len(recent) >= 10
}

func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails[key] = append(l.fails[key], time.Now())
}

// --- account handlers

// signup creates a user. The very first user owns the built-in default workspace (and
// the projects already in it); later ones join a workspace through an invitation, or
// get a new workspace of their own. TARMAC_SIGNUP=invite allows only invited signups.
func (s *server) signup(ctx context.Context, email, name, password, invite string) (User, error) {
	email, err := checkCredentials(email, password)
	if err != nil {
		return User{}, err
	}
	var users int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&users); err != nil {
		return User{}, err
	}
	if users > 0 && invite == "" && os.Getenv("TARMAC_SIGNUP") == "invite" {
		return User{}, &apiError{http.StatusForbidden, "signups are by invitation only"}
	}
	if name == "" {
		name = strings.SplitN(email, "@", 2)[0]
	}
	u, err := s.createUser(ctx, email, name, password)
	if errors.Is(err, errExists) {
		return u, conflictf("%s already has an account; sign in instead", email)
	}
	if err != nil {
		return u, err
	}
	return u, s.placeNewUser(ctx, u, users == 0, invite)
}

// placeNewUser gives a new account its first workspace: the built-in one for the very
// first account, the inviting one, or a new one of its own.
func (s *server) placeNewUser(ctx context.Context, u User, first bool, invite string) error {
	var err error
	switch {
	case first:
		_, err = s.db.Exec(ctx, `INSERT INTO memberships (workspace_id, user_id, role) VALUES ('ws_default', $1, 'owner')`, u.ID)
	case invite != "":
		_, err = s.acceptInvitation(ctx, u, invite)
	default:
		_, err = s.createWorkspace(ctx, u, u.Name+"'s workspace")
	}
	return err
}

func (s *server) handleSignup(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Name, Password, Invite string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, err := s.signup(r.Context(), req.Email, req.Name, req.Password, req.Invite)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.signup", u.Email, http.StatusCreated, nil)
	s.respondWithToken(w, r, u, "tarmac CLI", http.StatusCreated)
}

// handleLogin exchanges an email and password for an API token.
func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Password, TokenName string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	key := s.logins.key(r, req.Email)
	if s.logins.blocked(key) {
		writeErr(w, &apiError{http.StatusTooManyRequests, "too many failed sign-ins; try again in a few minutes"})
		return
	}
	u, err := s.authenticateUser(r.Context(), req.Email, req.Password)
	if err != nil {
		s.logins.fail(key)
		s.auditAs(r, User{Email: strings.ToLower(req.Email)}, "", "account.login", req.Email, http.StatusUnauthorized, nil)
		writeErr(w, err)
		return
	}
	if req.TokenName == "" {
		req.TokenName = "tarmac CLI"
	}
	s.auditAs(r, u, "", "account.login", u.Email, http.StatusOK, map[string]any{"token": req.TokenName})
	s.respondWithToken(w, r, u, req.TokenName, http.StatusOK)
}

func (s *server) respondWithToken(w http.ResponseWriter, r *http.Request, u User, tokenName string, status int) {
	_, token, err := s.createAPIToken(r.Context(), u.ID, tokenName)
	if err != nil {
		writeErr(w, err)
		return
	}
	workspaces, err := s.workspacesFor(r.Context(), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, status, map[string]any{"token": token, "user": u, "workspaces": workspaces})
}

// handleLogout revokes the token or session the request used.
func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if p.TokenID != "" {
		s.db.Exec(r.Context(), `DELETE FROM api_tokens WHERE id = $1`, p.TokenID)
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.db.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = $1`, hashSecret(c.Value))
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	workspaces, err := s.workspacesFor(r.Context(), p.User.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": p.User, "workspaces": workspaces})
}

type APIToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Current    bool       `json:"current,omitempty"`
}

func (s *server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	rows, err := s.db.Query(r.Context(), `SELECT id, name, created_at, last_used_at FROM api_tokens WHERE user_id = $1 ORDER BY created_at`, p.User.ID)
	var tokens []APIToken
	if err == nil {
		tokens, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (APIToken, error) {
			var t APIToken
			err := row.Scan(&t.ID, &t.Name, &t.CreatedAt, &t.LastUsedAt)
			t.Current = t.ID == p.TokenID
			return t, err
		})
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tokens)
}

// handleCreateToken makes a token for CI and the like; the plaintext is returned once.
func (s *server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name = strings.TrimSpace(req.Name); req.Name == "" {
		writeErr(w, badRequestf("name the token, e.g. github-actions"))
		return
	}
	p, _ := principalFrom(r.Context())
	id, token, err := s.createAPIToken(r.Context(), p.User.ID, req.Name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id, "name": req.Name, "token": token})
}

func (s *server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	tag, err := s.db.Exec(r.Context(), `DELETE FROM api_tokens WHERE id = $1 AND user_id = $2`, r.PathValue("id"), p.User.ID)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFoundf("you have no token %s", r.PathValue("id"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
