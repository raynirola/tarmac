// API tokens: their scope (full, or read-only), their lifetime, and what a new one may
// be given. A token expires (TARMAC_TOKEN_DAYS after it's made, 90 by default, or
// sooner or later when asked, up to TARMAC_TOKEN_MAX_DAYS), and a token can only make
// tokens no broader and no longer-lived than itself. A read-only token acts as a viewer
// and can't change anything. Their storage is in auth_store.go and credentials.go; the
// handlers in auth_handlers.go and dashboard_auth.go.

package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// tokenScope is what an API token may do: everything its user may (full), or only read
// (read), as a viewer would.
type tokenScope string

// The scopes. Sessions are always full.
const (
	scopeFull tokenScope = "full"
	scopeRead tokenScope = "read"
)

// parseScope reads a scope as people write it: "", "full" or "read" ("read-only" too).
// Empty is "".
func parseScope(s string) (tokenScope, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return "", nil
	case "full":
		return scopeFull, nil
	case "read", "read-only", "readonly":
		return scopeRead, nil
	}
	return "", badRequestf("token scopes: full or read")
}

// covers reports whether a token of scope sc may make one of scope other.
func (sc tokenScope) covers(other tokenScope) bool {
	return sc == scopeFull || other == scopeRead
}

// capRole is the most a credential of scope sc acts as, given the user's role r: a
// read-only token is at most a viewer.
func (sc tokenScope) capRole(r role) role {
	if sc == scopeRead {
		return min(r, roleViewer)
	}
	return r
}

// readOnlyAllows reports whether a read-only token may make a request with method to
// route pattern: reads, and signing itself out.
func readOnlyAllows(method, pattern string) bool {
	return method == http.MethodGet || method == http.MethodHead || pattern == "POST /v1/auth/logout"
}

// errReadOnlyToken refuses a change made with a read-only token.
var errReadOnlyToken = &apiError{http.StatusForbidden, "this token is read-only; use a full token for changes"}

// tokenDays reads a number of days from environment variable key: fallback when unset,
// and when it isn't a whole number of at least 1.
func tokenDays(key string, fallback int) int {
	n, err := strconv.Atoi(env(key, strconv.Itoa(fallback)))
	if err != nil || n < 1 {
		return fallback
	}
	return n
}

// tokenLifetimes are how long a new token lasts unless asked otherwise
// (TARMAC_TOKEN_DAYS, default 90 days) and the most anyone may ask for
// (TARMAC_TOKEN_MAX_DAYS, default 365 days, never less than the default).
func tokenLifetimes() (def, most time.Duration) {
	d := tokenDays("TARMAC_TOKEN_DAYS", 90)
	m := max(tokenDays("TARMAC_TOKEN_MAX_DAYS", 365), d)
	return time.Duration(d) * 24 * time.Hour, time.Duration(m) * 24 * time.Hour
}

// tokenAsk is what a new token is asked to be: a scope ("" for the default) and a
// lifetime in days (0 for the default). SignIn says it's what a sign-in that proved
// both factors gets: it counts as a recent sign-in (needRecent) for a while. ProvedAt
// is, for a token made by approving a CLI sign-in in the browser, when the approver
// last proved both factors: it counts as a recent sign-in from then.
type tokenAsk struct {
	Scope    tokenScope
	Days     int
	SignIn   bool
	ProvedAt time.Time
}

// tokenGrant is the scope and expiry a new token gets, whether that expiry was brought
// forward from the default to the expiry of the token making it, and when its user
// proved both factors for it (nil unless it's a sign-in's).
type tokenGrant struct {
	Scope      tokenScope
	Expires    time.Time
	Capped     bool
	VerifiedAt *time.Time
}

// grantToken decides a new token's scope and expiry, for a caller signed in with p, at
// now, with the default and most lifetimes def and most. A session may ask for any
// scope and up to most. A token may ask for nothing broader than its own scope, and
// nothing that outlives it: by default the new one gets the token's scope and, when the
// default would outlive it, the token's expiry.
func grantToken(p principal, ask tokenAsk, now time.Time, def, most time.Duration) (tokenGrant, error) {
	g := tokenGrant{Scope: ask.Scope, Expires: now.Add(def)}
	switch {
	case p.TokenID != "": // a token's tokens are never a sign-in
	case ask.SignIn:
		g.VerifiedAt = &now
	case !ask.ProvedAt.IsZero():
		g.VerifiedAt = &ask.ProvedAt
	}
	if ask.Days < 0 || time.Duration(ask.Days)*24*time.Hour > most {
		return g, badRequestf("tokens last 1 to %d days", int(most.Hours()/24))
	}
	if ask.Days > 0 {
		g.Expires = now.Add(time.Duration(ask.Days) * 24 * time.Hour)
	}
	if p.TokenID == "" { // a session, or a password sign-in
		if g.Scope == "" {
			g.Scope = scopeFull
		}
		return g, nil
	}
	if g.Scope == "" {
		g.Scope = p.Scope
	}
	if !p.Scope.covers(g.Scope) {
		return g, &apiError{http.StatusForbidden, "a read-only token can't make a full one"}
	}
	if g.Expires.After(p.Expires) {
		if ask.Days > 0 {
			return g, &apiError{http.StatusForbidden, fmt.Sprintf("a token can't make one that outlives it; this one expires %s. "+
				"Make longer-lived tokens in the dashboard", p.Expires.UTC().Format("Jan 2, 2006"))}
		}
		g.Expires, g.Capped = p.Expires, true
	}
	return g, nil
}

// APIToken is an API token as its owner sees it: never its secret.
type APIToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Scope      tokenScope `json:"scope"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Current    bool       `json:"current,omitempty"`
	// ExpiryCapped, only on a new token, says it expires sooner than the default
	// because it can't outlive the token that made it.
	ExpiryCapped bool `json:"expiry_capped,omitempty"`
}

// listTokens lists a user's API tokens that haven't expired, oldest first, marking
// current (a token's ID) as the one in use.
func (s *server) listTokens(ctx context.Context, userID, current string) ([]APIToken, error) {
	rows, err := s.db.Query(ctx, `SELECT id, name, scope, created_at, expires_at, last_used_at FROM api_tokens
		WHERE user_id = $1 AND expires_at > now() ORDER BY created_at`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (APIToken, error) {
		var t APIToken
		err := row.Scan(&t.ID, &t.Name, &t.Scope, &t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt)
		t.Current = t.ID == current
		return t, err
	})
}

// newTokenFor makes an API token named name for the caller signed in with p, as ask
// asks (grantToken), and returns it and its secret.
func (s *server) newTokenFor(ctx context.Context, p principal, name string, ask tokenAsk) (APIToken, string, error) {
	def, most := tokenLifetimes()
	g, err := grantToken(p, ask, time.Now(), def, most)
	if err != nil {
		return APIToken{}, "", err
	}
	id, secret, err := s.createAPIToken(ctx, p.User, name, g)
	return APIToken{ID: id, Name: name, Scope: g.Scope, CreatedAt: time.Now().UTC(), ExpiresAt: g.Expires.UTC(), ExpiryCapped: g.Capped}, secret, err
}

// revokeToken deletes one of a user's API tokens, and closes what it holds open. It's
// errNotFound if the user has no such token.
func (s *server) revokeToken(ctx context.Context, userID, id string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM api_tokens WHERE id = $1 AND user_id = $2`, id, userID)
	if err == nil && tag.RowsAffected() == 0 {
		return notFoundf("you have no token %s", id)
	}
	s.revoked(userID)
	return err
}
