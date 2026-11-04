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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"neocloud/api/engines"
)

const (
	appPort          = 8080 // apps listen on $PORT, which is always this inside the container
	hostPortMin      = 20000
	hostPortMax      = 29999
	healthTimeout    = 90 * time.Second
	workerSettle     = 5 * time.Second                                // a worker that stays up this long counts as healthy
	railpackFrontend = "ghcr.io/railwayapp/railpack-frontend:v0.43.0" // keep in step with scripts/install-railpack.sh
)

// deployPlan says what a deployment runs.
type deployPlan struct {
	src    string        // uploaded source to build; empty reuses an image
	image  string        // image to reuse; empty means the live one
	config *DeployConfig // exact config to run (rollback); nil resolves the current one
	reason string        // shown at the top of the log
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
func (s *server) startDeployment(ctx context.Context, svc Service, trigger, rollbackOf string, plan deployPlan) (*Deployment, error) {
	d, err := s.createDeployment(ctx, svc, trigger, plan.reason, rollbackOf)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	s.inFlight.Store(d.ID, inFlightDeploy{svc.ID, cancel})
	go func() {
		defer s.inFlight.Delete(d.ID)
		defer cancel()
		s.runDeployment(runCtx, d, svc.ID, plan)
	}()
	return &d, nil
}

// release redeploys a service's live image with its current config, e.g. after a
// variable change. It returns nil if nothing is live; the next deploy picks the change up.
func (s *server) release(ctx context.Context, svc Service, reason string) (*Deployment, error) {
	if _, err := s.liveDeployment(ctx, svc.ID); errors.Is(err, errNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return s.startDeployment(ctx, svc, "config", "", deployPlan{reason: reason})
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
	if plan.src != "" {
		defer os.RemoveAll(plan.src)
	}
	f, err := os.OpenFile(s.logPath(d.ID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		s.setStatus(bg, d.ID, statusFailed, err.Error())
		return
	}
	defer f.Close()
	log := deployLog{f}
	if plan.reason != "" {
		log.step("%s", plan.reason)
	}

	unlock, err := s.lockService(ctx, serviceID)
	if err == nil {
		defer unlock()
		err = s.deploy(ctx, d, serviceID, plan, log)
	}
	if err == nil {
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
}

func (s *server) deploy(ctx context.Context, d Deployment, serviceID string, plan deployPlan, log deployLog) (err error) {
	// Reload under the lock, so settings changed while we waited apply.
	svc, err := s.serviceByID(ctx, serviceID)
	if err != nil {
		return err
	}

	cfg := plan.config
	if cfg == nil {
		cfg, err = s.currentConfig(ctx, svc)
		if err != nil {
			return err
		}
	}
	if err := s.setConfig(ctx, d.ID, *cfg); err != nil {
		return err
	}

	image := plan.image
	switch {
	case plan.src != "":
		if err := s.setStatus(ctx, d.ID, statusBuilding, ""); err != nil {
			return err
		}
		image = imageName(svc, d.ID)
		buildEnv, err := s.buildConfig(ctx, svc, cfg.Variables)
		if err != nil {
			return err
		}
		if err := s.build(ctx, image, plan.src, buildEnv, log); err != nil {
			return fmt.Errorf("build: %w", err)
		}
	case image == "":
		live, err := s.liveDeployment(ctx, svc.ID)
		if err != nil {
			return fmt.Errorf("finding the live image to redeploy: %w", err)
		}
		image = live.Image
		log.step("reusing image %s", image)
	default:
		log.step("restoring image %s and the configuration of deployment %s", image, d.RollbackOf)
	}
	if err := s.setImage(ctx, d.ID, image); err != nil {
		return err
	}

	if err := s.setStatus(ctx, d.ID, statusDeploying, ""); err != nil {
		return err
	}
	envFile, cleanup, err := writeEnvFile(cfg.Variables)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := ensureNetwork(ctx, envNetwork(svc.env)); err != nil {
		return fmt.Errorf("creating environment network: %w", err)
	}

	container := appContainer(svc, d.ID)
	if cfg.PreDeploy != "" {
		log.step("running pre-deploy command: %s", cfg.PreDeploy)
		once := container + "-predeploy"
		err := docker(ctx, log, "run", "--rm", "--name", once, "--label", "neo.service="+svc.ID,
			"--network", envNetwork(svc.env), "--env-file", envFile, "--entrypoint", "/bin/sh", image, "-c", cfg.PreDeploy)
		if err != nil {
			docker(context.WithoutCancel(ctx), io.Discard, "rm", "-f", once)
			return fmt.Errorf("pre-deploy command failed (%w); the previous deployment keeps serving", err)
		}
	}

	log.step("starting %s %s with %d variables", svc.Type, container, len(cfg.Variables))
	port, err := s.start(ctx, d, svc, image, container, envFile, cfg.StartCommand, log)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			bg := context.WithoutCancel(ctx)
			log.step("last output:")
			docker(bg, log, "logs", "--tail", "50", container)
			docker(bg, io.Discard, "rm", "-f", container)
		}
	}()
	if err := s.setContainer(ctx, d.ID, container, port); err != nil {
		return err
	}
	if svc.Type == typeApp {
		log.step("waiting for the app to answer HTTP on $PORT (%d)", appPort)
		err = waitHealthy(ctx, container, port)
	} else {
		log.step("checking the worker stays up for %s", workerSettle)
		err = waitRunning(ctx, container)
	}
	if err != nil {
		return err
	}

	// Switching traffic isn't cancellable: once the route moves, finish the job.
	bg := context.WithoutCancel(ctx)
	previous, err := s.liveDeployment(bg, svc.ID)
	if err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	if svc.Type == typeApp {
		if _, err := s.routes.Put(bg, svc.Domain, []byte(fmt.Sprintf("127.0.0.1:%d", port))); err != nil {
			return fmt.Errorf("updating route: %w", err)
		}
	}
	if err := s.promote(bg, d.ID, previous.ID); err != nil {
		return err
	}
	if previous.ID != "" {
		log.step("stopping previous deployment %s", previous.ID)
		docker(bg, io.Discard, "rm", "-f", previous.Container)
	}
	if svc.Type == typeApp {
		log.step("live at %s", s.appURL(svc.Domain))
	} else {
		log.step("worker running")
	}
	return nil
}

// currentConfig is what a service would deploy with now.
func (s *server) currentConfig(ctx context.Context, svc Service) (*DeployConfig, error) {
	env, err := s.serviceEnv(ctx, svc)
	if err != nil {
		return nil, err
	}
	vars := make(map[string]string, len(env))
	for _, v := range env {
		vars[v.Key] = v.Value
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
func (s *server) build(ctx context.Context, image, src string, config []string, log deployLog) error {
	if _, err := os.Stat(filepath.Join(src, "Dockerfile")); err == nil {
		log.step("building with Dockerfile")
		return docker(ctx, log, "build", "--progress=plain", "-t", image, src)
	}

	log.step("no Dockerfile found, detecting the app with Railpack")
	plan := filepath.Join(src, "railpack-plan.json")
	args := []string{"prepare", src, "--plan-out", plan, "--error-missing-start"}
	for _, kv := range config {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "RAILPACK_") {
			log.step("build config: %s=%s", k, v)
		}
		args = append(args, "--env", kv)
	}
	cmd := exec.CommandContext(ctx, s.railpack, args...)
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("railpack: %w", err)
	}

	log.step("building image")
	// BuildKit leaves secrets out of its cache keys, so without secrets-hash a layer that
	// baked in one environment's values (e.g. Laravel's config cache) would be reused in
	// another's build. Railpack's frontend uses the hash to invalidate those layers.
	secretsHash := sha256.Sum256([]byte(strings.Join(config, "\n")))
	build := exec.CommandContext(ctx, "docker", "buildx", "build", "--progress=plain",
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
	build.Stdout, build.Stderr = log, log
	return build.Run()
}

// start runs a deployment's container on its environment's private network, under the
// service's name. Apps also get a free host port for the edge router, which it returns.
func (s *server) start(ctx context.Context, d Deployment, svc Service, image, container, envFile, startCmd string, log deployLog) (int, error) {
	args := []string{"run", "-d", "--name", container, "--restart", "unless-stopped", "--memory", "512m", "--cpus", "1",
		"--network", envNetwork(svc.env), "--network-alias", svc.Name, "--env-file", envFile,
		"--label", "neo.project=" + svc.env.project.Name, "--label", "neo.environment=" + svc.env.ID,
		"--label", "neo.service.name=" + svc.Name,
		"--label", "neo.service=" + svc.ID, "--label", "neo.deployment=" + d.ID}
	cmd := []string{image}
	if startCmd != "" {
		args = append(args, "--entrypoint", "/bin/sh")
		cmd = append(cmd, "-c", startCmd)
	}
	if svc.Type != typeApp {
		return 0, docker(ctx, log, append(args, cmd...)...)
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
		run := append(slices.Clone(args), "-p", fmt.Sprintf("%d:%d", port, appPort))
		if err = docker(ctx, log, append(run, cmd...)...); err == nil {
			return port, nil
		}
		// A port clash leaves a created-but-unstarted container behind.
		docker(context.WithoutCancel(ctx), io.Discard, "rm", "-f", container)
	}
	return 0, fmt.Errorf("starting container: %w", err)
}

// crashed reports whether a container has exited or restarted.
func crashed(ctx context.Context, container string) (bool, string, error) {
	state, err := dockerOutput(ctx, "inspect", "-f", "{{.State.Status}} {{.State.ExitCode}} {{.RestartCount}}", container)
	if err != nil {
		return false, "", fmt.Errorf("inspecting container: %w", err)
	}
	f := strings.Fields(state)
	if len(f) == 3 && (f[0] == "exited" || f[0] == "dead" || f[2] != "0") {
		return true, f[1], nil
	}
	return false, "", nil
}

// waitHealthy polls until the app answers any HTTP response, it crashes, or healthTimeout passes.
func waitHealthy(ctx context.Context, container string, port int) error {
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(healthTimeout)
	for time.Now().Before(deadline) {
		if dead, code, err := crashed(ctx, container); err != nil {
			return err
		} else if dead {
			return fmt.Errorf("app crashed (exit code %s) before answering HTTP", code)
		}
		if resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", port)); err == nil {
			resp.Body.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("app didn't answer HTTP within %s; is it listening on $PORT?", healthTimeout)
}

// waitRunning checks a worker stays up for workerSettle.
func waitRunning(ctx context.Context, container string) error {
	deadline := time.Now().Add(workerSettle)
	for {
		if dead, code, err := crashed(ctx, container); err != nil {
			return err
		} else if dead {
			return fmt.Errorf("worker exited (code %s); workers must keep running", code)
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

// ensureNetwork creates a Docker network if it doesn't exist yet.
func ensureNetwork(ctx context.Context, name string) error {
	if _, err := dockerOutput(ctx, "network", "inspect", name); err == nil {
		return nil
	}
	_, err := dockerOutput(ctx, "network", "create", "--label", "neo.network=environment", name)
	if err != nil && strings.Contains(err.Error(), "already exists") {
		return nil
	}
	return err
}

func docker(ctx context.Context, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

func dockerOutput(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
	}
	return strings.TrimSpace(string(out)), nil
}
