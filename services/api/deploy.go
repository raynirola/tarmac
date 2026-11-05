package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"tarmac/api/engines"
)

const (
	maxReplicas      = 10
	appPort          = 8080 // apps listen on $PORT, which is always this inside the container
	hostPortMin      = 20000
	hostPortMax      = 29999
	healthTimeout    = 90 * time.Second
	inspectMisses    = 5                                              // container inspections in a row that may fail to reach its node
	workerSettle     = 5 * time.Second                                // a worker that stays up this long counts as healthy
	railpackFrontend = "ghcr.io/railwayapp/railpack-frontend:v0.43.0" // keep in step with scripts/install-railpack.sh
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
}

type inFlightDeploy struct {
	serviceID string
	cancel    context.CancelFunc
}

// deployLog is the build-and-deploy log a user sees in the CLI and dashboard.
type deployLog struct{ io.Writer }

func (l deployLog) step(format string, args ...any) {
	fmt.Fprintf(l, "==> "+format+"\n", args...)
}

func (s *server) logPath(id string) string {
	return filepath.Join(s.dataDir, "logs", id+".log")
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
// In a protected environment it waits for approval instead (see approvals.go).
func (s *server) startDeployment(ctx context.Context, svc Service, trigger, rollbackOf string, plan deployPlan) (*Deployment, error) {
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
	// Maintenance restarts run what's live, unchanged, so they don't need approval.
	if svc.env.Protected && trigger != triggerMaintenance {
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

func (s *server) cancelServiceDeploys(serviceID string) {
	s.inFlight.Range(func(_, v any) bool {
		if f := v.(inFlightDeploy); f.serviceID == serviceID {
			f.cancel()
		}
		return true
	})
}

func (s *server) runDeployment(ctx context.Context, d Deployment, serviceID string, plan deployPlan) {
	bg := context.WithoutCancel(ctx)
	if plan.Src != "" {
		defer os.RemoveAll(plan.Src)
	}
	defer s.clearPlan(bg, d.ID)
	f, err := os.OpenFile(s.logPath(d.ID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		s.setStatus(bg, d.ID, statusFailed, err.Error())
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
			msg := "skipped: deployment " + newer + " is newer"
			log.step("%s", msg)
			s.setStatus(bg, d.ID, statusCancelled, msg)
			s.notifyDeployment(bg, d, "deploy.superseded", fmt.Sprintf("deploy %s skipped: %s is newer", d.ID, newer), map[string]any{"newer": newer})
			return
		}
		err = s.deploy(ctx, d, serviceID, plan, log)
	}
	if err == nil {
		s.notifyDeployment(bg, d, "deploy.succeeded", fmt.Sprintf("deployed %s (%s)", d.ID, d.Trigger), nil)
		return
	}
	status := statusFailed
	if ctx.Err() != nil {
		status, err = statusCancelled, errors.New("cancelled")
	}
	log.step("deploy %s: %v", status, err)
	if err := s.setStatus(bg, d.ID, status, err.Error()); err != nil {
		slog.Error("recording deployment result", "id", d.ID, "err", err)
	}
	if status == statusFailed {
		s.notifyDeployment(bg, d, "deploy.failed", fmt.Sprintf("deploy %s failed: %v", d.ID, err), map[string]any{"error": err.Error()})
	}
}

func (s *server) deploy(ctx context.Context, d Deployment, serviceID string, plan deployPlan, log deployLog) (err error) {
	// Reload under the lock, so settings changed while we waited apply.
	svc, err := s.serviceByID(ctx, serviceID)
	if err != nil {
		return err
	}

	cfg := plan.Config
	if cfg == nil {
		cfg, err = s.currentConfig(ctx, svc)
		if err != nil {
			return err
		}
	}
	if err := s.setConfig(ctx, d, *cfg); err != nil {
		return err
	}

	image := plan.Image
	switch {
	case plan.Src != "":
		if err := s.setStatus(ctx, d.ID, statusBuilding, ""); err != nil {
			return err
		}
		image = imageName(svc, d.ID)
		buildEnv, err := s.buildConfig(ctx, svc, cfg.Variables)
		if err != nil {
			return err
		}
		runtime, err := s.build(ctx, image, plan.Src, buildEnv, svc.env.project.WorkspaceID, svc.env.project.ID, log)
		if err != nil {
			return fmt.Errorf("build: %w", err)
		}
		s.db.Exec(ctx, `UPDATE deployments SET runtime = $2 WHERE id = $1`, d.ID, runtime)
	case image == "":
		live, err := s.liveDeployment(ctx, svc.ID)
		if err != nil {
			return fmt.Errorf("finding the live image to redeploy: %w", err)
		}
		image = live.Image
		log.step("reusing image %s", image)
		// The image came from the live deployment's source, so this one can be rebuilt
		// or promoted from it too.
		if _, err := s.db.Exec(ctx, `UPDATE deployments SET source_key = $2 WHERE id = $1 AND source_key = ''`, d.ID, live.SourceKey); err != nil {
			return err
		}
	case plan.Pull: // the reason line says which image
	default:
		log.step("restoring image %s and the configuration of deployment %s", image, d.RollbackOf)
	}
	if err := s.setImage(ctx, d.ID, image); err != nil {
		return err
	}

	if err := s.setStatus(ctx, d.ID, statusDeploying, ""); err != nil {
		return err
	}
	log.step("deploying %s", image) // where the dashboard splits the build log from the deploy log
	envFile, cleanup, err := writeEnvFile(cfg.Variables)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := ensureEnvNetwork(ctx, svc.env); err != nil {
		return fmt.Errorf("creating environment network: %w", err)
	}
	replicas := max(svc.Replicas, 1)
	placement, err := s.placeReplicas(ctx, svc, replicas)
	if err != nil {
		return err
	}
	vols, err := s.prepareVolumes(withNode(ctx, placement[0]), svc)
	if err != nil {
		return fmt.Errorf("preparing volumes: %w", err)
	}
	for _, n := range distinctNodes(placement) {
		if err := ensureImage(ctx, n, image, log); err != nil {
			return err
		}
	}
	previous, err := s.liveDeployment(ctx, svc.ID)
	if err != nil && !errors.Is(err, errNotFound) {
		return err
	}

	container := appContainer(svc, d.ID)
	if cfg.PreDeploy != "" {
		log.step("running pre-deploy command: %s", cfg.PreDeploy)
		once := container + "-predeploy"
		args := append([]string{"run", "--rm", "--name", once}, containerArgs(svc, envFile, vols)...)
		err := docker(withNode(ctx, placement[0]), log, append(args, "--entrypoint", "/bin/sh", image, "-c", cfg.PreDeploy)...)
		if err != nil {
			docker(context.WithoutCancel(ctx), io.Discard, "rm", "-f", once)
			return fmt.Errorf("pre-deploy command failed (%w); the previous deployment keeps serving", err)
		}
	}

	// A scheduled job's deployment is just its image and config; runs start from it.
	if svc.Type == typeCron {
		if err := s.makeLive(context.WithoutCancel(ctx), d.ID, previous.ID); err != nil {
			return err
		}
		log.step("scheduled job ready: %q (UTC), next run %s", svc.Schedule, nextRun(svc.Schedule, time.Now().UTC()).Format(time.RFC3339))
		return nil
	}

	// Two containers writing one volume can corrupt it, so services with volumes (which
	// have one replica) stop the old deployment first, a short outage, and restart it if
	// the new one fails.
	var stopped []string
	if len(vols) > 0 && previous.ID != "" {
		log.step("the service has volumes: stopping deployment %s before starting the new one", previous.ID)
		if stopped, err = deploymentContainers(ctx, previous.ID); err != nil {
			return err
		}
		if len(stopped) > 0 {
			if err := docker(ctx, log, append([]string{"stop"}, stopped...)...); err != nil {
				return err
			}
		}
	}
	defer func() {
		if err != nil && len(stopped) > 0 {
			log.step("restarting the previous deployment %s", previous.ID)
			docker(context.WithoutCancel(ctx), io.Discard, append([]string{"start"}, stopped...)...)
		}
	}()

	defer func() {
		if err != nil {
			bg := context.WithoutCancel(ctx)
			log.step("last output:")
			docker(bg, log, "logs", "--tail", "50", container)
			removeDeploymentContainers(bg, d.ID)
		}
	}()
	// Starting and health-checking the containers is retried when the platform, not the
	// app, is what failed (a container vanished, a node didn't answer), on a fresh placement.
	for attempt := 1; ; attempt++ {
		var instances []Instance
		instances, err = s.startReplicas(ctx, d, svc, image, container, envFile, vols, cfg, placement, previous, log)
		if err == nil {
			d.Instances = instances
			break
		}
		if !isInfra(err) || ctx.Err() != nil || attempt == startAttempts {
			return err
		}
		log.step("the platform had a hiccup (%v): retrying (attempt %d of %d)", err, attempt+1, startAttempts)
		removeDeploymentContainers(context.WithoutCancel(ctx), d.ID)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 3 * time.Second):
		}
		if placement, err = s.placeReplicas(ctx, svc, replicas); err != nil {
			return err
		}
		for _, n := range distinctNodes(placement) {
			if err := ensureImage(ctx, n, image, log); err != nil {
				return err
			}
		}
	}

	// Switching traffic isn't cancellable: once the route moves, finish the job.
	bg := context.WithoutCancel(ctx)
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

// startReplicas starts a deployment's containers on their nodes and waits until each is
// healthy: an app answers HTTP, a worker stays up.
// An app replacing a live deployment of several replicas rolls: as each new replica turns
// healthy it takes one old replica's place in the route, so traffic moves over gradually.
func (s *server) startReplicas(ctx context.Context, d Deployment, svc Service, image, container, envFile string, vols []Volume, cfg *DeployConfig, placement []*node, previous Deployment, log deployLog) (instances []Instance, err error) {
	replicas := len(placement)
	rolling := svc.Type == typeApp && previous.ID != "" && len(previous.Instances) > 1 && replicas > 1 && !svc.Sleeping
	rolled := false
	defer func() {
		if err != nil && rolled { // back to the previous deployment alone
			s.putRoutes(context.WithoutCancel(ctx), svc, previous)
		}
	}()
	for i := range replicas {
		name := container
		if i > 0 {
			name = fmt.Sprintf("%s-%d", container, i)
		}
		n := placement[i]
		where := ""
		if n.remote() || svc.env.Cluster != localNode {
			where = " on " + n.ID
		}
		log.step("starting %s %s (replica %d of %d)%s with %d variables", svc.Type, name, i+1, replicas, where, len(cfg.Variables))
		port, err := s.start(withNode(ctx, n), d, svc, image, name, envFile, vols, cfg.StartCommand, log)
		if err != nil {
			return nil, err
		}
		instances = append(instances, Instance{Container: name, HostPort: port, Node: n.ID})
		if err := s.setInstances(ctx, d.ID, instances); err != nil {
			return nil, err
		}
	}
	for i, in := range instances {
		if svc.Type == typeApp {
			check := "any HTTP response on /"
			if svc.HealthcheckPath != "" {
				check = "a 2xx or 3xx from " + svc.HealthcheckPath
			}
			log.step("waiting for %s to answer HTTP on port %d: %s", in.Container, svc.listenPort(), check)
			err = waitHealthy(withNode(ctx, fleet.node(in.Node)), in.Container, hostPortAddr(fleet.node(in.Node), in.HostPort), svc.HealthcheckPath)
		} else {
			log.step("checking %s stays up for %s", in.Container, workerSettle)
			err = waitRunning(withNode(ctx, fleet.node(in.Node)), in.Container)
		}
		if err != nil {
			return nil, err
		}
		if rolling && i < replicas-1 {
			mixed := previous
			mixed.Instances = append(slices.Clone(instances[:i+1]), previous.Instances[min(i+1, len(previous.Instances)):]...)
			if err := s.putRoutes(context.WithoutCancel(ctx), svc, mixed); err == nil {
				rolled = true
				log.step("rolling: %d of %d new replicas serving", i+1, replicas)
			}
		}
	}
	return instances, nil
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

// buildConfig returns the variables for a Railpack build: hints from linked engines
// (e.g. the PHP extensions their clients need), then the service's whole environment,
// as on Railway. Frameworks like Laravel cache config at build time, so they need the
// real values then; the cost is that such a cache can end up in the image.
func (s *server) buildConfig(ctx context.Context, svc Service, vars map[string]string) ([]string, error) {
	links, err := s.links(ctx, svc)
	if err != nil {
		return nil, err
	}
	var hints []map[string]string
	for _, l := range links {
		if e, ok := engines.Get(l.Engine); ok {
			if h, ok := e.(engines.BuildHinter); ok {
				hints = append(hints, h.BuildHints())
			}
		}
	}
	merged := engines.MergeBuildHints(hints...)
	maps.Copy(merged, vars)
	var config []string
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		config = append(config, k+"="+merged[k])
	}
	return config, nil
}

// build turns src into an image: with the app's Dockerfile if it has one, otherwise
// with a Railpack plan (language auto-detection) fed to BuildKit.
// build makes image from src with the workspace's own builder (builders.go). cacheScope
// (the project) names its Railpack caches. It returns what the image runs (icons.go).
func (s *server) build(ctx context.Context, image, src string, config []string, wsID, cacheScope string, log deployLog) (string, error) {
	builder, err := ensureBuilder(ctx, wsID)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(src, "Dockerfile")); err == nil {
		log.step("building with Dockerfile")
		counter := newCacheCounter()
		err := docker(ctx, deployLog{io.MultiWriter(log, counter)}, "buildx", "build", "--builder", builder, "--progress=plain", "--load", "-t", image, src)
		if line := cacheLine(counter); line != "" && err == nil {
			log.step("%s", line)
		}
		if err != nil {
			return "", err
		}
		return guessRuntime(ctx, image), nil
	}

	log.step("no Dockerfile found, detecting the app with Railpack")
	plan, info := filepath.Join(src, "railpack-plan.json"), filepath.Join(src, "railpack-info.json")
	// Variables go to Railpack by name (--env KEY), their values in its environment, so
	// secrets never show in a process listing; it reads them from there.
	args := []string{"prepare", src, "--plan-out", plan, "--info-out", info, "--error-missing-start"}
	env := append(os.Environ(), "NO_COLOR=1")
	for _, kv := range config {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "RAILPACK_") {
			log.step("build config: %s=%s", k, v)
		}
		args, env = append(args, "--env", k), append(env, kv)
	}
	cmd := exec.CommandContext(ctx, s.railpack, args...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("railpack: %w", err)
	}
	runtime := runtimeFromInfo(info)
	if runtime != "" {
		log.step("detected %s", runtime)
	}

	if err := scopeCaches(plan, cacheScope); err != nil {
		return "", fmt.Errorf("railpack plan: %w", err)
	}
	log.step("building image")
	// BuildKit leaves secrets out of its cache keys, so without secrets-hash a layer that
	// baked in one environment's values (e.g. Laravel's config cache) would be reused in
	// another's build. Railpack's frontend uses the hash to invalidate those layers.
	secretsHash := sha256.Sum256([]byte(strings.Join(config, "\n")))
	build := exec.CommandContext(ctx, "docker", "buildx", "build", "--builder", builder, "--progress=plain",
		"--build-arg", "BUILDKIT_SYNTAX="+railpackFrontend,
		"--build-arg", "secrets-hash="+hex.EncodeToString(secretsHash[:]),
		"-f", plan, "-t", image, "--load")
	// Railpack plans read the variables given to prepare as BuildKit secrets.
	build.Env = os.Environ()
	for _, kv := range config {
		k, _, _ := strings.Cut(kv, "=")
		build.Args = append(build.Args, "--secret", "id="+k+",env="+k)
		build.Env = append(build.Env, kv)
	}
	build.Args = append(build.Args, src)
	counter := newCacheCounter()
	out := io.MultiWriter(log, counter)
	build.Stdout, build.Stderr = out, out
	err = build.Run()
	if line := cacheLine(counter); line != "" && err == nil {
		log.step("%s", line)
	}
	return runtime, err
}

// containerArgs are the docker run flags every container of a service gets: its
// environment's network, its name there, its env file, its volumes and labels.
func containerArgs(svc Service, envFile string, vols []Volume, labels ...string) []string {
	args := []string{"--network", envNetwork(svc.env), "--network-alias", svc.Name, "--env-file", envFile,
		"--label", "tarmac.project=" + svc.env.project.Name, "--label", "tarmac.environment=" + svc.env.ID,
		"--label", "tarmac.service=" + svc.ID, "--label", "tarmac.service.name=" + svc.Name}
	for _, l := range labels {
		args = append(args, "--label", l)
	}
	for _, v := range vols {
		args = append(args, "-v", volumeName(v)+":"+v.Path)
	}
	return args
}

// start runs a deployment's container. Apps also get a free host port for the edge
// router, which it returns.
func (s *server) start(ctx context.Context, d Deployment, svc Service, image, container, envFile string, vols []Volume, startCmd string, log deployLog) (int, error) {
	args := append(append([]string{"run", "-d", "--name", container, "--restart", "unless-stopped"}, limitArgs(svc)...),
		containerArgs(svc, envFile, vols, "tarmac.deployment="+d.ID)...)
	cmd := []string{image}
	if startCmd != "" {
		args = append(args, "--entrypoint", "/bin/sh")
		cmd = append(cmd, "-c", startCmd)
	}
	if svc.Type != typeApp {
		if err := docker(ctx, log, append(args, cmd...)...); err != nil {
			docker(context.WithoutCancel(ctx), io.Discard, "rm", "-f", container)
			return 0, infra(fmt.Errorf("starting container: %w", err))
		}
		return 0, nil
	}

	used, err := s.usedAppPorts(ctx)
	if err != nil {
		return 0, err
	}
	for range 5 {
		port := hostPortMin + rand.IntN(hostPortMax-hostPortMin+1)
		if used[port] {
			continue
		}
		// Loopback here (the edge router reaches it, other containers can't); on a remote
		// node, its VM-network address, which the edge reaches through the SSH tunnel.
		run := append(slices.Clone(args), "-p", fmt.Sprintf("%s:%d:%d", publishIP(nodeOrLocal(ctx)), port, svc.listenPort()))
		if err = docker(ctx, log, append(run, cmd...)...); err == nil {
			return port, nil
		}
		// A port clash leaves a created-but-unstarted container behind.
		docker(context.WithoutCancel(ctx), io.Discard, "rm", "-f", container)
	}
	return 0, infra(fmt.Errorf("starting container: %w", err))
}

// crashed reports whether a container has exited or restarted.
func crashed(ctx context.Context, container string) (bool, string, error) {
	state, err := dockerOutput(ctx, "inspect", "-f", "{{.State.Status}} {{.State.ExitCode}} {{.RestartCount}}", container)
	if goneContainer(err) {
		return false, "", infra(fmt.Errorf("%w: %s", errContainerGone, container))
	}
	if err != nil {
		return false, "", infra(fmt.Errorf("inspecting container: %w", err))
	}
	f := strings.Fields(state)
	if len(f) == 3 && (f[0] == "exited" || f[0] == "dead" || f[2] != "0") {
		return true, f[1], nil
	}
	return false, "", nil
}

// waitHealthy polls until the app answers: any HTTP response on /, or a 2xx/3xx from path
// if one is set. It fails if the app crashes or healthTimeout passes.
func waitHealthy(ctx context.Context, container, addr, path string) error {
	client := nodeHTTP // reaches remote nodes through the tunnel
	deadline := time.Now().Add(healthTimeout)
	last := "no response"
	misses := 0 // inspections in a row that didn't reach the node
	for time.Now().Before(deadline) {
		if dead, code, err := crashed(ctx, container); err != nil {
			if misses++; errors.Is(err, errContainerGone) || misses >= inspectMisses || ctx.Err() != nil {
				return err
			}
		} else if dead {
			return fmt.Errorf("app crashed (exit code %s) before answering HTTP", code)
		} else {
			misses = 0
		}
		url := fmt.Sprintf("http://%s%s", addr, path)
		if path == "" {
			url += "/"
		}
		if resp, err := client.Get(url); err == nil {
			resp.Body.Close()
			if path == "" || resp.StatusCode < 400 {
				return nil
			}
			last = resp.Status
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if path != "" {
		return fmt.Errorf("%s didn't return 2xx/3xx within %s (last: %s)", path, healthTimeout, last)
	}
	return fmt.Errorf("app didn't answer HTTP within %s; is it listening on $PORT?", healthTimeout)
}

// waitRunning checks a worker stays up for workerSettle.
func waitRunning(ctx context.Context, container string) error {
	deadline := time.Now().Add(workerSettle)
	misses := 0
	for {
		if dead, code, err := crashed(ctx, container); err != nil {
			if misses++; errors.Is(err, errContainerGone) || misses >= inspectMisses || ctx.Err() != nil {
				return err
			}
			deadline = deadline.Add(time.Second) // an unanswered check doesn't count towards settling
		} else if dead {
			return fmt.Errorf("worker exited (code %s); workers must keep running", code)
		} else {
			misses = 0
		}
		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// deploymentContainers lists the containers of a deployment's replicas.
// deploymentContainers names a deployment's containers, on every node.
func deploymentContainers(ctx context.Context, deploymentID string) ([]string, error) {
	return labelled(ctx, "label=tarmac.deployment="+deploymentID)
}

// labelled names the containers matching a docker ps filter, on every reachable node.
func labelled(ctx context.Context, filter string) ([]string, error) {
	var names []string
	for _, n := range fleet.all() {
		if !n.up.Load() {
			continue
		}
		out, err := dockerOutput(withNode(ctx, n), "ps", "-a", "--format", "{{.Names}}", "--filter", filter)
		if err != nil {
			return names, err
		}
		for _, name := range strings.Fields(out) {
			fleet.record(name, n)
			names = append(names, name)
		}
	}
	return names, nil
}

// removeContainers removes containers by name, each on its node.
func removeContainers(ctx context.Context, names []string) {
	byNode := map[*node][]string{}
	for _, name := range names {
		n := fleet.nodeOf(name)
		byNode[n] = append(byNode[n], name)
	}
	for n, group := range byNode {
		docker(withNode(ctx, n), io.Discard, append([]string{"rm", "-f"}, group...)...)
	}
}

func removeDeploymentContainers(ctx context.Context, deploymentID string) {
	if names, err := deploymentContainers(ctx, deploymentID); err == nil && len(names) > 0 {
		removeContainers(ctx, names)
	}
}

// ensureNetwork creates a Docker network if it doesn't exist yet.
func ensureNetwork(ctx context.Context, name string) error {
	if _, err := dockerOutput(ctx, "network", "inspect", name); err == nil {
		return nil
	}
	_, err := dockerOutput(ctx, "network", "create", "--label", "tarmac.network=environment", name)
	if err != nil && strings.Contains(err.Error(), "already exists") {
		return nil
	}
	return err
}

// fields splits a tab-separated line of docker --format output into n fields. Empty
// trailing fields (labels a container doesn't have) may have been trimmed away with the
// output's trailing whitespace, so short lines are padded.
func fields(line string, n int) []string {
	f := strings.SplitN(line, "\t", n)
	for len(f) < n {
		f = append(f, "")
	}
	return f
}

// docker runs a docker command on the right node (nodes.go).
// docker runs a docker command, writing its output to out. If the link to its node
// drops (the tunnel reconnecting), it waits for the node and tries again, twice at most.
func docker(ctx context.Context, out io.Writer, args ...string) error {
	for attempt := 0; ; attempt++ {
		var tail tailBuffer
		cmd := dockerCmd(ctx, args...)
		cmd.Stdout, cmd.Stderr = io.MultiWriter(out, &tail), io.MultiWriter(out, &tail)
		err := cmd.Run()
		if err == nil || attempt == 2 || !isNodeConnError(tail.String()) || !waitForNode(ctx, nodeOfCmd(ctx, args), nodeWait) {
			return err
		}
		slog.Warn("a node's link dropped mid-command; retrying", "cmd", args[0], "attempt", attempt+2)
	}
}

// tailBuffer keeps the last few KB written to it, for error checks on long output.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }

// dockerOutputOnce is dockerOutput without waiting for a node: for checking whether
// nodes answer at all (fleet.refresh), which mustn't stall on one that doesn't.
func dockerOutputOnce(ctx context.Context, args ...string) (string, error) {
	out, err := dockerCmd(ctx, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
	}
	return strings.TrimSpace(string(out)), nil
}

// dockerOutput runs a docker command and returns its output; like docker, it waits out
// a node whose link dropped and tries again.
func dockerOutput(ctx context.Context, args ...string) (string, error) {
	for attempt := 0; ; attempt++ {
		out, err := dockerCmd(ctx, args...).CombinedOutput()
		if err == nil {
			return strings.TrimSpace(string(out)), nil
		}
		if attempt == 2 || !isNodeConnError(string(out)) || !waitForNode(ctx, nodeOfCmd(ctx, args), nodeWait) {
			return "", fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
		}
		slog.Warn("a node's link dropped mid-command; retrying", "cmd", args[0], "attempt", attempt+2)
	}
}
