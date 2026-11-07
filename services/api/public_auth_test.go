// Tests for who a request acts as: public routes act only for a session (dashboard) or
// a full credential (API), protect keeps read-only tokens to reads on every route, only
// unexpired credentials count, and every revocation rechecks what's open.

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestActsOnPublicRoute checks which credentials a public route acts for: a dashboard
// page only for a session, an API route for a session or a full token.
func TestActsOnPublicRoute(t *testing.T) {
	session := credential{Via: "dashboard", Session: "hash", Scope: scopeFull}
	full := credential{Via: "cli", TokenID: "tok_1", Scope: scopeFull}
	read := credential{Via: "api", TokenID: "tok_2", Scope: scopeRead}
	for _, c := range []struct {
		name      string
		c         credential
		dashboard bool
		want      bool
	}{
		{"session, dashboard", session, true, true},
		{"full token, dashboard", full, true, false},
		{"read-only token, dashboard", read, true, false},
		{"session, API", session, false, true},
		{"full token, API", full, false, true},
		{"read-only token, API", read, false, false},
	} {
		if got := actsOnPublicRoute(c.c, c.dashboard); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestPublicPagesIgnoreBearerTokens checks that a public dashboard page (the GitHub
// callback, an invitation, a confirmation link) never takes a bearer token as being
// signed in: GitHub sign-in can't link an account to a token's user. It doesn't even
// look the token up (there's no database here).
func TestPublicPagesIgnoreBearerTokens(t *testing.T) {
	s := &server{}
	r := httptest.NewRequest(http.MethodGet, "/github/callback?code=c&state=s", nil)
	r.Header.Set("Authorization", "Bearer tarmac_readonly")
	if _, err := s.publicUser(r, true); err != errNotFound {
		t.Errorf("publicUser: %v, want errNotFound", err)
	}
	if u := s.signedInBrowser(r); u != nil {
		t.Errorf("the GitHub callback acts for %+v", *u)
	}
	if id := s.signedInAs(r, true); id != "" {
		t.Errorf("a confirmation page acts for %q", id)
	}
}

// TestCredentialsMustBeUnexpired checks that finding a token or a session only finds an
// unexpired one.
func TestCredentialsMustBeUnexpired(t *testing.T) {
	for name, sql := range map[string]string{"token": tokenCredentialSQL, "session": sessionCredentialSQL} {
		if !strings.Contains(sql, "expires_at > now()") {
			t.Errorf("an expired %s still signs in:\n%s", name, sql)
		}
	}
}

// TestReadOnlyTokenOnlyReads checks protect on every route: a read-only token is
// refused (403) on each that changes anything, before its handler runs, except signing
// itself out; it may read.
func TestReadOnlyTokenOnlyReads(t *testing.T) {
	s := &server{}
	readOnly := func(*http.Request) (credential, error) {
		return credential{User: User{ID: "usr_1"}, Via: "api", TokenID: "tok_1", Scope: scopeRead, Expires: time.Now().Add(time.Hour)}, nil
	}
	changes := 0
	for _, pattern := range allRoutes() {
		method, path, _ := strings.Cut(pattern, " ")
		if publicRoutes[pattern] || method == http.MethodGet || method == http.MethodHead || pattern == "POST /v1/auth/logout" {
			continue
		}
		changes++
		ran := false
		h := s.protectWith(pattern, readOnly, func(http.ResponseWriter, *http.Request) { ran = true })
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(method, path, nil))
		if ran || w.Code != http.StatusForbidden {
			t.Errorf("read-only token on %s: status %d, handler ran: %v", pattern, w.Code, ran)
		}
	}
	if changes == 0 {
		t.Fatal("no routes that change anything")
	}
	for _, pattern := range []string{"GET /v1/me", "POST /v1/auth/logout"} {
		ran := false
		method, path, _ := strings.Cut(pattern, " ")
		s.protectWith(pattern, readOnly, func(http.ResponseWriter, *http.Request) { ran = true })(httptest.NewRecorder(), httptest.NewRequest(method, path, nil))
		if !ran {
			t.Errorf("read-only token refused on %s", pattern)
		}
	}
}

// revocationMarkers are what ends or narrows someone's access: deleting their sessions,
// tokens or memberships, changing a role, or signing them out everywhere.
var revocationMarkers = []string{"DELETE FROM sessions", "DELETE FROM api_tokens", "DELETE FROM memberships",
	"UPDATE memberships", "signOutEverywhere("}

// revocationHelpers do a revocation's work for callers, which call revoked.
var revocationHelpers = []string{"signOutEverywhere", "recoverAccount"}

// TestRevocationsRecheckLive checks that every function that ends or narrows access
// (revocationMarkers) also has open connections rechecked at once (s.revoked), so none
// waits for the periodic recheck; and that the known sites are among them.
func TestRevocationsRecheckLive(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	found := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || slices.Contains(revocationHelpers, fn.Name.Name) {
				continue
			}
			body := string(src[fset.Position(fn.Body.Pos()).Offset:fset.Position(fn.Body.End()).Offset])
			if !slices.ContainsFunc(revocationMarkers, func(m string) bool { return strings.Contains(body, m) }) &&
				!strings.Contains(body, "recoverAccount(") {
				continue
			}
			found[fn.Name.Name] = true
			if !strings.Contains(body, "s.revoked(") {
				t.Errorf("%s (%s) ends or narrows access without s.revoked", fn.Name.Name, name)
			}
		}
	}
	for _, site := range []string{"handleLogout", "actionLogout", "revokeToken", "changePassword", "resetPassword",
		"confirmEmail", "setRole", "onDashboardHost"} {
		if !found[site] {
			t.Errorf("%s no longer revokes anything this test recognises; update revocationMarkers", site)
		}
	}
}
