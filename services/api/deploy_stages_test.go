// Tests for the deployment stages that can run without Docker (deploy_stages.go).

package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

// preDeployRuntime is a Runtime whose Run records the spec and deadline it's given and
// then waits for its context, or returns at once if quick.
type preDeployRuntime struct {
	Runtime
	quick    bool
	spec     InstanceSpec
	deadline time.Time
}

// Run records spec and the context's deadline.
func (r *preDeployRuntime) Run(ctx context.Context, spec InstanceSpec, out io.Writer) error {
	r.spec = spec
	r.deadline, _ = ctx.Deadline()
	if r.quick {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// TestRunPreDeploy checks the pre-deploy command runs with the service's CPU and memory
// limits and within preDeployTimeout, and how running out of time reads.
func TestRunPreDeploy(t *testing.T) {
	defer func(r Runtime) { runner = r }(runner)
	fake := &preDeployRuntime{quick: true}
	runner = fake
	ro := &deployRollout{svc: Service{ID: "svc_1", Name: "web", CPULimit: 1.5, MemoryLimitMB: 768},
		cfg: &DeployConfig{PreDeploy: "bin/migrate"}, container: "web-1", image: "img", placement: []*node{nil}}
	start := time.Now()
	if err := runPreDeploy(context.Background(), ro, deployLog{io.Discard}); err != nil {
		t.Fatal(err)
	}
	if fake.spec.CPU != 1.5 || fake.spec.MemoryMB != 768 || !strings.Contains(strings.Join(fake.spec.Command, " "), "bin/migrate") {
		t.Errorf("spec: %+v", fake.spec)
	}
	if d := fake.deadline.Sub(start); d < 29*time.Minute || d > 31*time.Minute {
		t.Errorf("deadline in %s, want the default 30m", d)
	}

	t.Setenv("PRE_DEPLOY_TIMEOUT", "50ms")
	fake.quick = false
	err := runPreDeploy(context.Background(), ro, deployLog{io.Discard})
	if err == nil || !strings.Contains(err.Error(), "timed out after 50ms") {
		t.Errorf("past the timeout: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runPreDeploy(ctx, ro, deployLog{io.Discard}); err == nil || strings.Contains(err.Error(), "timed out") {
		t.Errorf("cancelled deployment: %v", err)
	}
}
