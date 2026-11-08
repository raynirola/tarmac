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
	"errors"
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
// which may be empty, and with Railpack is returned even if the build fails. It waits
// its turn if the workspace already runs its most builds at once (buildQueue).
//
// A build that fails on a network hiccup (netFlake: a DNS lookup that came back "try
// again", a reset connection) is run once more: BuildKit's cache keeps the steps that
// finished, so only the one that failed runs again.
func (s *server) build(ctx context.Context, image, src string, config []string, wsID, envID string, log deployLog) (string, error) {
	var runtime string
	waiting := func() { log.step("waiting for other builds in this workspace to finish") }
	err := withBuilder(ctx, wsID, envID, waiting, func(builder string) (err error) {
		dockerfile := false
		if _, serr := os.Stat(filepath.Join(src, "Dockerfile")); serr == nil {
			dockerfile = true
		}
		var plan string
		if !dockerfile {
			log.step("no Dockerfile found, detecting the app with Railpack")
			var detected string
			if plan, detected, err = s.railpackPrepare(ctx, src, config, log); err != nil {
				return err
			}
			runtime = detected
			if err := scopeCaches(plan, envID); err != nil {
				return fmt.Errorf("railpack plan: %w", err)
			}
		}
		for attempt := 1; ; attempt++ {
			flake := &netFlake{}
			if dockerfile {
				runtime, err = buildWithDockerfile(ctx, builder, image, src, log, flake)
			} else {
				log.step("building image")
				err = railpackBuild(ctx, builder, image, src, plan, config, log, flake)
			}
			if err == nil || attempt == buildAttempts || flake.seen == "" || ctx.Err() != nil {
				return err
			}
			log.step("the build hit a network error (%s); trying once more", flake.seen)
		}
	})
	return runtime, err
}

// buildAttempts is how many times a build that keeps failing on network hiccups runs.
const buildAttempts = 2

// netFlakeMarkers are what build output says when a step failed on the network rather
// than on the app: lookups that came back "try again", resets and timeouts.
var netFlakeMarkers = []string{
	"failed to lookup address information: try again",
	"temporary failure in name resolution",
	"error resolving dns",
	"connection reset by peer",
	"tls handshake timeout",
	"i/o timeout",
}

// netFlake watches build output for netFlakeMarkers; seen is the first one found.
type netFlake struct {
	seen string
	tail []byte // the end of the last write, for a marker split across writes
}

// Write looks for a marker in p (and what came just before it). It never fails.
func (f *netFlake) Write(p []byte) (int, error) {
	if f.seen != "" {
		return len(p), nil
	}
	text := strings.ToLower(string(f.tail) + string(p))
	for _, m := range netFlakeMarkers {
		if strings.Contains(text, m) {
			f.seen = m
			return len(p), nil
		}
	}
	if len(text) > 64 {
		text = text[len(text)-64:]
	}
	f.tail = []byte(text)
	return len(p), nil
}

// withBuilder runs f with the environment's builder, once the workspace has a place
// for another build (buildQueue; waiting is called first if it has to wait). The place
// and the builder are released as f returns.
func withBuilder(ctx context.Context, wsID, envID string, waiting func(), f func(builder string) error) error {
	done, err := builds.acquire(ctx, wsID, waiting)
	if err != nil {
		return err
	}
	defer done()
	builder, release, err := ensureBuilder(ctx, wsID, envID)
	if err != nil {
		return err
	}
	defer release()
	return f(builder)
}

// buildWithDockerfile builds image from src's Dockerfile, and returns what the image
// runs, guessed from the image.
func buildWithDockerfile(ctx context.Context, builder, image, src string, log deployLog, watch io.Writer) (string, error) {
	log.step("building with Dockerfile")
	counter := newCacheCounter()
	out := newBuildOutput(log)
	err := docker(ctx, deployLog{io.MultiWriter(out, counter, watch)}, "buildx", "build", "--builder", builder, "--progress=plain", "--load", "-t", image, src)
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
func railpackBuild(ctx context.Context, builder, image, src, plan string, config []string, log deployLog, watch io.Writer) error {
	// BuildKit leaves secrets out of its cache keys, so without secrets-hash a layer that
	// baked in one environment's values (e.g. Laravel's config cache) would be reused in
	// another's build. Railpack's frontend uses the hash to invalidate those layers.
	secretsHash := sha256.Sum256([]byte(strings.Join(config, "\n")))
	// Railpack plans read the variables given to prepare as BuildKit secrets, which
	// buildx reads from its environment (buildSecrets): never from its arguments, and
	// never under a variable's own name, so none can reconfigure buildx.
	secrets, err := buildSecrets(config)
	if err != nil {
		return infra(fmt.Errorf("passing build secrets: %w", err))
	}
	defer secrets.cleanup()
	build := exec.CommandContext(ctx, "docker", "buildx", "build", "--builder", builder, "--progress=plain",
		"--build-arg", "BUILDKIT_SYNTAX="+railpackFrontend,
		"--build-arg", "secrets-hash="+hex.EncodeToString(secretsHash[:]),
		"-f", plan, "-t", image, "--load")
	build.Env = toolEnv("", secrets.env...)
	build.Args = append(append(build.Args, secrets.args...), src)
	counter := newCacheCounter()
	shown := newBuildOutput(log)
	out := io.MultiWriter(shown, counter, watch)
	build.Stdout, build.Stderr = out, out
	err = build.Run()
	shown.Flush()
	if line := cacheLine(counter); line != "" && err == nil {
		log.step("%s", line)
	}
	return err
}

// Limits on what buildSecrets passes in buildx's environment: Linux refuses a single
// environment entry over 128KiB, and macOS an environment and arguments over 1MiB in
// all. A value beyond them goes in a file instead.
const (
	maxEnvSecret  = 64 << 10
	maxEnvSecrets = 512 << 10
)

// buildSecretPrefix names the environment entries buildSecrets passes values in.
const buildSecretPrefix = "TARMAC_BUILD_SECRET_"

// buildSecretSet is how a build's variables reach buildx as BuildKit secrets: its
// --secret options, the KEY=value entries for its environment, and a cleanup that
// removes any files they're read from.
type buildSecretSet struct {
	args, env []string
	cleanup   func()
}

// buildSecrets passes each of config's KEY=value variables to buildx as the secret
// KEY. Values sit in buildx's environment under names of the platform's own
// (TARMAC_BUILD_SECRET_n), so they touch no disk, show in no process listing (only
// the API's own user can read another process's environment) and can't reconfigure
// buildx whatever a variable is called. A value too large for an environment is
// written to a 0600 file in a private directory of its own (buildSecretsDir), removed
// on cleanup, or at the API's next start-up if it stops before then.
func buildSecrets(config []string) (buildSecretSet, error) {
	set := buildSecretSet{cleanup: func() {}}
	var dir string
	inEnv := 0
	for i, kv := range config {
		k, v, _ := strings.Cut(kv, "=")
		name := buildSecretPrefix + strconv.Itoa(i)
		if len(name)+1+len(v) <= maxEnvSecret && inEnv+len(name)+1+len(v) <= maxEnvSecrets {
			inEnv += len(name) + 1 + len(v)
			set.env = append(set.env, name+"="+v)
			set.args = append(set.args, "--secret", secretSpec(k, "env", name))
			continue
		}
		if dir == "" {
			d, err := newBuildSecretsDir()
			if err != nil {
				return buildSecretSet{}, err
			}
			dir, set.cleanup = d, func() { os.RemoveAll(d) }
		}
		path := filepath.Join(dir, strconv.Itoa(i))
		if err := writePrivate(path, v); err != nil {
			set.cleanup()
			return buildSecretSet{}, err
		}
		set.args = append(set.args, "--secret", secretSpec(k, "src", path))
	}
	return set, nil
}

// buildSecretsDir is where buildSecrets writes values too large for an environment:
// a directory under the data directory that only the API's user can enter.
func buildSecretsDir() string { return filepath.Join(dataDir, "build-secrets") }

// newBuildSecretsDir makes a private directory (0700) for one build's secret files in
// buildSecretsDir, which it makes private too.
func newBuildSecretsDir() (string, error) {
	root := buildSecretsDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(root, 0o700); err != nil { // made earlier with a looser mode
		return "", err
	}
	return os.MkdirTemp(root, "build-*")
}

// writePrivate writes v to a new file at path that only the API's user can read.
func writePrivate(path, v string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(v)
	return errors.Join(err, f.Close())
}

// clearBuildSecrets removes secret files builds left behind when the API stopped in
// the middle of one; it runs at start-up, before any build, and fails if they can't
// go.
func clearBuildSecrets() error { return os.RemoveAll(buildSecretsDir()) }

// secretSpec is buildx's --secret value for the secret id read from source (env or
// src) ref. buildx reads it as one CSV record, so the fields are quoted where they
// need it.
func secretSpec(id, source, ref string) string {
	var b strings.Builder
	w := csv.NewWriter(&b)
	w.Write([]string{"id=" + id, source + "=" + ref})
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
