// A BuildKit builder per environment. Docker's own builder shares one cache across every
// build on the host: layers, and cache mounts by name (including those a user's own
// Dockerfile declares). An environment's builds run in its own BuildKit container
// instead, so its cache is its own: no other workspace, and no other environment of the
// same project (a PR preview, a development environment), can plant files a production
// build then picks up.
//
// A builder runs only while it builds: it's stopped as its last build ends, with its
// cache capped (BUILD_CACHE_MAX_PER_BUILDER) and kept in its
// state volume for the next build, which starts it again. A workspace keeps at most
// BUILDERS_PER_WORKSPACE builders (default 4), the least recently used beyond that
// removed with their cache, so its build cache in all is at most that many times the
// per-builder cap however many environments it makes. Across all workspaces the platform
// keeps at most BUILDERS_MAX builders (default 4) the same way, so the build cache on
// the host is bounded however many workspaces build there. A builder is also removed after a
// day without builds, or as soon as its environment is deleted (removeBuilder).
//
// A workspace runs at most BUILD_CONCURRENCY_PER_WORKSPACE builds at once (default 2);
// the rest wait their turn (buildQueue), so one tenant can't start builders without
// bound however many environments or deploys it starts.
//
// Builders pull public images through the pull-through mirrors in compose.yaml, so a new
// workspace's first build doesn't download Railpack's base images again: they're
// content-addressed, so sharing them is safe, unlike build caches.
//
// Builders, and so every build step, run on a network of their own (builderNetwork),
// whose containers can't reach one another: not on Docker's default bridge, where the
// platform's helper containers (an engine upgrade's temporary database, say) are. The
// node's network policy (egress.go) lets that network, and only it, reach the mirrors.
// Between builds nothing runs on it, so a prune can remove it: it's checked before
// every build and made again if need be, and a builder made on an earlier one is made
// again, keeping its cache.

package main

import (
	"context"
	"encoding/json"
	"errors"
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
	builderVersion = "3" // bump when the builder's config changes; older builders are recreated
)

// The builders' network and its bridge, which the network policy names.
const (
	builderNetwork = "tarmac-builds"
	builderBridge  = "br-tm-builds" // at most 15 characters: an interface name
)

// How long capping a builder's cache as its last build ends may take, and stopping it.
const (
	builderPruneTimeout = 3 * time.Minute
	builderStopTimeout  = time.Minute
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

// builderMarker is the file holding what a builder was made with (builderStamp); its
// modification time is when the builder last started a build.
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
	unlock := builderLocks.lock(name) // first, so no other build evicts it meanwhile
	defer unlock()
	prefix := builderPrefix(wsID)
	evictBuilders(ctx, withHeldBuilders(builderUses(prefix), prefix), name, buildersPerWorkspace())
	evictBuilders(ctx, withHeldBuilders(builderUses(allBuilders), allBuilders), name, buildersMax())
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
// build starts it again. Capping has a time limit of its own, so a slow prune neither
// keeps the builder running nor holds its lock for long.
func idleBuilder(name string) {
	unlock := builderLocks.lock(name)
	defer unlock()
	if builderBusy(name) {
		return // another build started on it meanwhile
	}
	if _, ok := builderUsed.Load(name); !ok {
		return // removed meanwhile
	}
	capBuilderCache(name)
	stopBuilder(name)
}

// capBuilderCache drops the cache of the builder called name that's over a week old,
// then what's beyond BUILD_CACHE_MAX_PER_BUILDER, within builderPruneTimeout. Its lock
// must be held.
func capBuilderCache(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), builderPruneTimeout)
	defer cancel()
	limit := env("BUILD_CACHE_MAX_PER_BUILDER", "5gb")
	docker(ctx, io.Discard, "buildx", "prune", "--builder", name, "-f", "--filter", "until=168h")
	docker(ctx, io.Discard, "buildx", "prune", "--builder", name, "-f", "--max-used-space", limit)
}

// stopBuilder stops the builder called name, within builderStopTimeout. Its lock must
// be held.
func stopBuilder(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), builderStopTimeout)
	defer cancel()
	if err := docker(ctx, io.Discard, "buildx", "stop", name); err != nil {
		slog.Warn("stopping a builder", "builder", name, "err", err)
	}
}

// builderRunning says the builder called name is running (buildx inspect, which
// doesn't start it, says so).
func builderRunning(ctx context.Context, name string) bool {
	out, err := dockerOutput(ctx, "buildx", "inspect", name)
	return err == nil && strings.Contains(out, "Status: running")
}

// createBuilder makes the builder called name unless it exists with the current
// config, on the builders' network as it is now (ensureBuilderNetwork, every time:
// the network has no running containers between builds, so a prune can remove it).
// A builder made on a network that has gone or was made again is made again, keeping
// its cache. Its lock must be held.
func createBuilder(ctx context.Context, name string) error {
	network, err := ensureBuilderNetwork(ctx)
	if err != nil {
		return infra(fmt.Errorf("preparing the builders' network: %w", err))
	}
	marker, stamp := builderMarker(name), builderStamp(network)
	current, _ := os.ReadFile(marker)
	if docker(ctx, io.Discard, "buildx", "inspect", name) == nil {
		if string(current) == stamp {
			now := time.Now()
			os.Chtimes(marker, now, now) // used now, for pruneBuilders
			capBuilder(ctx, name, false)
			return nil
		}
		rm := []string{"buildx", "rm", "-f", name} // made with an older config: its cache goes too
		if builderSameConfig(string(current)) {
			rm = append(rm, "--keep-state") // only its network changed
			slog.Info("the builders' network changed; making the builder again", "builder", name)
		}
		docker(ctx, io.Discard, rm...)
	}
	config, err := builderConfig(network.gateway)
	if err != nil {
		return infra(err)
	}
	var out strings.Builder
	if err := docker(ctx, &out, "buildx", "create", "--name", name, "--driver", "docker-container",
		"--driver-opt", "image="+buildkitImage, "--driver-opt", "network="+builderNetwork,
		"--buildkitd-config", config, "--bootstrap"); err != nil {
		return infra(fmt.Errorf("creating the environment's builder: %w: %s", err, lastLine(out.String())))
	}
	capBuilder(ctx, name, true) // a new container
	os.MkdirAll(filepath.Dir(marker), 0o755)
	os.WriteFile(marker, []byte(stamp), 0o644)
	slog.Info("created an environment builder", "builder", name)
	return nil
}

// builderStamp is what a builder made now is made with, as its marker holds it: the
// config's version and the builders' network's ID.
func builderStamp(network builderNet) string { return builderVersion + " " + network.id }

// builderSameConfig says a builder whose marker holds stamp was made with the current
// config, whatever network it was made on.
func builderSameConfig(stamp string) bool {
	version, _, _ := strings.Cut(stamp, " ")
	return version == builderVersion
}

// removeBuilder removes the builder of a deleted environment with its cache, if it has
// one. A build still running on it fails; its environment is gone. It gives up after
// removeBuilderTimeout, so a hung docker call doesn't keep the builder locked.
func removeBuilder(ctx context.Context, wsID, envID string) {
	ctx, cancel := context.WithTimeout(ctx, removeBuilderTimeout)
	defer cancel()
	name := builderName(wsID, envID)
	unlock := builderLocks.lock(name)
	defer unlock()
	dropBuilder(ctx, name)
}

// removeBuilderTimeout bounds removing a deleted environment's builder.
const removeBuilderTimeout = 2 * time.Minute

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
// capped at BUILD_CACHE_MAX_PER_BUILDER, it caps the workspace's build cache in all.
func buildersPerWorkspace() int { return positiveEnv("BUILDERS_PER_WORKSPACE", 4) }

// buildersMax is how many builders the platform keeps across every workspace:
// BUILDERS_MAX, default 4, which caps the build cache on the host at that many times
// BUILD_CACHE_MAX_PER_BUILDER.
func buildersMax() int { return positiveEnv("BUILDERS_MAX", 4) }

// positiveEnv is the environment variable key as a positive number, or def.
func positiveEnv(key string, def int) int {
	n, err := strconv.Atoi(env(key, strconv.Itoa(def)))
	if err != nil || n < 1 {
		return def
	}
	return n
}

// allBuilders is the prefix every environment builder's name has.
const allBuilders = "tarmac-ws-"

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

// withHeldBuilders adds to uses the builders starting with prefix whose lock is held
// or waited for (one being made, or about to build, may have no marker yet), as used
// now: they count towards the workspace's limit, and evictBuilders skips them.
func withHeldBuilders(uses []builderUse, prefix string) []builderUse {
	now := time.Now()
	for _, name := range builderLocks.keys(prefix) {
		if !slices.ContainsFunc(uses, func(u builderUse) bool { return u.name == name }) {
			uses = append(uses, builderUse{name, now})
		}
	}
	return uses
}

// buildersToEvict picks, of some builders (a workspace's, or all), those beyond limit by last use,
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

// evictBuilders removes, with their caches, the least recently used of uses beyond
// limit, keeping keep, and any builder a build runs on or that's otherwise in use (its
// lock is held).
func evictBuilders(ctx context.Context, uses []builderUse, keep string, limit int) {
	for _, name := range buildersToEvict(uses, keep, limit) {
		unlock, ok := builderLocks.tryLock(name)
		if !ok {
			continue
		}
		if !builderBusy(name) {
			slog.Info("removing a least recently used builder", "builder", name, "limit", limit)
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

// keys lists the keys starting with prefix that are held or waited for.
func (k *keyedMutex) keys(prefix string) []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []string
	for key := range k.held {
		if strings.HasPrefix(key, prefix) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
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
// mirrors, reached at gw, the builders' network's gateway (ensureBuilderNetwork). It's
// written whole (a rename), so a builder being made alongside never reads half.
func builderConfig(gw string) (string, error) {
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

// builderNet is the builders' network as builders are made on it: its ID, which
// changes when it's made again, and its gateway, where builders reach the mirrors.
type builderNet struct{ id, gateway string }

// builderNetInfo is what docker network inspect says of a network that matters here.
type builderNetInfo struct {
	ID      string
	Driver  string
	Labels  map[string]string
	Options map[string]string
	IPAM    struct{ Config []ipamConfig }
}

// builderNetMu keeps two builders from making or replacing the network at once.
var builderNetMu sync.Mutex

// ensureBuilderNetwork makes the builders' network unless it's there as it should be
// (builderNetworkOK), and returns it. One the platform made with other settings (an
// earlier attempt) is made again; one it didn't make is left alone, and builds fail
// until an operator removes it: its containers might reach one another, or the node's
// policy might not let it reach the mirrors.
func ensureBuilderNetwork(ctx context.Context) (builderNet, error) {
	builderNetMu.Lock()
	defer builderNetMu.Unlock()
	info, err := inspectBuilderNetwork(ctx)
	switch {
	case err != nil:
		info, err = makeBuilderNetwork(ctx)
	case !builderNetworkOK(info):
		info, err = remakeBuilderNetwork(ctx, info)
	}
	if err != nil {
		return builderNet{}, err
	}
	gw, err := gatewayOf(info.IPAM.Config)
	return builderNet{info.ID, gw}, err
}

// errBuilderNetwork is what a build is told when the builders' network has settings
// it can't build with.
var errBuilderNetwork = errors.New("the builders' network has the wrong settings")

// makeBuilderNetwork makes the builders' network (one made meanwhile will do) and
// describes it.
func makeBuilderNetwork(ctx context.Context) (builderNetInfo, error) {
	var out strings.Builder
	err := docker(ctx, &out, append([]string{"network", "create"}, builderNetworkArgs()...)...)
	if err != nil && !strings.Contains(out.String(), "already exists") {
		return builderNetInfo{}, fmt.Errorf("%w: %s", err, lastLine(out.String()))
	}
	info, err := inspectBuilderNetwork(ctx)
	if err == nil && !builderNetworkOK(info) {
		return builderNetInfo{}, errBuilderNetwork
	}
	return info, err
}

// remakeBuilderNetwork replaces the builders' network, found with other settings than
// builderNetworkArgs gives it, if the platform made it; one it didn't is left for an
// operator to remove. The builders made on it are made again as they're next used
// (its ID changes).
func remakeBuilderNetwork(ctx context.Context, info builderNetInfo) (builderNetInfo, error) {
	if info.Labels["tarmac.network"] != "builds" {
		slog.Error("a network the platform didn't make has the builders' network's name, with other settings; builds fail until it's removed",
			"network", builderNetwork)
		return builderNetInfo{}, errBuilderNetwork
	}
	slog.Warn("the builders' network has other settings; making it again", "network", builderNetwork)
	var out strings.Builder
	if err := docker(ctx, &out, "network", "rm", builderNetwork); err != nil {
		return builderNetInfo{}, fmt.Errorf("%w: %w: %s", errBuilderNetwork, err, lastLine(out.String()))
	}
	return makeBuilderNetwork(ctx)
}

// inspectBuilderNetwork describes the builders' network, failing if it isn't there.
func inspectBuilderNetwork(ctx context.Context) (builderNetInfo, error) {
	var info builderNetInfo
	out, err := dockerOutput(ctx, "network", "inspect", builderNetwork, "-f", "{{json .}}")
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return info, fmt.Errorf("reading the network: %w", err)
	}
	if info.ID == "" {
		return info, fmt.Errorf("the network has no ID")
	}
	return info, nil
}

// builderNetworkOK says a network has the settings builderNetworkArgs gives it: a
// bridge on builderBridge (which the node's policy names) whose containers can't
// reach one another.
func builderNetworkOK(info builderNetInfo) bool {
	return info.Driver == "bridge" && info.Options["com.docker.network.bridge.name"] == builderBridge &&
		info.Options["com.docker.network.bridge.enable_icc"] == "false"
}

// builderNetworkArgs are docker network create's arguments for the builders' network:
// a bridge with a fixed interface name (the network policy names it), whose containers
// can't reach one another, so one workspace's build can't reach another's builder.
func builderNetworkArgs() []string {
	return []string{"--driver", "bridge", "--label", "tarmac.network=builds",
		"-o", "com.docker.network.bridge.name=" + builderBridge, "-o", "com.docker.network.bridge.enable_icc=false",
		builderNetwork}
}

// pruneBuilders stops builders no build runs on (they stop as their builds end, but one
// may be left running by a restart), removes those unused for builderRetention,
// and each workspace's least recently used beyond buildersPerWorkspace. A builder a build is running on is left
// alone. Each builder's cache is capped as its builds end (idleBuilder); one left
// running (by a restart mid-build, or a cap that ran out of time) is capped here before
// it's stopped, while stopped builders aren't started again just to prune them.
func pruneBuilders(ctx context.Context) {
	out, err := dockerOutput(ctx, "buildx", "ls", "--format", "{{.Name}}")
	if err != nil {
		return
	}
	for _, name := range strings.Fields(out) {
		if strings.HasPrefix(name, allBuilders) {
			pruneIdleBuilder(ctx, name, time.Now())
		}
	}
	workspaces := map[string][]builderUse{}
	all := builderUses(allBuilders)
	for _, u := range all {
		ws, _, _ := strings.Cut(u.name, "-env-")
		workspaces[ws] = append(workspaces[ws], u)
	}
	for _, uses := range workspaces {
		evictBuilders(ctx, uses, "", buildersPerWorkspace())
	}
	evictBuilders(ctx, builderUses(allBuilders), "", buildersMax())
}

// pruneIdleBuilder removes the builder called name if it has expired, or else stops it,
// capping its cache first if it's running, unless a build is running on it. It says
// whether the builder was removed.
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
	if builderRunning(ctx, name) {
		capBuilderCache(name)
		stopBuilder(name)
	}
	return false
}

// builderExpired says a builder has gone builderRetention without starting a build, by
// its marker's time (ensureBuilder; no marker counts as unused).
// One that started a build since the API started is kept for the retention either way.
func builderExpired(name string, now time.Time) bool {
	if last, ok := builderUsed.Load(name); ok && now.Sub(last.(time.Time)) < builderRetention {
		return false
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
