// A BuildKit builder per environment. Docker's own builder shares one cache across every
// build on the host: layers, and cache mounts by name (including those a user's own
// Dockerfile declares). An environment's builds run in its own BuildKit container
// instead, so its cache is its own: no other workspace, and no other environment of the
// same project (a PR preview, a development environment), can plant files a production
// build then picks up.
//
// A builder runs only while it builds: it's stopped as its last build ends, with its
// cache capped (BUILD_CACHE_MAX_PER_WORKSPACE, which applies per builder) and kept in its
// state volume for the next build, which starts it again. A workspace keeps at most
// BUILDERS_PER_WORKSPACE builders (default 4), the least recently used beyond that
// removed with their cache, so its build cache in all is at most that many times the
// per-builder cap however many environments it makes. A builder is also removed after a
// day without builds, or as soon as its environment is deleted (removeBuilder).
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
	"slices"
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

// Each builder has its own lock (builderLocks), so slow docker calls on one builder
// never hold up another's. builderUsed is when each last started or finished a build;
// builderActive, guarded by builderMu, how many builds run on each.
var (
	builderLocks  = &keyedMutex{held: map[string]*keyedLock{}}
	builderUsed   sync.Map // builder name → time.Time of its last build
	builderMu     sync.Mutex
	builderActive = map[string]int{} // builder name → builds running on it
)

// builderRetention is how long a builder is kept without a build before it's removed
// with its cache (pruneBuilders).
const builderRetention = 24 * time.Hour

// builderName is the name of the builder of an environment in a workspace.
func builderName(wsID, envID string) string {
	return "tarmac-" + builderID(wsID) + "-" + builderID(envID)
}

// builderPrefix starts the names of a workspace's environments' builders (environment
// IDs start env_).
func builderPrefix(wsID string) string {
	return "tarmac-" + builderID(wsID) + "-env-"
}

// builderID is an ID as it appears in builder names.
func builderID(s string) string { return strings.ToLower(strings.ReplaceAll(s, "_", "-")) }

// builderMarker is the file holding the version of the config a builder was made with;
// its modification time is when the builder last started a build.
func builderMarker(name string) string {
	return filepath.Join(dataDir, "builders", name+".version")
}

// ensureBuilder returns the environment's builder, creating it on first use, and marks
// a build running on it until release is called: pruneBuilders neither stops nor
// removes a builder while a build runs on it. Making room for it first removes the
// workspace's least recently used builders beyond buildersPerWorkspace (evictBuilders).
// When its last build is released, the builder is stopped (idleBuilder).
func ensureBuilder(ctx context.Context, wsID, envID string) (name string, release func(), err error) {
	name = builderName(wsID, envID)
	evictBuilders(ctx, builderUses(builderPrefix(wsID)), name)
	unlock := builderLocks.lock(name)
	defer unlock()
	if err := createBuilder(ctx, name); err != nil {
		return "", nil, err
	}
	builderUsed.Store(name, time.Now())
	builderMu.Lock()
	builderActive[name]++
	builderMu.Unlock()
	release = sync.OnceFunc(func() {
		unlock := builderLocks.lock(name)
		if _, ok := builderUsed.Load(name); ok { // not removed meanwhile (removeBuilder)
			builderUsed.Store(name, time.Now())
		}
		builderMu.Lock()
		builderActive[name]--
		idle := builderActive[name] <= 0
		if idle {
			delete(builderActive, name)
		}
		builderMu.Unlock()
		unlock()
		if idle {
			go idleBuilder(name)
		}
	})
	return name, release, nil
}

// builderBusy says a build runs on the builder called name.
func builderBusy(name string) bool {
	builderMu.Lock()
	defer builderMu.Unlock()
	return builderActive[name] > 0
}

// idleBuilder caps the cache of a builder no build runs on any more and stops it, so
// builders run only while they build. Its cache stays in its state volume; the next
// build starts it again.
func idleBuilder(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	unlock := builderLocks.lock(name)
	defer unlock()
	if builderBusy(name) {
		return // another build started on it meanwhile
	}
	if _, ok := builderUsed.Load(name); !ok {
		return // removed meanwhile
	}
	limit := env("BUILD_CACHE_MAX_PER_WORKSPACE", "5gb")
	docker(ctx, io.Discard, "buildx", "prune", "--builder", name, "-f", "--filter", "until=168h")
	docker(ctx, io.Discard, "buildx", "prune", "--builder", name, "-f", "--max-used-space", limit)
	if err := docker(ctx, io.Discard, "buildx", "stop", name); err != nil {
		slog.Warn("stopping a builder", "builder", name, "err", err)
	}
}

// createBuilder makes the builder called name unless it exists with the current
// config. Its lock must be held.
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
	unlock := builderLocks.lock(name)
	defer unlock()
	dropBuilder(ctx, name)
}

// dropBuilder removes the builder called name and its cache (buildx rm keeps no state
// unless asked), and forgets it. Its lock must be held.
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

// buildersPerWorkspace is how many builders, each with its own cache, a workspace keeps
// across its environments: BUILDERS_PER_WORKSPACE, default 4. With each builder's cache
// capped at BUILD_CACHE_MAX_PER_WORKSPACE, it caps the workspace's build cache in all.
func buildersPerWorkspace() int {
	n, err := strconv.Atoi(env("BUILDERS_PER_WORKSPACE", "4"))
	if err != nil || n < 1 {
		return 4
	}
	return n
}

// builderUse is a builder and when it last started a build.
type builderUse struct {
	name string
	last time.Time
}

// builderUses lists the builders whose names start with prefix, by their markers.
func builderUses(prefix string) []builderUse {
	paths, _ := filepath.Glob(filepath.Join(dataDir, "builders", prefix+"*.version"))
	var uses []builderUse
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		uses = append(uses, builderUse{strings.TrimSuffix(filepath.Base(p), ".version"), info.ModTime()})
	}
	return uses
}

// buildersToEvict picks, of one workspace's builders, those beyond limit by last use,
// the least recently used; keep, the builder about to build, takes one of the places
// whatever its last use.
func buildersToEvict(uses []builderUse, keep string, limit int) []string {
	others := slices.DeleteFunc(slices.Clone(uses), func(u builderUse) bool { return u.name == keep })
	if keep != "" {
		limit--
	}
	limit = max(limit, 0)
	if len(others) <= limit {
		return nil
	}
	slices.SortFunc(others, func(a, b builderUse) int { return b.last.Compare(a.last) })
	var evict []string
	for _, u := range others[limit:] {
		evict = append(evict, u.name)
	}
	return evict
}

// evictBuilders removes, with their caches, one workspace's least recently used
// builders beyond buildersPerWorkspace, keeping keep, and any builder a build runs on or
// that's otherwise in use (its lock is held).
func evictBuilders(ctx context.Context, uses []builderUse, keep string) {
	for _, name := range buildersToEvict(uses, keep, buildersPerWorkspace()) {
		unlock, ok := builderLocks.tryLock(name)
		if !ok {
			continue
		}
		if !builderBusy(name) {
			slog.Info("removing a workspace's least recently used builder", "builder", name)
			dropBuilder(ctx, name)
		}
		unlock()
	}
}

// keyedMutex is a mutex per key: locking one key never waits on another.
type keyedMutex struct {
	mu   sync.Mutex
	held map[string]*keyedLock
}

// keyedLock is one key's mutex, and how many hold or wait for it.
type keyedLock struct {
	sync.Mutex
	refs int
}

// entry returns key's lock, counting the caller in.
func (k *keyedMutex) entry(key string) *keyedLock {
	k.mu.Lock()
	defer k.mu.Unlock()
	l := k.held[key]
	if l == nil {
		l = &keyedLock{}
		k.held[key] = l
	}
	l.refs++
	return l
}

// leave counts the caller out of key's lock, forgetting the lock once nobody's in.
func (k *keyedMutex) leave(key string, l *keyedLock) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if l.refs--; l.refs == 0 {
		delete(k.held, key)
	}
}

// lock locks key, waiting for whoever holds it, and returns the unlock.
func (k *keyedMutex) lock(key string) (unlock func()) {
	l := k.entry(key)
	l.Lock()
	return sync.OnceFunc(func() {
		l.Unlock()
		k.leave(key, l)
	})
}

// tryLock locks key unless it's held, saying whether it did.
func (k *keyedMutex) tryLock(key string) (unlock func(), ok bool) {
	l := k.entry(key)
	if !l.TryLock() {
		k.leave(key, l)
		return nil, false
	}
	return sync.OnceFunc(func() {
		l.Unlock()
		k.leave(key, l)
	}), true
}

// dataDir is where builder configs live; set at start-up.
var dataDir = "var"

// builderConfig writes BuildKit's config: pull ghcr.io and Docker Hub through the
// mirrors, reached at the Docker bridge's gateway (builders run on the default bridge).
// It's written whole (a rename), so a builder being made alongside never reads half.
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
	tmp, err := os.CreateTemp(filepath.Dir(path), "buildkitd-*.toml")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(config)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o644)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	return path, err
}

// pruneBuilders stops builders no build runs on (they stop as their builds end, but one
// may be left running by a restart), removes those unused for builderRetention,
// including any left from when builders were per workspace, and each workspace's least
// recently used beyond buildersPerWorkspace. A builder a build is running on is left
// alone. Each builder's cache is capped as its builds end (idleBuilder), so stopped
// builders aren't started again just to prune them.
func pruneBuilders(ctx context.Context) {
	out, err := dockerOutput(ctx, "buildx", "ls", "--format", "{{.Name}}")
	if err != nil {
		return
	}
	for _, name := range strings.Fields(out) {
		if strings.HasPrefix(name, "tarmac-ws-") {
			pruneIdleBuilder(ctx, name, time.Now())
		}
	}
	workspaces := map[string][]builderUse{}
	for _, u := range builderUses("tarmac-ws-") {
		ws, _, _ := strings.Cut(u.name, "-env-")
		workspaces[ws] = append(workspaces[ws], u)
	}
	for _, uses := range workspaces {
		evictBuilders(ctx, uses, "")
	}
}

// pruneIdleBuilder removes the builder called name if it has expired, or else stops it,
// unless a build is running on it. It says whether the builder was removed.
func pruneIdleBuilder(ctx context.Context, name string, now time.Time) bool {
	unlock := builderLocks.lock(name)
	defer unlock()
	if builderBusy(name) {
		return false
	}
	if builderExpired(name, now) {
		dropBuilder(ctx, name)
		return true
	}
	docker(ctx, io.Discard, "buildx", "stop", name)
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
