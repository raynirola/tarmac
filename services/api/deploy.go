package main

import (
	"bytes"
	"context"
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
	"sync"
	"time"

	"neocloud/api/engines"
)

const (
	appPort          = 8080 // apps listen on $PORT, which is always this inside the container
	hostPortMin      = 20000
	hostPortMax      = 29999
	healthTimeout    = 90 * time.Second
	railpackFrontend = "ghcr.io/railwayapp/railpack-frontend:v0.43.0" // keep in step with scripts/install-railpack.sh
)

// deployLog is the build-and-deploy log a user sees in the CLI and dashboard.
type deployLog struct{ io.Writer }

func (l deployLog) step(format string, args ...any) {
	fmt.Fprintf(l, "==> "+format+"\n", args...)
}

func (s *server) logPath(id string) string {
	return filepath.Join(s.dataDir, "logs", id+".log")
}

func (s *server) lockApp(name string) *sync.Mutex {
	mu, _ := s.deployLocks.LoadOrStore(name, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// runDeployment builds src, starts it, and switches the app's route to it once it answers HTTP.
// With src empty it redeploys the live image instead, e.g. after a config change (reason).
// It runs in the background after the request that created d returns.
func (s *server) runDeployment(d Deployment, src, reason string) {
	ctx := context.Background()
	if src != "" {
		defer os.RemoveAll(src)
	}

	mu := s.lockApp(d.Project)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.OpenFile(s.logPath(d.ID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		s.setStatus(ctx, d.ID, statusFailed, err.Error())
		return
	}
	defer f.Close()
	log := deployLog{f}
	if reason != "" {
		log.step("redeploying: %s", reason)
	}

	if err := s.deploy(ctx, d, src, log); err != nil {
		log.step("deploy failed: %v", err)
		if err := s.setStatus(ctx, d.ID, statusFailed, err.Error()); err != nil {
			slog.Error("marking deployment failed", "id", d.ID, "err", err)
		}
	}
}

func (s *server) deploy(ctx context.Context, d Deployment, src string, log deployLog) error {
	var image string
	if src == "" {
		// Resolved under the app lock, so a deploy that finished while we waited isn't rolled back.
		live, err := s.liveDeployment(ctx, d.Project)
		if err != nil {
			return fmt.Errorf("finding the live image to redeploy: %w", err)
		}
		image = live.Image
		log.step("reusing image %s", image)
	} else {
		if err := s.setStatus(ctx, d.ID, statusBuilding, ""); err != nil {
			return err
		}
		image = fmt.Sprintf("neo/%s:%s", d.Project, d.ID)
		config, err := s.buildConfig(ctx, d.Project)
		if err != nil {
			return err
		}
		if err := s.build(ctx, image, src, config, log); err != nil {
			return fmt.Errorf("build: %w", err)
		}
	}
	if err := s.setImage(ctx, d.ID, image); err != nil {
		return err
	}

	if err := s.setStatus(ctx, d.ID, statusDeploying, ""); err != nil {
		return err
	}
	envFile, cleanup, nvars, err := s.containerEnv(ctx, d.Project)
	if err != nil {
		return err
	}
	defer cleanup()

	command, err := s.preDeploy(ctx, d.Project)
	if err != nil {
		return err
	}
	if command != "" {
		log.step("running pre-deploy command: %s", command)
		err := docker(ctx, log, "run", "--rm", "--label", "neo.app="+d.Project,
			"--network", appNetwork(d.Project), "--env-file", envFile,
			"--entrypoint", "/bin/sh", image, "-c", command)
		if err != nil {
			return fmt.Errorf("pre-deploy command failed (%w); the previous deployment keeps serving", err)
		}
	}

	container := fmt.Sprintf("neo-%s-%s", d.Project, d.ID)
	log.step("starting container %s with %d environment variables", container, nvars)
	port, err := s.start(ctx, d, image, container, envFile, log)
	if err != nil {
		return err
	}
	if err := s.setContainer(ctx, d.ID, container, port); err != nil {
		return err
	}

	log.step("waiting for the app to answer HTTP on $PORT (%d)", appPort)
	if err := waitHealthy(ctx, container, port); err != nil {
		log.step("last app output:")
		docker(ctx, log, "logs", "--tail", "50", container)
		docker(ctx, io.Discard, "rm", "-f", container)
		return err
	}

	previous, err := s.liveDeployment(ctx, d.Project)
	if err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	if _, err := s.routes.Put(ctx, d.Project, []byte(fmt.Sprintf("127.0.0.1:%d", port))); err != nil {
		return fmt.Errorf("updating route: %w", err)
	}
	if err := s.setStatus(ctx, d.ID, statusLive, ""); err != nil {
		return err
	}
	if previous.ID != "" {
		log.step("stopping previous deployment %s", previous.ID)
		docker(ctx, io.Discard, "rm", "-f", previous.Container)
		if err := s.setStatus(ctx, previous.ID, statusSuperseded, ""); err != nil {
			slog.Error("marking deployment superseded", "id", previous.ID, "err", err)
		}
	}
	log.step("live at %s", s.appURL(d.Project))
	return nil
}

// buildConfig returns the variables for an app's Railpack build: hints from its attached
// databases' engines (e.g. the PHP extensions their clients need), then the app's whole
// environment, as on Railway. Frameworks like Laravel cache config at build time, so they
// need the real values then; the cost is that such a cache can end up in the image.
func (s *server) buildConfig(ctx context.Context, project string) ([]string, error) {
	atts, err := s.attachments(ctx, project)
	if err != nil {
		return nil, err
	}
	var hints []map[string]string
	for _, a := range atts {
		if e, ok := engines.Get(a.Type); ok {
			if h, ok := e.(engines.BuildHinter); ok {
				hints = append(hints, h.BuildHints())
			}
		}
	}
	merged := engines.MergeBuildHints(hints...)

	vars, err := s.appEnv(ctx, project)
	if err != nil {
		return nil, err
	}
	for _, v := range vars {
		merged[v.Key] = v.Value
	}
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
	build := exec.CommandContext(ctx, "docker", "buildx", "build", "--progress=plain",
		"--build-arg", "BUILDKIT_SYNTAX="+railpackFrontend, "-f", plan, "-t", image, "--load")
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

// containerEnv writes the app's environment to an env file and makes sure its
// private network exists: everything a container of the app needs to run.
func (s *server) containerEnv(ctx context.Context, project string) (envFile string, cleanup func(), n int, err error) {
	vars, err := s.appEnv(ctx, project)
	if err != nil {
		return "", nil, 0, err
	}
	env := make(map[string]string, len(vars))
	for _, v := range vars {
		env[v.Key] = v.Value
	}
	if err := ensureNetwork(ctx, appNetwork(project)); err != nil {
		return "", nil, 0, fmt.Errorf("creating app network: %w", err)
	}
	envFile, cleanup, err = writeEnvFile(env)
	return envFile, cleanup, len(env), err
}

// start runs the image on the app's private network and a free host port, and returns that port.
func (s *server) start(ctx context.Context, d Deployment, image, container, envFile string, log deployLog) (int, error) {
	used, err := s.usedPorts(ctx)
	if err != nil {
		return 0, err
	}
	for range 5 {
		port := hostPortMin + rand.IntN(hostPortMax-hostPortMin+1)
		if used[port] {
			continue
		}
		err = docker(ctx, log, "run", "-d", "--name", container,
			"--restart", "unless-stopped", "--memory", "512m", "--cpus", "1",
			"--label", "neo.app="+d.Project, "--label", "neo.deployment="+d.ID,
			"--network", appNetwork(d.Project), "--env-file", envFile,
			"-p", fmt.Sprintf("%d:%d", port, appPort), image)
		if err == nil {
			return port, nil
		}
		// A port clash leaves a created-but-unstarted container behind.
		docker(ctx, io.Discard, "rm", "-f", container)
	}
	return 0, fmt.Errorf("starting container: %w", err)
}

// waitHealthy polls until the app answers any HTTP response, it crashes, or healthTimeout passes.
func waitHealthy(ctx context.Context, container string, port int) error {
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(healthTimeout)
	for time.Now().Before(deadline) {
		state, err := dockerOutput(ctx, "inspect", "-f", "{{.State.Status}} {{.State.ExitCode}} {{.RestartCount}}", container)
		if err != nil {
			return fmt.Errorf("inspecting container: %w", err)
		}
		fields := strings.Fields(state)
		if len(fields) == 3 && (fields[0] == "exited" || fields[0] == "dead" || fields[2] != "0") {
			return fmt.Errorf("app crashed (exit code %s) before answering HTTP", fields[1])
		}
		if resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", port)); err == nil {
			resp.Body.Close()
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("app didn't answer HTTP within %s; is it listening on $PORT?", healthTimeout)
}

// destroyProject stops all of an app's containers, removes its route and deletes its records.
func (s *server) destroyProject(ctx context.Context, name string) error {
	mu := s.lockApp(name)
	mu.Lock()
	defer mu.Unlock()

	containers, err := s.projectContainers(ctx, name)
	if err != nil {
		return err
	}
	for _, c := range containers {
		docker(ctx, io.Discard, "rm", "-f", c)
	}
	atts, err := s.attachments(ctx, name)
	if err != nil {
		return err
	}
	for _, a := range atts {
		if a.db.Container != "" {
			docker(ctx, io.Discard, "network", "disconnect", "-f", appNetwork(name), a.db.Container)
		}
	}
	docker(ctx, io.Discard, "network", "rm", appNetwork(name))
	if err := s.routes.Delete(ctx, name); err != nil {
		return fmt.Errorf("removing route: %w", err)
	}
	return s.deleteProject(ctx, name)
}

// recoverInterrupted fails deploys and database provisioning that were mid-flight
// when the API last stopped, and removes the containers they had started.
func (s *server) recoverInterrupted(ctx context.Context) error {
	containers, err := s.failInterrupted(ctx)
	if err != nil {
		return err
	}
	dbContainers, err := s.failInterruptedDatabases(ctx)
	for _, c := range append(containers, dbContainers...) {
		if c != "" {
			docker(ctx, io.Discard, "rm", "-f", c)
		}
	}
	return err
}

func appNetwork(project string) string { return "neo-app-" + project }

// ensureNetwork creates a Docker network if it doesn't exist yet.
func ensureNetwork(ctx context.Context, name string) error {
	if _, err := dockerOutput(ctx, "network", "inspect", name); err == nil {
		return nil
	}
	_, err := dockerOutput(ctx, "network", "create", "--label", "neo.network=app", name)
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
