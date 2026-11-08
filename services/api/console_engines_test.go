// Tests that managed databases have no shell: `tarmac shell`, the dashboard's terminal
// and console commands all find their container with serviceContainer, which refuses
// them before anything runs.

package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// noRuntime is a runtime that fails the test's goroutine (by panicking) if anything
// is run with it.
type noRuntime struct{ Runtime }

func TestManagedDatabasesHaveNoShell(t *testing.T) {
	defer func(r Runtime) { runner = r }(runner)
	runner = noRuntime{}
	s := &server{}
	for _, engine := range []string{"postgres", "mysql", "mongodb", "redis", "valkey", "rabbitmq", "seaweedfs"} {
		svc := Service{Name: "db", Type: "database", Engine: engine, Status: svcReady, Container: "tarmac-db"}
		_, err := s.serviceContainer(context.Background(), svc, 0)
		var apiErr *apiError
		if !errors.As(err, &apiErr) || apiErr.status != http.StatusBadRequest || !strings.Contains(apiErr.msg, "tarmac db connect db") {
			t.Errorf("%s: a shell's container: %v", engine, err)
		}
		if _, _, err := s.execCommand(context.Background(), svc, "id"); err == nil || !strings.Contains(err.Error(), "has no shell") {
			t.Errorf("%s: a console command: %v", engine, err)
		}
	}
	if err := noShell(Service{Name: "web", Type: typeApp}); err != nil {
		t.Errorf("an app has a shell: %v", err)
	}
}
