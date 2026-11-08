// Authentication and authorization.
//
// People sign in with an email and password (or GitHub), then a second factor
// (second_factor.go), or with a passkey alone. The dashboard keeps a session cookie; the
// CLI and CI use API tokens (Authorization: Bearer tarmac_...). Only SHA-256 hashes of
// sessions and tokens are stored; tokens expire and may be read-only (tokens.go), and
// open streams and shells are rechecked while they last (live.go). Every request outside
// a few public routes needs one, acts in one workspace (X-Tarmac-Workspace header or the dashboard's workspace cookie;
// otherwise the user's first), and is limited by the user's role there:
//
//	viewer < developer < admin < owner
//
// Reads need viewer, changes need developer, and handlers ask for admin where it matters
// (approvals, protection, deleting environments and databases, restores, members).
//
// This file holds roles, the request's principal and secrets; storage is in
// auth_store.go, the middleware in auth_middleware.go and the handlers in
// auth_handlers.go.

package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// role is a member's role in a workspace; a higher role can do everything a lower one
// can.
type role int

// The roles, lowest first.
const (
	roleViewer role = iota + 1
	roleDeveloper
	roleAdmin
	roleOwner
)

// roleNames maps role names, as stored and as people write them, to roles.
var roleNames = map[string]role{"viewer": roleViewer, "developer": roleDeveloper, "admin": roleAdmin, "owner": roleOwner}

// String is the role's name, or "none" for the zero role.
func (r role) String() string {
	for name, v := range roleNames {
		if v == r {
			return name
		}
	}
	return "none"
}

// Session and password settings: the dashboard's cookies, how long a session lasts
// and the shortest password accepted.
const (
	sessionCookie   = "tarmac_session"
	workspaceCookie = "tarmac_workspace"
	sessionLifetime = 30 * 24 * time.Hour
	minPasswordLen  = 10
)

// User is an account. EmailVerified is whether its owner has proved they control Email
// (a confirmation link, a password reset, or GitHub's verified primary email). Epoch is
// its credentials epoch when it was read (credentials.go).
type User struct {
	ID            string    `json:"id"`
	Email         string    `json:"email"`
	Name          string    `json:"name"`
	EmailVerified bool      `json:"email_verified"`
	CreatedAt     time.Time `json:"created_at"`
	Epoch         int64     `json:"-"`
}

// needVerified refuses what an account with an unconfirmed email may not do: accepting
// invitations, linking GitHub, inviting people and creating more workspaces.
func needVerified(u User) error {
	if !u.EmailVerified {
		return &apiError{http.StatusForbidden, "confirm your email address first: use the link we sent to " + u.Email + ", or ask for a new one"}
	}
	return nil
}

// Workspace is a workspace, with the current user's role in it when listed for them.
type Workspace struct {
	ID        string    `json:"id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	Role      string    `json:"role,omitempty"` // the current user's
	CreatedAt time.Time `json:"created_at"`
}

// principal is who's making a request, and in which workspace.
type principal struct {
	User        User
	Workspace   Workspace // empty for the few workspace-less routes
	Role        role
	Via         string     // cli, dashboard, api
	TokenID     string     // API token used, if any
	Session     string     // the dashboard session's hash, if one was used
	Scope       tokenScope // what the credential may do (tokens.go)
	Expires     time.Time  // when the credential expires
	VerifiedAt  time.Time  // when its user last proved both factors for it (needRecent)
	Pending     bool       // a sign-in waiting for its second factor (pending_signin.go)
	PendingHash string     // that sign-in's hash
}

// ctxKey keys the values this package keeps in a context.
type ctxKey int

// Context keys: the request's principal, the workspace background work acts in, and
// the request's audit entry (audit.go).
const (
	principalKey ctxKey = iota
	systemWorkspaceKey
	auditKey
)

// principalFrom is the principal of the request ctx belongs to; ok is false for
// background work.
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

// newSecret makes a random secret (32 bytes, base64url) after prefix, and the hash to
// store for it.
func newSecret(prefix string) (plain, hash string) {
	b := make([]byte, 32)
	rand.Read(b)
	plain = prefix + base64.RawURLEncoding.EncodeToString(b)
	return plain, hashSecret(plain)
}

// hashSecret is the stored form of a session, token or link secret: SHA-256, in hex.
func hashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// dummyHash keeps login timing the same for unknown emails.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("not a real password"), bcryptCost)

// validEmail accepts a bare address (no display name), so it's safe in mail headers,
// at a domain name: never a domain literal (a@[192.0.2.1]), which names a host rather
// than a domain anyone proved they hold.
func validEmail(email string) bool {
	a, err := mail.ParseAddress(email)
	return err == nil && a.Address == email && !strings.HasPrefix(email[strings.LastIndexByte(email, '@')+1:], "[")
}

// checkCredentials normalizes an email (trimmed, lowercased) and validates it and a new
// password, returning the email to store.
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
