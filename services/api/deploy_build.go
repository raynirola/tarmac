// Deployment builds: turning a source directory into an image, with the app's own
// Dockerfile or a Railpack plan, through the workspace's builder (builders.go). Build
// caching is in buildcache.go; starting the built image is in deploy_start.go.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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

// build makes image from src with the environment's own builder (builders.go): with the
// app's Dockerfile if it has one, otherwise with a Railpack plan (language
// auto-detection) fed to BuildKit. config holds the build's KEY=value variables; the
// environment also names its Railpack caches, so a preview's or another environment's
// build never writes a cache this one reads. It returns what the image runs (icons.go),
// which may be empty, and with Railpack is returned even if the build fails.
func (s *server) build(ctx context.Context, image, src string, config []string, wsID, envID string, log deployLog) (string, error) {
	builder, err := ensureBuilder(ctx, wsID, envID)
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
	if err := scopeCaches(plan, envID); err != nil {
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
	// Railpack runs with the platform's minimal environment (toolEnv), never the API's
	// own. A variable under a name Railpack or its tools read for themselves (PATH,
	// HTTPS_PROXY...) stays out of it: the plan lists it as a secret afterwards, so the
	// build still gets it.
	args := []string{"prepare", src, "--plan-out", plan, "--info-out", info, "--error-missing-start"}
	var passed, withheld []string
	for _, kv := range config {
		k, _, _ := strings.Cut(kv, "=")
		if toolReservedKey(k) {
			withheld = append(withheld, k)
			continue
		}
		args, passed = append(args, "--env", k), append(passed, kv)
	}
	if knobs := railpackKnobs(config); len(knobs) > 0 {
		log.step("build config: %s", strings.Join(knobs, ", ")) // names only: values may be secret
	}
	cmd := exec.CommandContext(ctx, s.railpack, args...)
	cmd.Env = append(toolEnv("", passed...), "NO_COLOR=1")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("railpack: %w", err)
	}
	if err := declareSecrets(plan, withheld); err != nil {
		return "", "", fmt.Errorf("railpack plan: %w", err)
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
	// Railpack plans read the variables given to prepare as BuildKit secrets. Each is
	// read from a private file, so no value is in buildx's arguments or its environment,
	// which is the platform's minimal one (toolEnv).
	secrets, cleanup, err := writeBuildSecrets(config)
	if err != nil {
		return infra(fmt.Errorf("writing build secrets: %w", err))
	}
	defer cleanup()
	build := exec.CommandContext(ctx, "docker", "buildx", "build", "--builder", builder, "--progress=plain",
		"--build-arg", "BUILDKIT_SYNTAX="+railpackFrontend,
		"--build-arg", "secrets-hash="+hex.EncodeToString(secretsHash[:]),
		"-f", plan, "-t", image, "--load")
	build.Env = toolEnv("")
	build.Args = append(append(build.Args, secrets...), src)
	counter := newCacheCounter()
	shown := newBuildOutput(log)
	out := io.MultiWriter(shown, counter)
	build.Stdout, build.Stderr = out, out
	err = build.Run()
	shown.Flush()
	if line := cacheLine(counter); line != "" && err == nil {
		log.step("%s", line)
	}
	return err
}

// writeBuildSecrets writes each of config's KEY=value variables to its own private file
// (0600, in a directory only the API can read) and returns buildx's --secret options
// for them, with a cleanup that removes the files.
func writeBuildSecrets(config []string) (args []string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "tarmac-build-secrets-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup = func() { os.RemoveAll(dir) }
	for i, kv := range config {
		k, v, _ := strings.Cut(kv, "=")
		path := filepath.Join(dir, strconv.Itoa(i))
		if err := os.WriteFile(path, []byte(v), 0o600); err != nil {
			cleanup()
			return nil, nil, err
		}
		args = append(args, "--secret", secretSpec(k, path))
	}
	return args, cleanup, nil
}

// secretSpec is buildx's --secret value for a secret read from a file. buildx reads it
// as one CSV record, so the fields are quoted where they need it.
func secretSpec(id, path string) string {
	var b strings.Builder
	w := csv.NewWriter(&b)
	w.Write([]string{"id=" + id, "src=" + path})
	w.Flush()
	return strings.TrimSuffix(b.String(), "\n")
}

// railpackKnobs are the names of config's Railpack settings (RAILPACK_*), which the
// build log lists so a user sees which ones took effect.
func railpackKnobs(config []string) []string {
	var names []string
	for _, kv := range config {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "RAILPACK_") {
			names = append(names, k)
		}
	}
	return names
}

// declareSecrets adds names to the secrets a Railpack plan's steps can read: variables
// kept out of Railpack's environment (railpackPrepare) that the build still needs.
func declareSecrets(planPath string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	return editPlan(planPath, func(plan map[string]any) {
		have, _ := plan["secrets"].([]any)
		for _, n := range names {
			if !slices.Contains(have, any(n)) {
				have = append(have, n)
			}
		}
		plan["secrets"] = have
	})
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
