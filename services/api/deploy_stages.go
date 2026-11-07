// The stages of one deployment, in order: resolve its config, get its image (build,
// reuse or restore), prepare the network, nodes and volumes, run the pre-deploy
// command, then start the new containers and move traffic to them. Building is in
// deploy_build.go, starting and health-checking containers in deploy_start.go.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// deployRollout is what a deployment puts in place once its image is ready: the
// containers to start, where, and what they replace.
type deployRollout struct {
	svc       Service
	image     string
	container string // the first replica's name; others get -1, -2...
	envFile   string
	vols      []Volume
	cfg       *DeployConfig
	replicas  int
	placement []*node    // a node per replica; replaced when a start is retried
	previous  Deployment // the live deployment being replaced; zero if none
}

// deploy runs deployment d's stages under the service's deploy lock. Any error fails
// the deployment; a failure after the new containers start leaves the previous
// deployment serving (and restarts it, if it was stopped for its volumes).
func (s *server) deploy(ctx context.Context, d Deployment, serviceID string, plan deployPlan, log deployLog) error {
	// Reload under the lock, so settings changed while we waited apply.
	svc, err := s.serviceByID(ctx, serviceID)
	if err != nil {
		return err
	}
	cfg, err := s.resolveDeployConfig(ctx, d, svc, plan)
	if err != nil {
		return err
	}
	image, err := s.deployImage(ctx, d, svc, plan, cfg, log)
	if err != nil {
		return err
	}

	if err := s.setStatus(ctx, d.ID, statusDeploying, ""); err != nil {
		return err
	}
	log.step("deploying image %s", shownImage(image)) // where the dashboard splits the build log from the deploy log
	envFile, cleanup, err := writeEnvFile(cfg.Variables)
	if err != nil {
		return err
	}
	defer cleanup()
	ro, err := s.prepareRollout(ctx, svc, image, appContainer(svc, d.ID), envFile, cfg, log)
	if err != nil {
		return err
	}
	if ro.image != image { // pinned to the digest it was pulled at
		if err := s.setImage(ctx, d.ID, ro.image); err != nil {
			return err
		}
	}
	if err := runPreDeploy(ctx, ro, log); err != nil {
		return err
	}
	// A scheduled job's deployment is just its image and config; runs start from it.
	if svc.Type == typeCron {
		return s.readyScheduledJob(ctx, d, ro, log)
	}
	return s.rollOut(ctx, d, ro, log)
}

// shownImage names an image in a deployment's log: one tarmac built by the deployment
// that built it, one from a registry by its own name.
func shownImage(image string) string {
	if builtHere(image) {
		if _, deployment, ok := strings.Cut(image, ":"); ok {
			return "built by deployment " + deployment
		}
		return "built from your source"
	}
	return image
}

// resolveDeployConfig is the config deployment d runs with, saved on it: the plan's
// exact one (a rollback), the live one less a secret clean-up's, the live one as it is
// (maintenance), or the service's current one.
func (s *server) resolveDeployConfig(ctx context.Context, d Deployment, svc Service, plan deployPlan) (*DeployConfig, error) {
	cfg := plan.Config
	var err error
	switch {
	case cfg != nil:
	case plan.Scrub != nil:
		cfg, err = s.scrubbedLiveConfig(ctx, svc, *plan.Scrub)
	case plan.Live:
		cfg, err = s.liveConfig(ctx, svc)
	default:
		cfg, err = s.currentConfig(ctx, svc)
	}
	if err != nil {
		return nil, err
	}
	if err := s.setConfig(ctx, d, *cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// liveConfig is the config svc's live deployment runs with. Read under the service's
// deploy lock, it's what's running, not changes still waiting for approval.
func (s *server) liveConfig(ctx context.Context, svc Service) (*DeployConfig, error) {
	live, err := s.liveDeployment(ctx, svc.ID)
	if err != nil {
		return nil, fmt.Errorf("finding the live configuration: %w", err)
	}
	cfg := live.Config
	return &cfg, nil
}

// currentConfig is what a service would deploy with now.
func (s *server) currentConfig(ctx context.Context, svc Service) (*DeployConfig, error) {
	env, err := s.serviceEnv(ctx, svc)
	if err != nil {
		return nil, err
	}
	vars := make(map[string]string, len(env))
	var problems []string
	for _, v := range env {
		vars[v.Key] = v.Value
		if v.Problem != "" {
			problems = append(problems, v.Key+": "+v.Problem)
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("unresolved variable references: %s", strings.Join(problems, "; "))
	}
	return &DeployConfig{Variables: vars, StartCommand: svc.StartCommand, PreDeploy: svc.PreDeploy}, nil
}

// deployImage returns the image deployment d runs, saved on it: built from the plan's
// source, the live deployment's (a redeploy), or the plan's own (a pulled image or a
// rollback).
func (s *server) deployImage(ctx context.Context, d Deployment, svc Service, plan deployPlan, cfg *DeployConfig, log deployLog) (string, error) {
	image := plan.Image
	var err error
	switch {
	case plan.Src != "":
		image, err = s.buildDeploySource(ctx, d, svc, plan.Src, cfg, log)
	case image == "":
		image, err = s.reuseLiveImage(ctx, d, svc, log)
	case plan.Pull: // the reason line says which image
	default:
		log.step("restoring image %s and the configuration of deployment %s", shownImage(image), d.RollbackOf)
	}
	if err != nil {
		return "", err
	}
	// Rollbacks, redeploys and resumed deployments reuse a stored image: it must still
	// be this service's own build, or a registry image anyone may pull.
	if err := checkServiceImage(svc, image); err != nil {
		return "", err
	}
	image = runImage(image) // a registry image in full, as it's pulled and run
	if err := s.setImage(ctx, d.ID, image); err != nil {
		return "", err
	}
	return image, nil
}

// buildDeploySource builds deployment d's image from the source in src, and records
// what the image runs.
func (s *server) buildDeploySource(ctx context.Context, d Deployment, svc Service, src string, cfg *DeployConfig, log deployLog) (string, error) {
	if err := s.setStatus(ctx, d.ID, statusBuilding, ""); err != nil {
		return "", err
	}
	image := imageName(svc, d.ID)
	buildEnv, err := s.buildConfig(ctx, svc, cfg.Variables)
	if err != nil {
		return "", err
	}
	runtime, err := s.build(ctx, image, src, buildEnv, svc.env.project.WorkspaceID, svc.env.ID, log)
	if err != nil {
		return "", fmt.Errorf("build: %w", err)
	}
	s.db.Exec(ctx, `UPDATE deployments SET runtime = $2 WHERE id = $1`, d.ID, runtime)
	return image, nil
}

// reuseLiveImage returns the live deployment's image for d to run again, and gives d
// that deployment's source archive too.
func (s *server) reuseLiveImage(ctx context.Context, d Deployment, svc Service, log deployLog) (string, error) {
	live, err := s.liveDeployment(ctx, svc.ID)
	if err != nil {
		return "", fmt.Errorf("finding the live image to redeploy: %w", err)
	}
	log.step("reusing image %s", shownImage(live.Image))
	// The image came from the live deployment's source, so this one can be rebuilt
	// or promoted from it too.
	if _, err := s.db.Exec(ctx, `UPDATE deployments SET source_key = $2 WHERE id = $1 AND source_key = ''`, d.ID, live.SourceKey); err != nil {
		return "", err
	}
	return live.Image, nil
}

// prepareRollout gets everything ready to start the service's new containers: its
// environment's network, a node per replica holding the image, its volumes, and the
// live deployment they replace.
func (s *server) prepareRollout(ctx context.Context, svc Service, image, container, envFile string, cfg *DeployConfig, log deployLog) (*deployRollout, error) {
	if err := ensureEnvNetwork(ctx, svc.env); err != nil {
		return nil, infra(fmt.Errorf("creating environment network: %w", err))
	}
	replicas := max(svc.Replicas, 1)
	placement, err := s.placeReplicas(ctx, svc, replicas)
	if err != nil {
		return nil, infra(err)
	}
	vols, err := s.prepareVolumes(withNode(ctx, placement[0]), svc)
	if err != nil {
		return nil, infra(fmt.Errorf("preparing volumes: %w", err))
	}
	if image, err = ensureImageOnNodes(ctx, placement, image, log); err != nil {
		return nil, err
	}
	previous, err := s.liveDeployment(ctx, svc.ID)
	if err != nil && !errors.Is(err, errNotFound) {
		return nil, err
	}
	return &deployRollout{svc: svc, image: image, container: container, envFile: envFile, vols: vols, cfg: cfg,
		replicas: replicas, placement: placement, previous: previous}, nil
}

// ensureImageOnNodes makes sure every node in placement has the image, and returns the
// image to run: a registry image is pinned to the digest its first pull got, so the
// other nodes pull, and every replica runs, exactly that.
func ensureImageOnNodes(ctx context.Context, placement []*node, image string, log deployLog) (string, error) {
	for i, n := range distinctNodes(placement) {
		if err := ensureImage(ctx, n, image, log); err != nil {
			return "", err
		}
		if i == 0 && !builtHere(image) {
			image = pinnedImage(withNode(ctx, n), image)
		}
	}
	return image, nil
}

// runPreDeploy runs the config's pre-deploy command, if it has one, to completion on
// the first replica's node, with the service's CPU and memory limits, for at most
// preDeployTimeout. Its failure stops the deployment before anything changes.
func runPreDeploy(ctx context.Context, ro *deployRollout, log deployLog) error {
	if ro.cfg.PreDeploy == "" {
		return nil
	}
	log.step("running pre-deploy command: %s", ro.cfg.PreDeploy)
	once := codeSpec(ro.svc, ro.container+"-predeploy", ro.image, ro.envFile, ro.vols, ro.cfg.PreDeploy)
	limit := preDeployTimeout()
	runCtx, cancel := context.WithTimeout(withNode(ctx, ro.placement[0]), limit)
	defer cancel()
	err := runner.Run(runCtx, once, log)
	if err != nil && ctx.Err() == nil && runCtx.Err() != nil {
		return fmt.Errorf("pre-deploy command timed out after %s; the previous deployment keeps serving", limit)
	}
	if err != nil {
		return fmt.Errorf("pre-deploy command failed (%w); the previous deployment keeps serving", err)
	}
	return nil
}

// readyScheduledJob makes a scheduled job's deployment live; it has no containers until
// a run starts.
func (s *server) readyScheduledJob(ctx context.Context, d Deployment, ro *deployRollout, log deployLog) error {
	if err := s.makeLive(context.WithoutCancel(ctx), d.ID, ro.previous.ID); err != nil {
		return err
	}
	log.step("scheduled job ready: %q (UTC), next run %s", ro.svc.Schedule, nextRun(ro.svc.Schedule, time.Now().UTC()).Format(time.RFC3339))
	return nil
}

// rollOut starts deployment d's containers, waits for them to be healthy and moves
// traffic to them. If it fails, the new containers are removed (their last output
// logged first) and the previous deployment, if stopped for its volumes, restarted.
func (s *server) rollOut(ctx context.Context, d Deployment, ro *deployRollout, log deployLog) (err error) {
	var stopped []string
	if stopped, err = stopForVolumes(ctx, ro, log); err != nil {
		return err
	}
	defer func() {
		if err != nil && len(stopped) > 0 {
			log.step("restarting the previous deployment %s", ro.previous.ID)
			runner.Resume(context.WithoutCancel(ctx), stopped...)
		}
	}()
	defer func() {
		if err != nil {
			bg := context.WithoutCancel(ctx)
			log.step("last output:")
			runner.Logs(bg, ro.container, 50, false, log)
			removeDeploymentContainers(bg, d.ID)
		}
	}()
	var instances []Instance
	if instances, err = s.startRolloutReplicas(ctx, d, ro, log); err != nil {
		return err
	}
	d.Instances = instances
	return s.switchDeployTraffic(ctx, d, ro, log)
}

// stopForVolumes stops the previous deployment's containers if the service has
// volumes, and returns their names. Two containers writing one volume can corrupt it,
// so services with volumes (which have one replica) take a short outage instead.
func stopForVolumes(ctx context.Context, ro *deployRollout, log deployLog) ([]string, error) {
	if len(ro.vols) == 0 || ro.previous.ID == "" {
		return nil, nil
	}
	log.step("the service has volumes: stopping deployment %s before starting the new one", ro.previous.ID)
	stopped, err := deploymentContainers(ctx, ro.previous.ID)
	if err != nil {
		return stopped, err
	}
	if err := runner.Stop(ctx, 0, stopped...); err != nil {
		return stopped, err
	}
	return stopped, nil
}

// startRolloutReplicas starts and health-checks the new containers. It retries, on a
// fresh placement, when the platform rather than the app failed (a container vanished,
// a node didn't answer), up to startAttempts times.
func (s *server) startRolloutReplicas(ctx context.Context, d Deployment, ro *deployRollout, log deployLog) ([]Instance, error) {
	for attempt := 1; ; attempt++ {
		instances, err := s.startReplicas(ctx, d, ro, log)
		if err == nil {
			return instances, nil
		}
		if !isInfra(err) || ctx.Err() != nil || attempt == startAttempts {
			return nil, err
		}
		slog.Warn("retrying a deploy's start after a platform failure", "deployment", d.ID, "attempt", attempt+1, "err", err)
		log.step("the platform had a hiccup: retrying (attempt %d of %d)", attempt+1, startAttempts)
		removeDeploymentContainers(context.WithoutCancel(ctx), d.ID)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * 3 * time.Second):
		}
		if ro.placement, err = s.placeReplicas(ctx, ro.svc, ro.replicas); err != nil {
			return nil, infra(err)
		}
		if _, err := ensureImageOnNodes(ctx, ro.placement, ro.image, log); err != nil { // already pinned
			return nil, err
		}
	}
}

// switchDeployTraffic makes deployment d, whose containers are healthy, the live one:
// it wakes the service, routes an app's traffic to d, and drains the previous
// deployment. It isn't cancellable: once the route moves, it finishes the job.
func (s *server) switchDeployTraffic(ctx context.Context, d Deployment, ro *deployRollout, log deployLog) error {
	bg := context.WithoutCancel(ctx)
	svc, previous := ro.svc, ro.previous
	if svc.Sleeping { // a new deployment is awake
		s.db.Exec(bg, `UPDATE services SET sleeping = false WHERE id = $1`, svc.ID)
		svc.Sleeping = false
	}
	if svc.Type == typeApp {
		if err := s.putRoutes(bg, svc, d); err != nil {
			return err
		}
	}
	if err := s.makeLive(bg, d.ID, previous.ID); err != nil {
		return err
	}
	if previous.ID != "" {
		// Off the route already; it gets to finish what it's serving (drain, scaling.go).
		log.step("draining previous deployment %s (in-flight requests finish, then it stops)", previous.ID)
		go drainDeployment(bg, previous.ID)
	}
	s.pruneVolumes(bg, svc)
	if svc.Type == typeApp {
		log.step("live at %s", s.appURL(svc.Domain))
	} else {
		log.step("worker running")
	}
	return nil
}
