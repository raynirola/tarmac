// Tests for suspended workspaces' routes and checks (suspend.go), and for what a reset
// that recovered an account reports (password.go).

package main

import (
	"slices"
	"strings"
	"testing"
)

// TestSuspendedWorkspaceRoutes checks that operators reach suspended workspaces signed
// in, in no workspace (they belong to none), and that changes to them are audited by name.
func TestSuspendedWorkspaceRoutes(t *testing.T) {
	routes := allRoutes()
	for p, action := range map[string]string{
		"GET /v1/suspended-workspaces":                      "",
		"POST /v1/suspended-workspaces/{workspace}/restore": "workspace.restore",
		"DELETE /v1/suspended-workspaces/{workspace}":       "workspace.delete",
	} {
		if !slices.Contains(routes, p) {
			t.Errorf("%s isn't registered", p)
		}
		if publicRoutes[p] || !userRoutes[p] {
			t.Errorf("%s should need a signed-in user, in no workspace", p)
		}
		if action != "" && auditAction(p) != action {
			t.Errorf("%s is audited as %q, want %q", p, auditAction(p), action)
		}
	}
}

// TestActiveServiceSQL checks the condition background work lists services with: it
// reads the services row it's given and nothing it could shadow.
func TestActiveServiceSQL(t *testing.T) {
	if !strings.Contains(activeServiceSQL, "s.environment_id") || !strings.Contains(activeServiceSQL, "suspended_at IS NOT NULL") {
		t.Fatalf("activeServiceSQL = %s", activeServiceSQL)
	}
	for _, alias := range []string{" e ", " p ", " w ", " d "} {
		if strings.Contains(activeServiceSQL, alias) {
			t.Errorf("activeServiceSQL uses the alias%q, which the queries it's added to use", alias)
		}
	}
	if errSuspended.(*apiError).status != 409 || strings.Contains(errSuspended.Error(), "tarmac") {
		t.Errorf("errSuspended = %v", errSuspended)
	}
}

// TestResetDetails checks the audit details of a password reset.
func TestResetDetails(t *testing.T) {
	if d := resetDetails(true); d["recovered"] != true {
		t.Errorf("a recovering reset: %v", d)
	}
	if d := resetDetails(false); d != nil {
		t.Errorf("a plain reset: %v", d)
	}
}

// TestRecoveredResetPage checks that a reset that recovered the account explains it,
// as confirming does.
func TestRecoveredResetPage(t *testing.T) {
	var b strings.Builder
	data := map[string]any{"Title": "Password changed", "Done": "alice@corp.com", "Recovered": true}
	if err := verifyPage.ExecuteTemplate(&b, "layout", data); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "no longer in the workspaces") {
		t.Error("the page doesn't say the account left its workspaces")
	}
}
