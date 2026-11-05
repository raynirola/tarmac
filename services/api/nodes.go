package main

// Nodes: the hosts that run apps, workers, job runs and databases. A cluster is a set of
// nodes on one private network: "local" is the Docker host the platform has always used
// (bridge networks); a Swarm cluster (several hosts) uses attachable overlay networks, so
// services find each other by name across nodes. Each environment lives in one cluster.
//
// Remote nodes are described in var/nodes.json (TARMAC_NODES_FILE; see
// deploy/nodes.example.json) and reached over one supervised SSH connection (tunnel.go):
// each node's Docker socket is forwarded to var/nodes/<node>.sock, a SOCKS proxy reaches
// the nodes' published app ports, and a relay lets them reach object storage here.
//
// Every docker command goes to a node: one that starts something names its node (in the
// context, withNode); one about an existing container or volume finds its node from the
// fleet's map of where each lives, rebuilt by listing the nodes.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"tarmac/api/engines"
	"time"
)

const localNode = "local"

type node struct {
	ID       string `json:"id"`
	Cluster  string `json:"cluster"`
	Socket   string `json:"socket"`  // the Docker socket's path on the SSH host
	Address  string `json:"address"` // where its published app ports are reached (through the SOCKS proxy)
	CPUs     int    `json:"cpus"`
	MemoryMB int    `json:"memory_mb"`

	dockerHost string      // DOCKER_HOST for it; empty for the local node (the environment's)
	up         atomic.Bool // its Docker answers
}

func (n *node) remote() bool { return n.ID != localNode }

type cluster struct {
	ID      string `json:"id"`
	Manager string `json:"manager"` // a Swarm manager node, where overlay networks are created
	// S3Endpoint is how databases on its nodes reach object storage (the tunnel's relay).
	S3Endpoint string `json:"s3_endpoint"`
}

func (c *cluster) overlay() bool { return c.ID != localNode }

type nodesConfig struct {
	DefaultCluster string `json:"default_cluster"` // where new environments go
	SSH            struct {
		Host   string `json:"host"`   // a Host in the SSH config
		Config string `json:"config"` // the SSH config file
	} `json:"ssh"`
	Socks string `json:"socks"` // SOCKS listen address on this machine, e.g. 127.0.0.1:1081
	Relay struct {
		Listen string `json:"listen"` // where nodes reach object storage on the SSH host, e.g. 192.168.64.1:18333
		Socat  string `json:"socat"`  // socat's path there
	} `json:"relay"`
	Clusters []*cluster `json:"clusters"`
	Nodes    []*node    `json:"nodes"`
}

type nodeFleet struct {
	cfg            nodesConfig
	nodes          map[string]*node
	clusters       map[string]*cluster
	defaultCluster string

	mu       sync.RWMutex
	where    map[string]string    // container or volume name → node ID
	recorded map[string]time.Time // when record() added a name: a refresh keeps it a minute, in case its listing predates the container

	// onReturn runs when a node that was unreachable answers again, before its containers
	// are recorded (failover.go fences old database primaries there).
	onReturn func(context.Context, *node)
}

// fleet is every node; the docker helpers use it to route commands. Set at start-up.
var fleet = &nodeFleet{nodes: map[string]*node{localNode: {ID: localNode, Cluster: localNode}},
	clusters: map[string]*cluster{localNode: {ID: localNode}}, defaultCluster: localNode, where: map[string]string{}, recorded: map[string]time.Time{}}

func init() { fleet.nodes[localNode].up.Store(true) }

// loadNodes reads the remote nodes' configuration, if there is one.
func loadNodes(dataDir string) error {
	path := env("TARMAC_NODES_FILE", filepath.Join(dataDir, "nodes.json"))
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var cfg nodesConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	fleet.cfg = cfg
	for _, c := range cfg.Clusters {
		fleet.clusters[c.ID] = c
	}
	for _, n := range cfg.Nodes {
		if n.ID == localNode || fleet.clusters[n.Cluster] == nil {
			return fmt.Errorf("%s: node %q needs a cluster that's listed (and not %q)", path, n.ID, localNode)
		}
		abs, _ := filepath.Abs(filepath.Join(dataDir, "nodes", n.ID+".sock"))
		n.dockerHost = "unix://" + abs
		fleet.nodes[n.ID] = n
	}
	if cfg.DefaultCluster != "" {
		if fleet.clusters[cfg.DefaultCluster] == nil {
			return fmt.Errorf("%s: default_cluster %q isn't listed", path, cfg.DefaultCluster)
		}
		fleet.defaultCluster = cfg.DefaultCluster
	}
	return nil
}

func (f *nodeFleet) node(id string) *node {
	if n, ok := f.nodes[id]; ok {
		return n
	}
	return f.nodes[localNode]
}

func (f *nodeFleet) remoteNodes() []*node {
	var out []*node
	for _, n := range f.nodes {
		if n.remote() {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (f *nodeFleet) all() []*node { return append([]*node{f.nodes[localNode]}, f.remoteNodes()...) }

func (f *nodeFleet) clusterNodes(clusterID string) []*node {
	var out []*node
	for _, n := range f.all() {
		if n.Cluster == clusterID {
			out = append(out, n)
		}
	}
	return out
}

// --- routing docker commands

type nodeKey struct{}

// withNode sends the context's docker commands to a node.
func withNode(ctx context.Context, n *node) context.Context {
	return context.WithValue(ctx, nodeKey{}, n)
}

func nodeFrom(ctx context.Context) *node {
	n, _ := ctx.Value(nodeKey{}).(*node)
	return n
}

// locate finds the node of the container or volume a command is about.
func (f *nodeFleet) locate(args []string) *node {
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, a := range args {
		name, _, _ := strings.Cut(a, ":") // -v vol:/path
		if id, ok := f.where[name]; ok {
			return f.node(id)
		}
	}
	return f.nodes[localNode]
}

func (f *nodeFleet) record(name string, n *node) {
	f.mu.Lock()
	f.where[name] = n.ID
	f.recorded[name] = time.Now()
	f.mu.Unlock()
}

// find is the node a container or volume is on, if it's known.
func (f *nodeFleet) find(name string) (*node, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	id, ok := f.where[name]
	if !ok {
		return nil, false
	}
	return f.node(id), true
}

// nodeOf is the node a container (or volume) is on.
func (f *nodeFleet) nodeOf(name string) *node {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if id, ok := f.where[name]; ok {
		return f.node(id)
	}
	return f.nodes[localNode]
}

// dockerCmd is a docker command for the right node.
func dockerCmd(ctx context.Context, args ...string) *exec.Cmd {
	n := nodeFrom(ctx)
	if n == nil {
		n = fleet.locate(args)
	}
	args, extraEnv := withMultilineEnv(args) // values an env file can't hold (variables.go)
	args, execEnv := withExecEnv(args)       // secrets for commands in a container (engines.ExecEnv)
	extraEnv = append(extraEnv, execEnv...)
	cmd := exec.CommandContext(ctx, "docker", args...)
	if n.dockerHost != "" || len(extraEnv) > 0 {
		cmd.Env = os.Environ()
		if n.dockerHost != "" {
			cmd.Env = append(cmd.Env, "DOCKER_HOST="+n.dockerHost)
		}
		cmd.Env = append(cmd.Env, extraEnv...)
	}
	// Remember where new containers and volumes are.
	if len(args) > 0 && args[0] == "run" {
		for i, a := range args {
			if a == "--name" && i+1 < len(args) {
				fleet.record(args[i+1], n)
			}
		}
	}
	if len(args) > 2 && args[0] == "volume" && args[1] == "create" {
		fleet.record(args[len(args)-1], n)
	}
	return cmd
}

// refresh relists every node's containers and volumes. A node that doesn't answer keeps
// its entries and is marked down.
func (f *nodeFleet) refresh(ctx context.Context) {
	for _, n := range f.all() {
		nctx := withNode(ctx, n)
		ctrs, err := dockerOutputOnce(nctx, "ps", "-a", "--format", "{{.Names}}")
		if err != nil {
			if n.up.Swap(false) {
				slog.Warn("node unreachable", "node", n.ID, "err", lastLine(err.Error()))
			}
			continue
		}
		if !n.up.Swap(true) {
			slog.Info("node reachable", "node", n.ID)
			if f.onReturn != nil {
				f.onReturn(ctx, n)
				ctrs, _ = dockerOutputOnce(nctx, "ps", "-a", "--format", "{{.Names}}")
			}
		}
		vols, _ := dockerOutputOnce(nctx, "volume", "ls", "-q")
		f.mu.Lock()
		for name, id := range f.where { // forget what's gone from this node
			if id == n.ID && time.Since(f.recorded[name]) > time.Minute {
				delete(f.where, name)
			}
		}
		for name, at := range f.recorded {
			if time.Since(at) > time.Minute {
				delete(f.recorded, name)
			}
		}
		for _, name := range append(strings.Fields(ctrs), strings.Fields(vols)...) {
			f.where[name] = n.ID
		}
		f.mu.Unlock()
	}
}

func (s *server) runFleet() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		fleet.refresh(ctx)
		cancel()
		time.Sleep(20 * time.Second)
	}
}

// --- what runs where

// load is the memory a node's platform containers are reserved: 512MB each (apps and
// workers run with --memory 512m; databases are counted the same).
func (f *nodeFleet) load(n *node) int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	count := 0
	for name, id := range f.where {
		if id == n.ID && strings.HasPrefix(name, "tarmac-svc_") && !strings.HasSuffix(name, "-data") {
			count++
		}
	}
	return count * 512
}

// placeOn picks count nodes in a cluster for replicas: the most free memory first, and
// spread across nodes before doubling up.
func (f *nodeFleet) placeOn(clusterID string, count int) ([]*node, error) {
	var candidates []*node
	for _, n := range f.clusterNodes(clusterID) {
		if n.up.Load() {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no node of cluster %s is reachable", clusterID)
	}
	free := map[string]int{}
	for _, n := range candidates {
		capacity := n.MemoryMB
		if capacity == 0 {
			capacity = 1 << 20 // the local host: not limited here
		}
		free[n.ID] = capacity - f.load(n)
	}
	// Spread first: a node with fewer of these replicas wins; then the most free memory.
	placed := map[string]int{}
	var out []*node
	for range count {
		sort.SliceStable(candidates, func(i, j int) bool {
			a, b := candidates[i].ID, candidates[j].ID
			if placed[a] != placed[b] {
				return placed[a] < placed[b]
			}
			return free[a] > free[b]
		})
		n := candidates[0]
		out = append(out, n)
		placed[n.ID]++
		free[n.ID] -= 512
	}
	return out, nil
}

// pinnedNode is where a service whose data lives on one node runs (databases, apps with
// volumes): chosen once, then kept.
func (s *server) pinnedNode(ctx context.Context, svc Service) (*node, error) {
	if svc.NodeID != "" {
		n := fleet.node(svc.NodeID)
		if !n.up.Load() {
			return nil, fmt.Errorf("%s's data is on node %s, which isn't reachable", svc.Name, n.ID)
		}
		return n, nil
	}
	nodes, err := fleet.placeOn(svc.env.Cluster, 1)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET node_id = $2 WHERE id = $1 AND node_id IS NULL`, svc.ID, nodes[0].ID); err != nil {
		return nil, err
	}
	return nodes[0], nil
}

// --- networks and images

// ensureEnvNetwork makes an environment's private network: a bridge on the local host,
// or an attachable overlay (created on a manager) in a Swarm cluster.
func ensureEnvNetwork(ctx context.Context, env Environment) error {
	c := fleet.clusters[env.Cluster]
	if c == nil {
		return fmt.Errorf("environment %s is in cluster %q, which isn't configured", env.Name, env.Cluster)
	}
	name := envNetwork(env)
	if !c.overlay() {
		return ensureNetwork(withNode(ctx, fleet.node(localNode)), name)
	}
	mctx := withNode(ctx, fleet.node(c.Manager))
	if _, err := dockerOutput(mctx, "network", "inspect", name); err == nil {
		return nil
	}
	_, err := dockerOutput(mctx, "network", "create", "-d", "overlay", "--attachable", "--label", "tarmac.network=environment", name)
	if err != nil && strings.Contains(err.Error(), "already exists") {
		return nil
	}
	return err
}

var imageCopies sync.Map // node/image → *sync.Mutex

// copySlots bounds how many images cross the SSH tunnel at once: a burst of deploys (a
// push to several linked repos) used to send them all together, each taking many
// minutes, and starve the tunnel's Docker and health-check traffic.
var copySlots = make(chan struct{}, 2)

// ensureImage copies an image built here to a remote node, if it isn't there yet. The
// copy is compressed (docker load takes gzip), checked, and retried if it fails.
// Registry images (deployed with --image) are pulled by the node instead.
func ensureImage(ctx context.Context, n *node, image string, log io.Writer) error {
	if !builtHere(image) {
		return pullImage(ctx, n, image, log)
	}
	if !n.remote() {
		return nil
	}
	mu, _ := imageCopies.LoadOrStore(n.ID+"/"+image, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	nctx := withNode(ctx, n)
	if docker(nctx, io.Discard, "image", "inspect", image) == nil {
		return nil
	}
	select {
	case copySlots <- struct{}{}:
		defer func() { <-copySlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	start := time.Now()
	err := retry(ctx, 3, "copying "+image+" to "+n.ID, func() error {
		if err := copyImage(ctx, n, image); err != nil {
			return err
		}
		if err := docker(nctx, io.Discard, "image", "inspect", image); err != nil {
			return fmt.Errorf("the image isn't on %s after loading it", n.ID)
		}
		return nil
	})
	if err != nil {
		return infra(err)
	}
	fmt.Fprintf(log, "==> copied the image to %s in %s\n", n.ID, time.Since(start).Round(100*time.Millisecond))
	return nil
}

// copyImage streams docker save here, gzipped, into docker load on the node.
func copyImage(ctx context.Context, n *node, image string) error {
	save := dockerCmd(withNode(ctx, fleet.node(localNode)), "save", image)
	load := dockerCmd(withNode(ctx, n), "load")
	out, err := save.StdoutPipe()
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	var saveErrs, loadErrs bytes.Buffer
	save.Stderr, load.Stdin, load.Stdout, load.Stderr = &saveErrs, pr, io.Discard, &loadErrs
	if err := save.Start(); err != nil {
		return err
	}
	go func() {
		zw, _ := gzip.NewWriterLevel(pw, gzip.BestSpeed)
		_, err := io.Copy(zw, out)
		pw.CloseWithError(errors.Join(err, zw.Close()))
	}()
	loadErr := load.Run()
	pr.CloseWithError(io.ErrClosedPipe) // unblocks the compressor if load stopped early
	if loadErr != nil {
		save.Process.Kill()
		save.Wait()
		return fmt.Errorf("copying %s to %s: %w: %s", image, n.ID, loadErr, lastLine(loadErrs.String()+saveErrs.String()))
	}
	if err := save.Wait(); err != nil {
		return fmt.Errorf("copying %s to %s: %w: %s", image, n.ID, err, lastLine(saveErrs.String()))
	}
	return nil
}

// --- reaching published ports

// hostPortAddr is where a published port on a node is reached from here.
func hostPortAddr(n *node, port int) string {
	if n.remote() {
		return net.JoinHostPort(n.Address, fmt.Sprint(port))
	}
	return net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
}

// publishIP is the address a node publishes app ports on: loopback here; on a remote
// node, its address on the SSH host's VM network, which the SOCKS proxy reaches.
func publishIP(n *node) string {
	if n.remote() {
		return n.Address
	}
	return "127.0.0.1"
}

// nodeDialer dials published ports, through the SOCKS proxy for remote nodes.
func nodeDialer(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(addr)
	for _, n := range fleet.remoteNodes() {
		if n.Address == host && fleet.cfg.Socks != "" {
			return socksDial(ctx, fleet.cfg.Socks, addr)
		}
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

var nodeHTTP = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: nodeDialer},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// --- API

type NodeInfo struct {
	ID         string `json:"id"`
	Cluster    string `json:"cluster"`
	Up         bool   `json:"up"`
	Address    string `json:"address,omitempty"`
	CPUs       int    `json:"cpus,omitempty"`
	MemoryMB   int    `json:"memory_mb,omitempty"`
	ReservedMB int    `json:"reserved_mb"`
	Containers int    `json:"containers"`
	Default    bool   `json:"default_cluster"`
}

func nodeInfos() []NodeInfo {
	var out []NodeInfo
	for _, n := range fleet.all() {
		info := NodeInfo{ID: n.ID, Cluster: n.Cluster, Up: n.up.Load(), Address: n.Address, CPUs: n.CPUs, MemoryMB: n.MemoryMB,
			ReservedMB: fleet.load(n), Default: n.Cluster == fleet.defaultCluster}
		info.Containers = info.ReservedMB / 512
		out = append(out, info)
	}
	return out
}

// handleNodes lists the nodes, for the platform's operators.
func (s *server) handleNodes(w http.ResponseWriter, r *http.Request) {
	if err := s.needOperator(r.Context()); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nodeInfos())
}

// needOperator allows the platform's operators: accounts flagged by whoever runs the
// platform (`just operator <email>`), whatever their workspaces.
func (s *server) needOperator(ctx context.Context) error {
	p, _ := principalFrom(ctx)
	var operator bool
	s.db.QueryRow(ctx, `SELECT operator FROM users WHERE id = $1`, p.User.ID).Scan(&operator)
	if !operator {
		return &apiError{http.StatusForbidden, "this is for the platform's operators"}
	}
	return nil
}

// onEachNode runs fn once per reachable node, with its docker commands going there.
func onEachNode(ctx context.Context, fn func(ctx context.Context)) {
	for _, n := range fleet.all() {
		if n.up.Load() {
			fn(withNode(ctx, n))
		}
	}
}

// removeLabelled removes the containers and volumes with a label, on every node.
func removeLabelled(ctx context.Context, label string) {
	onEachNode(ctx, func(ctx context.Context) {
		if out, err := dockerOutput(ctx, "ps", "-aq", "--filter", "label="+label); err == nil && out != "" {
			docker(ctx, io.Discard, append([]string{"rm", "-f"}, strings.Fields(out)...)...)
		}
		if out, err := dockerOutput(ctx, "volume", "ls", "-q", "--filter", "label="+label); err == nil && out != "" {
			docker(ctx, io.Discard, append([]string{"volume", "rm"}, strings.Fields(out)...)...)
		}
	})
}

func nodeOrLocal(ctx context.Context) *node {
	if n := nodeFrom(ctx); n != nil {
		return n
	}
	return fleet.node(localNode)
}

func distinctNodes(nodes []*node) []*node {
	seen := map[string]bool{}
	var out []*node
	for _, n := range nodes {
		if !seen[n.ID] {
			seen[n.ID] = true
			out = append(out, n)
		}
	}
	return out
}

// placeReplicas picks a node per replica: the node holding a service's volumes, else
// spread across its environment's cluster.
func (s *server) placeReplicas(ctx context.Context, svc Service, replicas int) ([]*node, error) {
	vols, err := s.listVolumes(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	if len(vols) > 0 {
		n, err := s.pinnedNode(ctx, svc)
		if err != nil {
			return nil, err
		}
		out := make([]*node, replicas)
		for i := range out {
			out[i] = n
		}
		return out, nil
	}
	return fleet.placeOn(svc.env.Cluster, replicas)
}

// withExecEnv turns engines.ExecEnv elements of a docker exec command into -e KEY
// options, returning their KEY=value pairs for the docker client's environment.
func withExecEnv(args []string) ([]string, []string) {
	if len(args) == 0 || args[0] != "exec" {
		return args, nil
	}
	var keys, env []string
	out := make([]string, 0, len(args))
	for _, a := range args {
		if k, v, ok := engines.SplitExecEnv(a); ok {
			keys, env = append(keys, "-e", k), append(env, k+"="+v)
			continue
		}
		out = append(out, a)
	}
	if env == nil {
		return args, nil
	}
	return append(append([]string{"exec"}, keys...), out[1:]...), env
}

// isNodeConnError says an error is the platform's link to a node failing (the SSH
// tunnel dropping and reconnecting), not the command: worth waiting out and retrying.
// A request that never reached the node's Docker is safe to send again.
func isNodeConnError(msg string) bool {
	for _, s := range []string{"Cannot connect to the Docker daemon", "error during connect", "connect: no such file or directory",
		"connect: connection refused", "broken pipe", "unexpected EOF"} {
		if strings.Contains(msg, s) && (strings.Contains(msg, ".sock") || strings.Contains(msg, "Docker daemon") || strings.Contains(msg, "during connect")) {
			return true
		}
	}
	return false
}

// nodeWait is how long a command waits for a node to come back before failing.
const nodeWait = 90 * time.Second

// waitForNode waits until node n answers again (a quick docker version through its
// socket), for up to max. The local node never needs it.
func waitForNode(ctx context.Context, n *node, max time.Duration) bool {
	if n == nil || !n.remote() {
		return false
	}
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		probe := exec.CommandContext(pctx, "docker", "version", "--format", "{{.Server.Version}}")
		probe.Env = append(os.Environ(), "DOCKER_HOST="+n.dockerHost)
		err := probe.Run()
		cancel()
		if err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}

// waitForNodes waits for every remote node that doesn't answer, e.g. before retrying
// something whose node isn't known.
func waitForRemoteNodes(ctx context.Context, max time.Duration) {
	for _, n := range fleet.remoteNodes() {
		waitForNode(ctx, n, max)
	}
}

// nodeOfCmd is the node a docker command goes to, as dockerCmd picks it.
func nodeOfCmd(ctx context.Context, args []string) *node {
	if n := nodeFrom(ctx); n != nil {
		return n
	}
	return fleet.locate(args)
}
