// The deployment pipeline's entry points: recording a deployment, holding it for
// approval or launching it in the background, serialising deploys per service, and
// recording how each one ended. The stages a deployment runs through are in
// deploy_stages.go; building is in deploy_build.go, starting containers in
// deploy_start.go.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
)

// Limits and fixed values for the code a deployment runs.
const (
	maxReplicas = 10
	appPort     = 8080 // apps listen on $PORT, which is always this inside the container
)

// deployPlan says what a deployment runs.
// It's saved with deployments that wait for approval, so they survive API restarts.
type deployPlan struct {
	Src          string        `json:"src,omitempty"`        // uploaded source to build; empty reuses an image
	SourceKey    string        `json:"source_key,omitempty"` // that source's archive in object storage
	Image        string        `json:"image,omitempty"`      // image to reuse; empty means the live one
	Config       *DeployConfig `json:"config,omitempty"`     // exact config to run (rollback); nil resolves the current one
	Reason       string        `json:"reason,omitempty"`     // shown at the top of the log
	PromotedFrom string        `json:"promoted_from,omitempty"`
	Git          *GitCommit    `json:"git,omitempty"`     // the commit, for deployments from GitHub
	Resumes      int           `json:"resumes,omitempty"` // times an API restart interrupted it (failsafe.go)
	Pull         bool          `json:"pull,omitempty"`    // Image is a registry image to pull (image.go)
	Scrub        *secretScrub  `json:"scrub,omitempty"`   // run the live config less these (github_preview_secrets.go)
	Live         bool          `json:"live,omitempty"`    // run the live config, unchanged (maintenance)
}

// inFlightDeploy is a running deployment's entry in server.inFlight: its service, and
// how to cancel it.
type inFlightDeploy struct {
	serviceID string
	cancel    context.CancelFunc
}

// deployLog is the build-and-deploy log a user sees in the CLI and dashboard.
type deployLog struct{ io.Writer }

// step writes a "==> " line to the log, marking a stage of the deployment. A live log
// keeps it even just past its cap (liveLog.writeStep).
func (l deployLog) step(format string, args ...any) {
	line := fmt.Sprintf("==> "+format+"\n", args...)
	if live, ok := l.Writer.(*liveLog); ok {
		live.writeStep([]byte(line))
		return
	}
	io.WriteString(l, line)
}

// lockService waits until no other deploy of the service is running, or ctx ends.
func (s *server) lockService(ctx context.Context, serviceID string) (unlock func(), err error) {
	ch, _ := s.deployLocks.LoadOrStore(serviceID, make(chan struct{}, 1))
	lock := ch.(chan struct{})
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// startDeployment records a deployment and runs it in the background.
// In a protected environment (or a preview of one) it waits for approval instead (see
// approvals.go).
func (s *server) startDeployment(ctx context.Context, svc Service, trigger, rollbackOf string, plan deployPlan) (*Deployment, error) {
	if err := s.refuseSuspended(ctx, svc.env.project.WorkspaceID); err != nil {
		return nil, err
	}
	gated, err := s.needsApproval(ctx, svc.env)
	if err != nil {
		return nil, err
	}
	d, err := s.createDeployment(ctx, svc, trigger, plan.Reason, rollbackOf)
	if err != nil {
		return nil, err
	}
	if plan.SourceKey != "" || plan.PromotedFrom != "" || plan.Git != nil {
		if _, err := s.db.Exec(ctx, `UPDATE deployments SET source_key = $2, promoted_from = $3, git = $4 WHERE id = $1`,
			d.ID, plan.SourceKey, plan.PromotedFrom, plan.Git); err != nil {
			return nil, err
		}
		d.Git = plan.Git
	}
	if gated && !skipsApproval(trigger) {
		if err := s.awaitApproval(ctx, d, svc, plan); err != nil {
			return nil, err
		}
		d, err = s.getDeployment(ctx, d.ID)
		return &d, err
	}
	s.launch(d, svc.ID, plan)
	if d.Git != nil {
		s.reportToGitHub(ctx, d, "deploy.started")
	}
	return &d, nil
}

// triggerMaintenance redeploys what's live without a change (a restored workspace's
// services, say).
const triggerMaintenance = "maintenance"

// skipsApproval reports whether deployments with trigger start without approval even
// where they'd need it: maintenance restarts run what's live, unchanged (their plans
// are Live), and secret clean-ups run it less some variables. Neither runs anything new.
func skipsApproval(trigger string) bool {
	return trigger == triggerMaintenance || trigger == triggerSecretCleanup
}

// launch runs a deployment in the background.
// Its plan is saved first, so an API restart resumes it (failsafe.go).
func (s *server) launch(d Deployment, serviceID string, plan deployPlan) {
	s.savePlan(context.Background(), d, plan)
	runCtx, cancel := context.WithCancel(context.Background())
	s.inFlight.Store(d.ID, inFlightDeploy{serviceID, cancel})
	go func() {
		defer s.inFlight.Delete(d.ID)
		defer cancel()
		s.runDeployment(runCtx, d, serviceID, plan)
	}()
}

// release redeploys a service's live image with its current config, e.g. after a
// variable change. It returns nil if nothing is live; the next deploy picks the change up.
func (s *server) release(ctx context.Context, svc Service, reason string) (*Deployment, error) {
	if _, err := s.liveDeployment(ctx, svc.ID); errors.Is(err, errNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return s.startDeployment(ctx, svc, "config", "", deployPlan{Reason: reason})
}

// cancelServiceDeploys cancels every deployment of the service that's running in this
// process. It doesn't wait for them to stop.
func (s *server) cancelServiceDeploys(serviceID string) {
	s.inFlight.Range(func(_, v any) bool {
		if f := v.(inFlightDeploy); f.serviceID == serviceID {
			f.cancel()
		}
		return true
	})
}

// runDeployment runs a launched deployment to the end, under the service's deploy lock,
// and records the outcome: its status, the log's last line and a notification. It
// removes the plan's source directory and saved plan when done.
func (s *server) runDeployment(ctx context.Context, d Deployment, serviceID string, plan deployPlan) {
	bg := context.WithoutCancel(ctx)
	if plan.Src != "" {
		defer os.RemoveAll(plan.Src)
	}
	defer s.clearPlan(bg, d.ID)
	f, err := createLog(s.deployLogPath(d.ID))
	if err != nil {
		s.setStatus(bg, d.ID, statusFailed, platformFault(err.Error()))
		return
	}
	defer f.Close()
	log := deployLog{s.liveLog(f, deployLogSubject(d.ID))} // streamed to subscribers as it's written
	if plan.Reason != "" {
		log.step("%s", plan.Reason)
	}

	unlock, err := s.lockService(ctx, serviceID)
	if err == nil {
		defer unlock()
		// A newer deploy of new code (or of an explicit image) makes this one moot: e.g.
		// three pushes in a row build only the last.
		if newer := s.supersededBy(bg, d); newer != "" {
			s.skipSuperseded(bg, d, newer, log)
			return
		}
		if err = s.mayRun(ctx, d, plan); err == nil {
			err = s.deploy(ctx, d, serviceID, plan, log)
		}
	}
	s.recordDeployResult(ctx, d, err, log)
}

// mayRun fails unless deployment d may still run now, whenever it was started (held for
// approval, or resumed after a restart): its workspace isn't suspended, and a commit
// it builds from GitHub came through an installation still connected to its workspace,
// usable for its repository (checkGitSource).
func (s *server) mayRun(ctx context.Context, d Deployment, plan deployPlan) error {
	if err := s.refuseSuspended(ctx, d.WorkspaceID); err != nil {
		return err
	}
	if plan.Git != nil {
		return s.checkGitSource(ctx, d.WorkspaceID, *plan.Git)
	}
	return nil
}

// skipSuperseded ends deployment d, cancelled, because deployment newer replaces it.
func (s *server) skipSuperseded(ctx context.Context, d Deployment, newer string, log deployLog) {
	msg := "skipped: deployment " + newer + " is newer"
	log.step("%s", msg)
	s.setStatus(ctx, d.ID, statusCancelled, msg)
	s.notifyDeployment(ctx, d, "deploy.superseded", fmt.Sprintf("deploy %s skipped: %s is newer", d.ID, newer), map[string]any{"newer": newer})
}

// recordDeployResult notifies that deployment d succeeded (err is nil), or logs and
// records it as failed or, if ctx was cancelled, cancelled. A successful deployment's
// status was already set by the pipeline.
func (s *server) recordDeployResult(ctx context.Context, d Deployment, err error, log deployLog) {
	bg := context.WithoutCancel(ctx)
	if err == nil {
		s.notifyDeployment(bg, d, "deploy.succeeded", fmt.Sprintf("deployed %s (%s)", d.ID, d.Trigger), nil)
		return
	}
	status := statusFailed
	if ctx.Err() != nil {
		status, err = statusCancelled, errors.New("cancelled")
	}
	msg := publicError(err) // what the user sees: the app's own failure, or a plain platform one
	log.step("deploy %s: %s", status, msg)
	if err := s.setStatus(bg, d.ID, status, msg); err != nil {
		slog.Error("recording deployment result", "id", d.ID, "err", err)
	}
	if status == statusFailed {
		s.notifyDeployment(bg, d, "deploy.failed", fmt.Sprintf("deploy %s failed: %s", d.ID, msg), map[string]any{"error": msg})
	}
}

// replacingTriggers are deployments that set what a service runs regardless of what came
// before them: new code, a given image, or a rollback. Config changes and redeploys reuse
// the live image, so they never make an earlier build moot.
var replacingTriggers = []string{"upload", "github", "rebuild", "promote", triggerImage, "rollback"}

// supersededBy is a newer deployment of d's service that replaces what d would run, if
// one is waiting, running or already done.
func (s *server) supersededBy(ctx context.Context, d Deployment) string {
	if !slices.Contains(replacingTriggers, d.Trigger) {
		return "" // a config change still has to apply
	}
	var id string
	s.db.QueryRow(ctx, `SELECT n.id FROM deployments n, deployments d
		WHERE d.id = $1 AND n.service_id = d.service_id AND n.created_at > d.created_at
		AND n.trigger = ANY($2) AND n.status IN ('queued', 'building', 'deploying', 'live', 'superseded')
		ORDER BY n.created_at DESC LIMIT 1`, d.ID, replacingTriggers).Scan(&id)
	return id
}
