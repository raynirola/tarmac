// A BuildKit builder per environment. Docker's own builder shares one cache across every
// build on the host: layers, and cache mounts by name (including those a user's own
// Dockerfile declares). An environment's builds run in its own BuildKit container
// instead, so its cache is its own: no other workspace, and no other environment of the
// same project (a PR preview, a development environment), can plant files a production
// build then picks up. Each builder's cache is capped (BUILD_CACHE_MAX_PER_WORKSPACE,
// which now applies per environment), a builder is stopped after an hour without builds
// (it starts again on the next one), and removed with its cache after a day without
// any, or as soon as its environment is deleted (removeBuilder).
//
// A workspace runs at most BUILD_CONCURRENCY_PER_WORKSPACE builds at once (default 2);
// the rest wait their turn (buildQueue), so one tenant can't start builders without
// bound however many environments or deploys it starts.
//
// Builders pull public images through the pull-through mirrors in compose.yaml, so a new
// workspace's first build doesn't download Railpack's base images again: they're
// content-addressed, so sharing them is safe, unlike build caches.

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The BuildKit image builders run, and the version of their config.
const (
	buildkitImage  = "moby/buildkit:v0.34.0"
	builderVersion = "2" // bump when the builder's config changes; older builders are recreated
)

// builderSetup serialises creating and removing builders, and guards builderActive;
// builderUsed is when each was last used, for stopping idle ones.
var (
	builderSetup  sync.Mutex
	builderUsed   sync.Map           // builder name → time.Time of its last build
	builderActive = map[string]int{} // builder name → builds running on it
)

// builderRetention is how long a builder is kept without a build before it's removed
// with its cache (pruneBuilders).
const builderRetention = 24 * time.Hour

// builderIdle is how long a builder runs without a build before it's stopped.
const builderIdle = time.Hour

// builderName is the name of the builder of an environment in a workspace.
func builderName(wsID, envID string) string {
	id := func(s string) string { return strings.ToLower(strings.ReplaceAll(s, "_", "-")) }
	return "tarmac-" + id(wsID) + "-" + id(envID)
}

// builderMarker is the file holding the version of the config a builder was made with;
// its modification time is when the builder last started a build.
func builderMarker(name string) string {
	return filepath.Join(dataDir, "builders", name+".version")
}

// ensureBuilder returns the environment's builder, creating it on first use, and marks
// a build running on it until release is called: pruneBuilders neither stops nor
// removes a builder while a build runs on it.
func ensureBuilder(ctx context.Context, wsID, envID string) (name string, release func(), err error) {
	name = builderName(wsID, envID)
	builderUsed.Store(name, time.Now())
	builderSetup.Lock()
	defer builderSetup.Unlock()
	if err := createBuilder(ctx, name); err != nil {
		return "", nil, err
	}
	builderActive[name]++
	release = sync.OnceFunc(func() {
		builderSetup.Lock()
		defer builderSetup.Unlock()
		if _, ok := builderUsed.Load(name); ok { // not removed meanwhile (removeBuilder)
			builderUsed.Store(name, time.Now())
		}
		if builderActive[name]--; builderActive[name] <= 0 {
			delete(builderActive, name)
		}
	})
	return name, release, nil
}

// createBuilder makes the builder called name unless it exists with the current
// config. builderSetup must be held.
func createBuilder(ctx context.Context, name string) error {
	marker := builderMarker(name)
	now := time.Now()
	os.Chtimes(marker, now, now) // used now, for pruneBuilders; missing until it's made
	current, _ := os.ReadFile(marker)
	if docker(ctx, io.Discard, "buildx", "inspect", name) == nil {
		if string(current) == builderVersion {
			return nil
		}
		docker(ctx, io.Discard, "buildx", "rm", "-f", name) // made with an older config
	}
	config, err := builderConfig(ctx)
	if err != nil {
		return infra(err)
	}
	var out strings.Builder
	if err := docker(ctx, &out, "buildx", "create", "--name", name, "--driver", "docker-container",
		"--driver-opt", "image="+buildkitImage, "--buildkitd-config", config, "--bootstrap"); err != nil {
		return infra(fmt.Errorf("creating the environment's builder: %w: %s", err, lastLine(out.String())))
	}
	os.MkdirAll(filepath.Dir(marker), 0o755)
	os.WriteFile(marker, []byte(builderVersion), 0o644)
	slog.Info("created an environment builder", "builder", name)
	return nil
}

// removeBuilder removes the builder of a deleted environment with its cache, if it has
// one. A build still running on it fails; its environment is gone.
func removeBuilder(ctx context.Context, wsID, envID string) {
	name := builderName(wsID, envID)
	builderSetup.Lock()
	defer builderSetup.Unlock()
	dropBuilder(ctx, name)
}

// dropBuilder removes the builder called name and its cache (buildx rm keeps no state
// unless asked), and forgets it. builderSetup must be held.
func dropBuilder(ctx context.Context, name string) {
	if docker(ctx, io.Discard, "buildx", "inspect", name) != nil {
		os.Remove(builderMarker(name))
		builderUsed.Delete(name)
		return // never made, or already gone
	}
	if err := docker(ctx, io.Discard, "buildx", "rm", "-f", name); err != nil {
		slog.Warn("removing a builder", "builder", name, "err", err)
		return
	}
	os.Remove(builderMarker(name))
	builderUsed.Delete(name)
	slog.Info("removed an environment builder", "builder", name)
}

// dataDir is where builder configs live; set at start-up.
var dataDir = "var"

// builderConfig writes BuildKit's config: pull ghcr.io and Docker Hub through the
// mirrors, reached at the Docker bridge's gateway (builders run on the default bridge).
func builderConfig(ctx context.Context) (string, error) {
	gw, err := dockerOutput(ctx, "network", "inspect", "bridge", "-f", "{{(index .IPAM.Config 0).Gateway}}")
	if err != nil {
		return "", infra(fmt.Errorf("finding the Docker gateway for the image mirrors: %w", err))
	}
	ghcr, hub := gw+":"+env("MIRROR_GHCR_PORT", "5051"), gw+":"+env("MIRROR_HUB_PORT", "5052")
	config := fmt.Sprintf(`[registry."ghcr.io"]
  mirrors = [%q]
[registry."docker.io"]
  mirrors = [%q]
[registry.%q]
  http = true
[registry.%q]
  http = true
`, ghcr, hub, ghcr, hub)
	path := filepath.Join(dataDir, "builders", "buildkitd.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, []byte(config), 0o644)
}

// pruneBuilders caps each builder's cache, stops idle ones and removes those unused for
// builderRetention, including any left from when builders were per workspace. A
// builder a build is running on is left alone.
func pruneBuilders(ctx context.Context) {
	out, err := dockerOutput(ctx, "buildx", "ls", "--format", "{{.Name}}")
	if err != nil {
		return
	}
	limit := env("BUILD_CACHE_MAX_PER_WORKSPACE", "5gb")
	for _, name := range strings.Fields(out) {
		if !strings.HasPrefix(name, "tarmac-ws-") {
			continue
		}
		if pruneIdleBuilder(ctx, name, time.Now()) {
			continue
		}
		docker(ctx, io.Discard, "buildx", "prune", "--builder", name, "-f", "--filter", "until=168h")
		docker(ctx, io.Discard, "buildx", "prune", "--builder", name, "-f", "--max-used-space", limit)
	}
}

// pruneIdleBuilder removes the builder called name if it has expired, or stops it
// after builderIdle without a build, unless a build is running on it. It says whether
// the builder was removed.
func pruneIdleBuilder(ctx context.Context, name string, now time.Time) bool {
	builderSetup.Lock()
	defer builderSetup.Unlock()
	if builderActive[name] > 0 {
		return false
	}
	if builderExpired(name, now) {
		dropBuilder(ctx, name)
		return true
	}
	if last, ok := builderUsed.Load(name); !ok || now.Sub(last.(time.Time)) > builderIdle {
		docker(ctx, io.Discard, "buildx", "stop", name)
	}
	return false
}

// builderExpired says a builder has gone builderRetention without starting a build, by
// its marker's time (ensureBuilder; no marker counts as unused), or isn't an
// environment's (a workspace-wide builder from before, which no build uses any more).
// One that started a build since the API started is kept for the retention either way.
func builderExpired(name string, now time.Time) bool {
	if last, ok := builderUsed.Load(name); ok && now.Sub(last.(time.Time)) < builderRetention {
		return false
	}
	if !strings.Contains(name, "-env-") {
		return true
	}
	info, err := os.Stat(builderMarker(name))
	return err != nil || now.Sub(info.ModTime()) > builderRetention
}

// buildQueue holds each workspace's builds to at most a few at once; the rest wait,
// in the order they came, for a running one to finish.
type buildQueue struct {
	mu    sync.Mutex
	limit func() int
	slots map[string]*buildSlots
}

// buildSlots are a workspace's places for running builds, and how many builds hold or
// wait for one.
type buildSlots struct {
	running chan struct{}
	users   int
}

// builds is the platform's buildQueue.
var builds = &buildQueue{limit: buildConcurrency, slots: map[string]*buildSlots{}}

// buildConcurrency is how many builds a workspace runs at once:
// BUILD_CONCURRENCY_PER_WORKSPACE, default 2.
func buildConcurrency() int {
	n, err := strconv.Atoi(env("BUILD_CONCURRENCY_PER_WORKSPACE", "2"))
	if err != nil || n < 1 {
		return 2
	}
	return n
}

// acquire waits for one of the workspace's places for a build, calling waiting first
// if none is free, and returns a release that frees it. It gives up when ctx ends.
func (q *buildQueue) acquire(ctx context.Context, wsID string, waiting func()) (release func(), err error) {
	q.mu.Lock()
	slots := q.slots[wsID]
	if slots == nil {
		slots = &buildSlots{running: make(chan struct{}, q.limit())}
		q.slots[wsID] = slots
	}
	slots.users++
	q.mu.Unlock()
	leave := func() {
		q.mu.Lock()
		if slots.users--; slots.users == 0 {
			delete(q.slots, wsID)
		}
		q.mu.Unlock()
	}
	select {
	case slots.running <- struct{}{}:
	default:
		if waiting != nil {
			waiting()
		}
		select {
		case slots.running <- struct{}{}:
		case <-ctx.Done():
			leave()
			return nil, ctx.Err()
		}
	}
	return sync.OnceFunc(func() {
		<-slots.running
		leave()
	}), nil
}
