package main

import (
	"errors"
	"strings"
	"testing"
)

// Platform failures reach users as a plain message with a reference; the app's own
// failures stay as they are.
func TestPublicErrors(t *testing.T) {
	raw := `creating environment network: node node-1 has been unreachable for 2m36s: error during connect: Post "http://docker/v1.44/networks/create": dial unix /srv/tarmac/var/nodes/node-1.sock: connect: connection refused`
	got := publicMessage(raw)
	if strings.Contains(got, "node-1") || strings.Contains(got, ".sock") || !strings.Contains(got, "ref-") {
		t.Errorf("platform failure: %q", got)
	}
	if again := publicMessage(got); again != got {
		t.Errorf("not idempotent: %q", again)
	}
	app := "app didn't answer HTTP within 1m0s; is it listening on $PORT?"
	if got := publicMessage(app); got != app {
		t.Errorf("app failure changed: %q", got)
	}
	if got := publicError(infraError{errors.New("image copy failed")}); !strings.Contains(got, "tarmac had a problem") {
		t.Errorf("infra error: %q", got)
	}
	if got := redactStored(raw); strings.Contains(got, "node-1") || strings.Contains(got, "ref-") {
		t.Errorf("stored: %q", got)
	}
	log := "==> building image\nok\n==> deploy failed: " + raw + "\n"
	if got := redactLog(log); strings.Contains(got, "node-1") || !strings.Contains(got, "==> deploy failed: tarmac had a problem") || !strings.Contains(got, "==> building image") {
		t.Errorf("log: %q", got)
	}
}

// Routes without a name in auditActions get one made from the route, and stored routes
// read back as names.
func TestAuditActionNames(t *testing.T) {
	for pattern, want := range map[string]string{
		"POST /v1/projects/{project}/environments/{env}/services/{service}/password/rotate": "service.password_rotate",
		"DELETE /v1/projects/{project}/environments/{env}/services/{service}/domains/{d}":   "domain.delete",
		"PUT /v1/projects/{project}/environments/{env}/services/{service}/thing-x":          "service.thing_x",
		"POST /account/password": "account.password",
		"service.create":         "service.create",
	} {
		if got := auditAction(pattern); got != want {
			t.Errorf("%s: %s, want %s", pattern, got, want)
		}
	}
}
