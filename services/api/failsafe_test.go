// Tests of fail-safe deploys: telling the platform's failures from the app's, retrying,
// and the resume count surviving in a saved plan.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

// TestInfraClassification checks which errors count as the platform's, wrapped or not.
func TestInfraClassification(t *testing.T) {
	gone := infra(fmt.Errorf("%w: tarmac-svc_x-1", errContainerGone))
	if !isInfra(gone) || !errors.Is(gone, errContainerGone) {
		t.Errorf("a vanished container is the platform's failure: %v", gone)
	}
	if isInfra(errors.New("app crashed (exit code 1) before answering HTTP")) {
		t.Error("an app crash isn't the platform's failure")
	}
	wrapped := fmt.Errorf("deploy: %w", infra(errors.New("ssh: connection reset")))
	if !isInfra(wrapped) {
		t.Error("infra errors stay infra when wrapped")
	}
	if infra(nil) != nil {
		t.Error("infra(nil) should be nil")
	}
	for msg, want := range map[string]bool{
		"exit status 1: error: no such object: tarmac-svc_a-b":    true,
		"Error response from daemon: No such container: tarmac-x": true,
		"Cannot connect to the Docker daemon":                     false,
	} {
		if got := goneContainer(errors.New(msg)); got != want {
			t.Errorf("goneContainer(%q) = %v, want %v", msg, got, want)
		}
	}
}

// TestRetry checks that retry stops at the first success, and at once when cancelled.
func TestRetry(t *testing.T) {
	calls := 0
	err := retry(context.Background(), 3, "test", func() error {
		if calls++; calls < 2 {
			return errors.New("flaky")
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Errorf("retry should stop at the first success: err=%v calls=%d", err, calls)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	retry(ctx, 3, "test", func() error { calls++; return errors.New("down") })
	if calls != 1 {
		t.Errorf("a cancelled deploy shouldn't keep retrying: %d calls", calls)
	}
}

// TestPlanKeepsResumes checks that a plan's resume count survives being saved.
func TestPlanKeepsResumes(t *testing.T) {
	// The resume count travels in the saved plan; losing it would resume forever.
	b, _ := json.Marshal(deployPlan{Src: "var/builds/x", SourceKey: "sources/x.tar.gz", Resumes: 2})
	var p deployPlan
	if err := json.Unmarshal(b, &p); err != nil || p.Resumes != 2 || p.SourceKey != "sources/x.tar.gz" {
		t.Errorf("plan round trip: %+v %v", p, err)
	}
}
