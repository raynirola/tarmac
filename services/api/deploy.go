package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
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
// It runs in the background after the upload request returns.
func (s *server) runDeployment(d Deployment, src string) {
	ctx := context.Background()
	defer os.RemoveAll(src)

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

	if err := s.deploy(ctx, d, src, log); err != nil {
		log.step("deploy failed: %v", err)
		if err := s.setStatus(ctx, d.ID, statusFailed, err.Error()); err != nil {
			slog.Error("marking deployment failed", "id", d.ID, "err", err)
		}
	}
}

func (s *server) deploy(ctx context.Context, d Deployment, src string, log deployLog) error {
	if err := s.setStatus(ctx, d.ID, statusBuilding, ""); err != nil {
		return err
	}
	image := fmt.Sprintf("neo/%s:%s", d.Project, d.ID)
	if err := s.build(ctx, image, src, log); err != nil {
		return fmt.Errorf("build: %w", err)
	}
	if err := s.setImage(ctx, d.ID, image); err != nil {
		return err
	}

	if err := s.setStatus(ctx, d.ID, statusDeploying, ""); err != nil {
		return err
	}
	container := fmt.Sprintf("neo-%s-%s", d.Project, d.ID)
	port, err := s.start(ctx, d, image, container, log)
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

// build turns src into an image: with the app's Dockerfile if it has one, otherwise
// with a Railpack plan (language auto-detection) fed to BuildKit.
func (s *server) build(ctx context.Context, image, src string, log deployLog) error {
	if _, err := os.Stat(filepath.Join(src, "Dockerfile")); err == nil {
		log.step("building with Dockerfile")
		return docker(ctx, log, "build", "--progress=plain", "-t", image, src)
	}

	log.step("no Dockerfile found, detecting the app with Railpack")
	plan := filepath.Join(src, "railpack-plan.json")
	cmd := exec.CommandContext(ctx, s.railpack, "prepare", src, "--plan-out", plan, "--error-missing-start")
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("railpack: %w", err)
	}
	log.step("building image")
	return docker(ctx, log, "buildx", "build", "--progress=plain",
		"--build-arg", "BUILDKIT_SYNTAX="+railpackFrontend, "-f", plan, "-t", image, "--load", src)
}

// start runs the image on a free host port and returns that port.
func (s *server) start(ctx context.Context, d Deployment, image, container string, log deployLog) (int, error) {
	used, err := s.usedPorts(ctx)
	if err != nil {
		return 0, err
	}
	log.step("starting container %s", container)
	for range 5 {
		port := hostPortMin + rand.IntN(hostPortMax-hostPortMin+1)
		if used[port] {
			continue
		}
		err = docker(ctx, log, "run", "-d", "--name", container,
			"--restart", "unless-stopped", "--memory", "512m", "--cpus", "1",
			"--label", "neo.app="+d.Project, "--label", "neo.deployment="+d.ID,
			"-e", fmt.Sprintf("PORT=%d", appPort), "-p", fmt.Sprintf("%d:%d", port, appPort), image)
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
	if err := s.routes.Delete(ctx, name); err != nil {
		return fmt.Errorf("removing route: %w", err)
	}
	return s.deleteProject(ctx, name)
}

// recoverInterrupted fails deploys that were mid-flight when the API last stopped.
func (s *server) recoverInterrupted(ctx context.Context) error {
	containers, err := s.failInterrupted(ctx)
	for _, c := range containers {
		if c != "" {
			docker(ctx, io.Discard, "rm", "-f", c)
		}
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
