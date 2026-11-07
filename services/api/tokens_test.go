// Tests for API token scopes and lifetimes: what a new token is given, and what a
// read-only token may do.

package main

import (
	"net/http"
	"testing"
	"time"
)

// TestGrantTokenFromSession checks a token made from a session or a sign-in: full by
// default, the default lifetime unless asked, and nothing past the most.
func TestGrantTokenFromSession(t *testing.T) {
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	def, most := 90*24*time.Hour, 365*24*time.Hour
	session := principal{User: User{ID: "usr_1"}, Session: "hash", Scope: scopeFull}
	g, err := grantToken(session, tokenAsk{}, now, def, most)
	if err != nil || g.Scope != scopeFull || !g.Expires.Equal(now.Add(def)) || g.Capped {
		t.Errorf("default: %+v, %v", g, err)
	}
	g, err = grantToken(session, tokenAsk{Scope: scopeRead, Days: 7}, now, def, most)
	if err != nil || g.Scope != scopeRead || !g.Expires.Equal(now.Add(7*24*time.Hour)) {
		t.Errorf("read-only for 7 days: %+v, %v", g, err)
	}
	for _, days := range []int{-1, 366} {
		if _, err := grantToken(session, tokenAsk{Days: days}, now, def, most); err == nil {
			t.Errorf("%d days was allowed", days)
		}
	}
}

// TestGrantTokenFromToken checks that a token can't make a broader or longer-lived one:
// by default the new one takes its scope and, if need be, its expiry.
func TestGrantTokenFromToken(t *testing.T) {
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	def, most := 90*24*time.Hour, 365*24*time.Hour
	expires := now.Add(30 * 24 * time.Hour)
	full := principal{User: User{ID: "usr_1"}, TokenID: "tok_1", Scope: scopeFull, Expires: expires}
	read := full
	read.Scope = scopeRead

	g, err := grantToken(full, tokenAsk{}, now, def, most)
	if err != nil || g.Scope != scopeFull || !g.Expires.Equal(expires) || !g.Capped {
		t.Errorf("default from a 30-day token: %+v, %v (want its expiry, capped)", g, err)
	}
	if g, err := grantToken(full, tokenAsk{Days: 10, Scope: scopeRead}, now, def, most); err != nil || g.Scope != scopeRead || g.Capped {
		t.Errorf("narrower and shorter: %+v, %v", g, err)
	}
	if _, err := grantToken(full, tokenAsk{Days: 31}, now, def, most); err == nil {
		t.Error("a token made one that outlives it")
	}
	g, err = grantToken(read, tokenAsk{}, now, def, most)
	if err != nil || g.Scope != scopeRead {
		t.Errorf("default from a read-only token: %+v, %v (want read)", g, err)
	}
	if _, err := grantToken(read, tokenAsk{Scope: scopeFull}, now, def, most); err == nil {
		t.Error("a read-only token made a full one")
	}
}

// TestReadOnlyScope checks that a read-only token acts as a viewer at most, and may
// only read and sign itself out.
func TestReadOnlyScope(t *testing.T) {
	if r := scopeRead.capRole(roleOwner); r != roleViewer {
		t.Errorf("read-only owner acts as %s", r)
	}
	if r := scopeFull.capRole(roleAdmin); r != roleAdmin {
		t.Errorf("full admin acts as %s", r)
	}
	if r := tokenScope("").capRole(roleDeveloper); r != roleDeveloper {
		t.Errorf("a session's developer acts as %s", r)
	}
	for _, c := range []struct {
		method, pattern string
		ok              bool
	}{
		{http.MethodGet, "GET /v1/projects", true},
		{http.MethodGet, "GET /v1/stream", true},
		{http.MethodPost, "POST /v1/auth/logout", true},
		{http.MethodPost, "POST /v1/tokens", false},
		{http.MethodPatch, "PATCH /v1/me", false},
		{http.MethodDelete, "DELETE /v1/projects/{project}", false},
	} {
		if got := readOnlyAllows(c.method, c.pattern); got != c.ok {
			t.Errorf("read-only %s: %v, want %v", c.pattern, got, c.ok)
		}
	}
}

// TestParseScope checks the scope names accepted.
func TestParseScope(t *testing.T) {
	for in, want := range map[string]tokenScope{"": "", "full": scopeFull, "READ": scopeRead, "read-only": scopeRead} {
		if got, err := parseScope(in); err != nil || got != want {
			t.Errorf("parseScope(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := parseScope("admin"); err == nil {
		t.Error("parseScope accepted admin")
	}
}

// TestTokenLifetimes checks TARMAC_TOKEN_DAYS and TARMAC_TOKEN_MAX_DAYS, and that the
// most is never below the default.
func TestTokenLifetimes(t *testing.T) {
	day := 24 * time.Hour
	t.Setenv("TARMAC_TOKEN_DAYS", "")
	t.Setenv("TARMAC_TOKEN_MAX_DAYS", "")
	if def, most := tokenLifetimes(); def != 90*day || most != 365*day {
		t.Errorf("defaults: %s, %s", def, most)
	}
	t.Setenv("TARMAC_TOKEN_DAYS", "30")
	t.Setenv("TARMAC_TOKEN_MAX_DAYS", "10")
	if def, most := tokenLifetimes(); def != 30*day || most != 30*day {
		t.Errorf("30 days, most 10: %s, %s (want the most raised to the default)", def, most)
	}
	t.Setenv("TARMAC_TOKEN_DAYS", "zero")
	if def, _ := tokenLifetimes(); def != 90*day {
		t.Errorf("unparseable: %s", def)
	}
}
