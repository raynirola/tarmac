// Tests of how builds use their builders (builders.go), against a stand-in docker CLI
// that records what it's asked to do.

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDockerScript stands in for the docker CLI: it appends each command to log and
// keeps the networks and builders it made as files in state: a network's file holds
// what network inspect says of it, each one made with a new ID (net1, net2...).
const fakeDockerScript = `#!/bin/sh
echo "$*" >> "@LOG@"
st="@STATE@"
case "$1 $2" in
"network inspect") [ -f "$st/net-$3" ] || exit 1; cat "$st/net-$3" ;;
"network create")
  for a; do n=$a; done
  [ -f "$st/net-$n" ] && { echo "network with name $n already exists"; exit 1; }
  c=$(( $(cat "$st/netseq" 2>/dev/null || echo 0) + 1 )); echo $c > "$st/netseq"
  sed "s/@ID@/net$c/" "$st/net.json" > "$st/net-$n"
  ;;
"network rm") rm -f "$st/net-$3" ;;
"buildx inspect") [ -f "$st/b-$3" ] || exit 1; echo "Status: running" ;;
"buildx create") touch "$st/b-$4" ;;
"buildx rm") rm -f "$st/b-$4" ;;
esac
exit 0
`

// fakeNetwork is what the stand-in docker says of a network, made with id and options.
func fakeNetwork(id string, labels, options map[string]string) string {
	b, _ := json.Marshal(map[string]any{"Id": id, "Driver": "bridge", "Labels": labels, "Options": options,
		"IPAM": map[string]any{"Config": []ipamConfig{{Subnet: "172.29.0.0/16", Gateway: "172.29.0.1"}}}})
	return string(b)
}

// builderNetOptions are the options builderNetworkArgs gives the builders' network.
var builderNetOptions = map[string]string{"com.docker.network.bridge.name": builderBridge, "com.docker.network.bridge.enable_icc": "false"}

// fakeDocker puts a stand-in docker CLI first on PATH and the data dir in a temporary
// directory, and returns a function giving what it has been asked to do so far.
func fakeDocker(t *testing.T) (calls func() string) {
	calls, _ = fakeDockerState(t)
	return calls
}

// fakeDockerState is fakeDocker, also returning the directory the stand-in keeps its
// networks and builders in.
func fakeDockerState(t *testing.T) (calls func() string, state string) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	log, state := filepath.Join(dir, "calls.log"), filepath.Join(dir, "state")
	os.MkdirAll(state, 0o755)
	made := fakeNetwork("@ID@", map[string]string{"tarmac.network": "builds"}, builderNetOptions)
	os.WriteFile(filepath.Join(state, "net.json"), []byte(made), 0o644)
	script := strings.NewReplacer("@LOG@", log, "@STATE@", state).Replace(fakeDockerScript)
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := dataDir
	dataDir = filepath.Join(dir, "data")
	t.Cleanup(func() { dataDir = old })
	return func() string {
		b, _ := os.ReadFile(log)
		return string(b)
	}, state
}

// TestBuilderNetworkRepaired makes the builders' network again when it's gone (a prune
// removes it while no builder runs) and a builder made on the old one again, keeping
// its cache; replaces a network the platform made with other settings; and refuses one
// it didn't make.
func TestBuilderNetworkRepaired(t *testing.T) {
	calls, state := fakeDockerState(t)
	ctx := context.Background()
	name := builderName("ws_n", "env_a")
	created := func() int { return strings.Count(calls(), "buildx create --name "+name) }
	marker := func() string { b, _ := os.ReadFile(builderMarker(name)); return string(b) }
	netFile := filepath.Join(state, "net-"+builderNetwork)

	if err := createBuilder(ctx, name); err != nil {
		t.Fatal(err)
	}
	if err := createBuilder(ctx, name); err != nil {
		t.Fatal(err)
	}
	if created() != 1 || marker() != builderVersion+" net1" {
		t.Fatalf("made %d times, marker %q:\n%s", created(), marker(), calls())
	}

	// Pruned while the builder was stopped: both are made again, the cache kept.
	os.Remove(netFile)
	if err := createBuilder(ctx, name); err != nil {
		t.Fatal(err)
	}
	if created() != 2 || marker() != builderVersion+" net2" || !strings.Contains(calls(), "buildx rm -f "+name+" --keep-state") {
		t.Errorf("after the network went: made %d times, marker %q:\n%s", created(), marker(), calls())
	}

	// Made by an earlier attempt without its options: replaced, and the builder with it.
	os.WriteFile(netFile, []byte(fakeNetwork("old", map[string]string{"tarmac.network": "builds"},
		map[string]string{"com.docker.network.bridge.enable_icc": "true"})), 0o644)
	if err := createBuilder(ctx, name); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(calls(), "network rm "+builderNetwork) || created() != 3 || marker() != builderVersion+" net3" {
		t.Errorf("a network with other settings wasn't replaced: marker %q:\n%s", marker(), calls())
	}

	// Not the platform's: left alone, and builds fail.
	os.WriteFile(netFile, []byte(fakeNetwork("theirs", nil, nil)), 0o644)
	rms := strings.Count(calls(), "network rm")
	if err := createBuilder(ctx, name); err == nil || !isInfra(err) {
		t.Errorf("built on a network the platform didn't make: %v", err)
	}
	if strings.Count(calls(), "network rm") != rms || created() != 3 {
		t.Errorf("touched a network the platform didn't make:\n%s", calls())
	}

	// A builder from before markers named the network is made again, keeping its
	// cache; one made with an older config loses it.
	os.Remove(netFile)
	os.WriteFile(builderMarker(name), []byte(builderVersion), 0o644)
	if err := createBuilder(ctx, name); err != nil {
		t.Fatal(err)
	}
	if created() != 4 || strings.Count(calls(), "--keep-state") != 3 {
		t.Errorf("a builder from before wasn't made again keeping its cache:\n%s", calls())
	}
	os.WriteFile(builderMarker(name), []byte("2"), 0o644)
	if err := createBuilder(ctx, name); err != nil {
		t.Fatal(err)
	}
	if created() != 5 || strings.Count(calls(), "--keep-state") != 3 {
		t.Errorf("a builder with an older config kept its cache:\n%s", calls())
	}
}

// TestBuilderNetworkOK accepts only a bridge on its fixed interface whose containers
// can't reach one another.
func TestBuilderNetworkOK(t *testing.T) {
	ok := builderNetInfo{Driver: "bridge", Options: builderNetOptions}
	if !builderNetworkOK(ok) {
		t.Error("the network as made isn't accepted")
	}
	for _, bad := range []builderNetInfo{
		{Driver: "bridge"},
		{Driver: "overlay", Options: builderNetOptions},
		{Driver: "bridge", Options: map[string]string{"com.docker.network.bridge.name": builderBridge}},
		{Driver: "bridge", Options: map[string]string{"com.docker.network.bridge.name": "br-other", "com.docker.network.bridge.enable_icc": "false"}},
	} {
		if builderNetworkOK(bad) {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// eventually waits up to a few seconds for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestWithBuilder checks a build waits its turn in the workspace's queue, runs on its
// environment's builder, made on the builders' own network, and that the builder is
// stopped once the build ends and removed with its environment.
func TestWithBuilder(t *testing.T) {
	calls := fakeDocker(t)
	saved := builds
	builds = &buildQueue{limit: func() int { return 1 }, slots: map[string]*buildSlots{}}
	defer func() { builds = saved }()
	ctx := context.Background()

	first, second := builderName("ws_t", "env_a"), builderName("ws_t", "env_b")
	started, finish := make(chan string), make(chan struct{})
	firstDone := make(chan error)
	go func() {
		firstDone <- withBuilder(ctx, "ws_t", "env_a", nil, func(b string) error {
			started <- b
			<-finish
			return nil
		})
	}()
	if b := <-started; b != first {
		t.Fatalf("built on %s, want %s", b, first)
	}
	waited := make(chan struct{})
	secondDone := make(chan error)
	go func() {
		secondDone <- withBuilder(ctx, "ws_t", "env_b", func() { close(waited) }, func(b string) error {
			started <- b
			return nil
		})
	}()
	select {
	case <-waited:
	case b := <-started:
		t.Fatalf("a second build ran on %s while the workspace's only place was taken", b)
	}
	close(finish)
	if b := <-started; b != second {
		t.Errorf("second build on %s, want %s", b, second)
	}
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}

	log := calls()
	for _, want := range []string{
		"network create --driver bridge --label tarmac.network=builds -o com.docker.network.bridge.name=br-tm-builds -o com.docker.network.bridge.enable_icc=false tarmac-builds",
		"buildx create --name " + first + " --driver docker-container --driver-opt image=" + buildkitImage + " --driver-opt network=tarmac-builds",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("docker wasn't asked to %q:\n%s", want, log)
		}
	}
	if strings.Count(log, "network create") != 1 {
		t.Errorf("the builders' network was made more than once:\n%s", log)
	}
	config, _ := os.ReadFile(filepath.Join(dataDir, "builders", "buildkitd.toml"))
	if !strings.Contains(string(config), `mirrors = ["172.29.0.1:5051"]`) {
		t.Errorf("mirrors not at the builders' network's gateway:\n%s", config)
	}
	// Each builder is capped and stopped once its build ends.
	for _, b := range []string{first, second} {
		eventually(t, b+" to stop", func() bool { return strings.Contains(calls(), "buildx stop "+b) })
	}
	if !strings.Contains(calls(), "buildx prune --builder "+first+" -f --max-used-space") {
		t.Error("a builder's cache wasn't capped as its build ended")
	}

	removeBuilder(ctx, "ws_t", "env_a")
	if !strings.Contains(calls(), "buildx rm -f "+first) {
		t.Errorf("a deleted environment's builder wasn't removed:\n%s", calls())
	}
	if _, err := os.Stat(builderMarker(first)); !os.IsNotExist(err) {
		t.Errorf("a removed builder's marker was kept: %v", err)
	}
}

// TestHeldBuilderCounts counts a builder being made (its lock held, no marker yet)
// towards its workspace's limit, so it's never evicted and others go first.
func TestHeldBuilderCounts(t *testing.T) {
	unlock := builderLocks.lock(builderName("ws_h", "env_new"))
	defer unlock()
	old := time.Now().Add(-time.Hour)
	uses := withHeldBuilders([]builderUse{{builderName("ws_h", "env_old"), old}}, builderPrefix("ws_h"))
	if len(uses) != 2 {
		t.Fatalf("uses = %v", uses)
	}
	got := buildersToEvict(uses, builderName("ws_h", "env_keep"), 2)
	if len(got) != 1 || got[0] != builderName("ws_h", "env_old") {
		t.Errorf("evicted %v, want only the old builder", got)
	}
	if keys := builderLocks.keys(builderPrefix("ws_other")); len(keys) != 0 {
		t.Errorf("another workspace's held builders: %v", keys)
	}
}

// TestClearLegacyBuildSecrets removes, at start-up, the secret files earlier versions
// left in the system's temporary directory, and nothing else there.
func TestClearLegacyBuildSecrets(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	old := dataDir
	dataDir = t.TempDir()
	defer func() { dataDir = old }()
	leftover, other := filepath.Join(tmp, "tarmac-build-secrets-123"), filepath.Join(tmp, "unrelated")
	os.MkdirAll(leftover, 0o700)
	os.WriteFile(filepath.Join(leftover, "SECRET"), []byte("x"), 0o600)
	os.MkdirAll(other, 0o700)
	if err := clearBuildSecrets(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Errorf("an earlier version's secret files were kept: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("something else in the temporary directory went: %v", err)
	}
	// One the API can't remove (another user's, in a shared /tmp) is only logged: the
	// API still starts, and its own leftovers still go.
	if os.Geteuid() == 0 {
		return // root removes it anyway
	}
	stuck := filepath.Join(tmp, "tarmac-build-secrets-456")
	os.MkdirAll(stuck, 0o700)
	os.WriteFile(filepath.Join(stuck, "SECRET"), []byte("x"), 0o600)
	os.Chmod(stuck, 0o500)
	defer os.Chmod(stuck, 0o700)
	os.MkdirAll(buildSecretsDir(), 0o700)
	if err := clearBuildSecrets(); err != nil {
		t.Errorf("an earlier version's directory it can't remove stopped start-up: %v", err)
	}
	if _, err := os.Stat(buildSecretsDir()); !os.IsNotExist(err) {
		t.Errorf("the API's own leftover build secrets were kept: %v", err)
	}
}

// relayRuntime stands in for the runtime's List: a registry relay runs once docker
// was asked to run one. It answers slowly, so concurrent callers overlap.
type relayRuntime struct {
	Runtime
	calls func() string
}

// List says a container with label runs once the stand-in docker ran one with it.
func (r relayRuntime) List(ctx context.Context, label string, all bool) ([]InstanceInfo, error) {
	time.Sleep(20 * time.Millisecond)
	if strings.Contains(r.calls(), "--label "+label+" ") {
		return []InstanceInfo{{Name: registryRelay}}, nil
	}
	return nil, nil
}

// TestRegistryRelayOnce replaces a node's registry relay once when two transfers to it
// find it out of date together: neither removes the one the other just started.
func TestRegistryRelayOnce(t *testing.T) {
	calls := fakeDocker(t)
	saved := runner
	runner = relayRuntime{calls: calls}
	defer func() { runner = saved }()
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := ensureRegistryRelay(context.Background(), localNode); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := strings.Count(calls(), "rm -f "+registryRelay); n != 1 {
		t.Errorf("the relay was replaced %d times:\n%s", n, calls())
	}
}
