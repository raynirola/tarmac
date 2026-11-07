// A BuildKit builder per environment. Docker's own builder shares one cache across every
// build on the host: layers, and cache mounts by name (including those a user's own
// Dockerfile declares). An environment's builds run in its own BuildKit container
// instead, so its cache is its own: no other workspace, and no other environment of the
// same project (a PR preview, a development environment), can plant files a production
// build then picks up. Each builder's cache is capped (BUILD_CACHE_MAX_PER_WORKSPACE,
// which now applies per environment), a builder is stopped after an hour without builds
// (it starts again on the next one), and removed with its cache after a week without
// any (the environment may be gone, as previews are).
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
	"strings"
	"sync"
	"time"
)

// The BuildKit image builders run, and the version of their config.
const (
	buildkitImage  = "moby/buildkit:v0.34.0"
	builderVersion = "2" // bump when the builder's config changes; older builders are recreated
)

// builderSetup serialises creating builders; builderUsed is when each was last used,
// for stopping idle ones.
var (
	builderSetup sync.Mutex
	builderUsed  sync.Map // builder name → time.Time of its last build
)

// builderRetention is how long a builder is kept without a build before it's removed
// with its cache; build cache older than this is dropped anyway (pruneBuilders).
const builderRetention = 7 * 24 * time.Hour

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

// ensureBuilder returns the environment's builder, creating it on first use.
func ensureBuilder(ctx context.Context, wsID, envID string) (string, error) {
	name := builderName(wsID, envID)
	builderUsed.Store(name, time.Now())
	builderSetup.Lock()
	defer builderSetup.Unlock()
	marker := builderMarker(name)
	now := time.Now()
	os.Chtimes(marker, now, now) // used now, for pruneBuilders; missing until it's made
	current, _ := os.ReadFile(marker)
	if docker(ctx, io.Discard, "buildx", "inspect", name) == nil {
		if string(current) == builderVersion {
			return name, nil
		}
		docker(ctx, io.Discard, "buildx", "rm", "-f", name) // made with an older config
	}
	config, err := builderConfig(ctx)
	if err != nil {
		return "", infra(err)
	}
	var out strings.Builder
	if err := docker(ctx, &out, "buildx", "create", "--name", name, "--driver", "docker-container",
		"--driver-opt", "image="+buildkitImage, "--buildkitd-config", config, "--bootstrap"); err != nil {
		return "", infra(fmt.Errorf("creating the environment's builder: %w: %s", err, lastLine(out.String())))
	}
	os.MkdirAll(filepath.Dir(marker), 0o755)
	os.WriteFile(marker, []byte(builderVersion), 0o644)
	slog.Info("created an environment builder", "workspace", wsID, "environment", envID, "builder", name)
	return name, nil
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
// builderRetention, including any left from when builders were per workspace.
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
		if builderExpired(name, time.Now()) {
			if err := docker(ctx, io.Discard, "buildx", "rm", "-f", name); err == nil {
				os.Remove(builderMarker(name))
				builderUsed.Delete(name)
			}
			continue
		}
		docker(ctx, io.Discard, "buildx", "prune", "--builder", name, "-f", "--filter", "until=168h")
		docker(ctx, io.Discard, "buildx", "prune", "--builder", name, "-f", "--max-used-space", limit)
		last, ok := builderUsed.Load(name)
		if !ok || time.Since(last.(time.Time)) > time.Hour {
			docker(ctx, io.Discard, "buildx", "stop", name)
		}
	}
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
