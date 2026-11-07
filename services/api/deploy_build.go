// Deployment builds: turning a source directory into an image, with the app's own
// Dockerfile or a Railpack plan, through the workspace's builder (builders.go). Build
// caching is in buildcache.go; starting the built image is in deploy_start.go.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"tarmac/api/engines"
)

// railpackFrontend is the BuildKit frontend that builds Railpack plans.
const railpackFrontend = "ghcr.io/railwayapp/railpack-frontend:v0.43.0" // keep in step with scripts/install-railpack.sh

// buildConfig returns the variables for a Railpack build: hints from the engines in the
// service's environment (e.g. the PHP extensions their clients need, so an app can use
// any of them by reference without being linked), then the service's whole environment,
// as on Railway. Frameworks like Laravel cache config at build time, so they need the
// real values then; the cost is that such a cache can end up in the image.
func (s *server) buildConfig(ctx context.Context, svc Service, vars map[string]string) ([]string, error) {
	others, err := s.listServices(ctx, svc.env)
	if err != nil {
		return nil, err
	}
	var hints []map[string]string
	for _, o := range others {
		if e, ok := engines.Get(o.Engine); ok && o.engineBacked() {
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

// build makes image from src with the workspace's own builder: with the app's
// Dockerfile if it has one, otherwise with a Railpack plan (language auto-detection)
// fed to BuildKit. config holds the build's KEY=value variables; cacheScope (the
// project) names its Railpack caches. It returns what the image runs (icons.go), which
// may be empty, and with Railpack is returned even if the build fails.
func (s *server) build(ctx context.Context, image, src string, config []string, wsID, cacheScope string, log deployLog) (string, error) {
	builder, err := ensureBuilder(ctx, wsID)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(src, "Dockerfile")); err == nil {
		return buildWithDockerfile(ctx, builder, image, src, log)
	}

	log.step("no Dockerfile found, detecting the app with Railpack")
	plan, runtime, err := s.railpackPrepare(ctx, src, config, log)
	if err != nil {
		return "", err
	}
	if err := scopeCaches(plan, cacheScope); err != nil {
		return "", fmt.Errorf("railpack plan: %w", err)
	}
	log.step("building image")
	return runtime, railpackBuild(ctx, builder, image, src, plan, config, log)
}

// buildWithDockerfile builds image from src's Dockerfile, and returns what the image
// runs, guessed from the image.
func buildWithDockerfile(ctx context.Context, builder, image, src string, log deployLog) (string, error) {
	log.step("building with Dockerfile")
	counter := newCacheCounter()
	out := newBuildOutput(log)
	err := docker(ctx, deployLog{io.MultiWriter(out, counter)}, "buildx", "build", "--builder", builder, "--progress=plain", "--load", "-t", image, src)
	out.Flush()
	if line := cacheLine(counter); line != "" && err == nil {
		log.step("%s", line)
	}
	if err != nil {
		return "", err
	}
	return guessRuntime(ctx, image), nil
}

// railpackPrepare has Railpack detect the app in src and write its build plan there.
// It returns the plan's path and the runtime Railpack detected (empty if none).
func (s *server) railpackPrepare(ctx context.Context, src string, config []string, log deployLog) (plan, runtime string, err error) {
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
		return "", "", fmt.Errorf("railpack: %w", err)
	}
	runtime = runtimeFromInfo(info)
	if runtime != "" {
		log.step("detected %s", runtime)
	}
	return plan, runtime, nil
}

// railpackBuild builds image from src with the Railpack plan at plan, giving the build
// config's variables as BuildKit secrets.
func railpackBuild(ctx context.Context, builder, image, src, plan string, config []string, log deployLog) error {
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
	shown := newBuildOutput(log)
	out := io.MultiWriter(shown, counter)
	build.Stdout, build.Stderr = out, out
	err := build.Run()
	shown.Flush()
	if line := cacheLine(counter); line != "" && err == nil {
		log.step("%s", line)
	}
	return err
}

// buildOutput passes a build's output on to the deployment's log line by line, leaving
// out the lines that only describe tarmac's own builder (which instance and driver ran
// the build): they mean nothing to the user.
type buildOutput struct {
	w       io.Writer
	partial []byte
}

// newBuildOutput is a buildOutput writing to w.
func newBuildOutput(w io.Writer) *buildOutput { return &buildOutput{w: w} }

// builderLine is BuildKit's note of the builder it runs on, e.g.
// `#0 building with "tarmac-ws1" instance using docker-container driver`.
func builderLine(line []byte) bool {
	return bytes.Contains(line, []byte(" building with \"")) && bytes.Contains(line, []byte(" instance using "))
}

// Write passes on p's complete lines, except builder lines, and keeps the rest of the
// last one until it's complete. It never fails.
func (b *buildOutput) Write(p []byte) (int, error) {
	b.partial = append(b.partial, p...)
	for {
		i := bytes.IndexByte(b.partial, '\n')
		if i < 0 {
			break
		}
		if line := b.partial[:i+1]; !builderLine(line) {
			b.w.Write(bytes.Clone(line))
		}
		b.partial = b.partial[i+1:]
	}
	return len(p), nil
}

// Flush passes on what's left of an unfinished last line.
func (b *buildOutput) Flush() {
	if len(b.partial) > 0 && !builderLine(b.partial) {
		b.w.Write(b.partial)
	}
	b.partial = nil
}
