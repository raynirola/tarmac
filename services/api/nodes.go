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
//
// This file holds the fleet's configuration and its map of what is where. Routing
// commands is in nodes_routing.go, placement in nodes_placement.go, waiting out a node's
// outage in nodes_wait.go, networks and published ports in nodes_network.go, images in
// nodes_images.go, and the operators' API in nodes_api.go.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// localNode is the ID of the Docker host the platform runs on, and of its cluster.
const localNode = "local"

// node is one Docker host: its configuration from nodes.json, and whether it answers.
type node struct {
	ID       string `json:"id"`
	Cluster  string `json:"cluster"`
	Socket   string `json:"socket"`  // the Docker socket's path on the SSH host
	Address  string `json:"address"` // where its published app ports are reached (through the SOCKS proxy)
	CPUs     int    `json:"cpus"`
	MemoryMB int    `json:"memory_mb"`

	dockerHost  string       // DOCKER_HOST for it; empty for the local node (the environment's)
	up          atomic.Bool  // its Docker answers
	outageSince atomic.Int64 // when a wait for it gave up (unix ns); 0 while it answers
}

// remote says the node is reached through the tunnel, not the local host.
func (n *node) remote() bool { return n.ID != localNode }

// cluster is a set of nodes on one private network.
type cluster struct {
	ID      string `json:"id"`
	Manager string `json:"manager"` // a Swarm manager node, where overlay networks are created
	// S3Endpoint is how databases on its nodes reach object storage (the tunnel's relay).
	S3Endpoint string `json:"s3_endpoint"`
}

// overlay says the cluster's networks are Swarm overlays, not the local host's bridges.
func (c *cluster) overlay() bool { return c.ID != localNode }

// nodesConfig is nodes.json: the remote nodes, their clusters, and how to reach them.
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
		// Registry is where nodes reach the image registry on the SSH host, e.g.
		// 192.168.64.1:15050. Set, images go to nodes through the registry (only the layers
		// they lack); unset, as whole-image copies.
		Registry string `json:"registry"`
	} `json:"relay"`
	Clusters []*cluster `json:"clusters"`
	Nodes    []*node    `json:"nodes"`
}

// nodeFleet is every node and cluster, and where each container and volume lives.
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

// init marks the local node up: it never goes through the tunnel.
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

// node is the node with that ID; the local node if there's none.
func (f *nodeFleet) node(id string) *node {
	if n, ok := f.nodes[id]; ok {
		return n
	}
	return f.nodes[localNode]
}

// remoteNodes are the nodes reached through the tunnel, by ID.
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

// all is every node: the local one first, then the remote ones by ID.
func (f *nodeFleet) all() []*node { return append([]*node{f.nodes[localNode]}, f.remoteNodes()...) }

// clusterNodes are a cluster's nodes, in all's order.
func (f *nodeFleet) clusterNodes(clusterID string) []*node {
	var out []*node
	for _, n := range f.all() {
		if n.Cluster == clusterID {
			out = append(out, n)
		}
	}
	return out
}

// refresh relists every node's containers and volumes. A node that doesn't answer keeps
// its entries and is marked down.
func (f *nodeFleet) refresh(ctx context.Context) {
	for _, n := range f.all() {
		nctx := withNode(ctx, n)
		ctrs, vols, err := runner.Inventory(nctx)
		if err != nil {
			if n.up.Swap(false) {
				slog.Warn("node unreachable", "node", n.ID, "err", lastLine(err.Error()))
			}
			continue
		}
		n.outageSince.Store(0)
		if !n.up.Swap(true) {
			slog.Info("node reachable", "node", n.ID)
			nodePolicies.kick(n.ID) // it may have restarted without its network policy (egress.go)
			if f.onReturn != nil {
				f.onReturn(ctx, n)
				ctrs, vols, _ = runner.Inventory(nctx)
			}
		}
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
		for _, name := range append(ctrs, vols...) {
			f.where[name] = n.ID
		}
		f.mu.Unlock()
	}
}

// runFleet refreshes the fleet every 20 seconds, for as long as the API runs.
func (s *server) runFleet() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		fleet.refresh(ctx)
		cancel()
		time.Sleep(20 * time.Second)
	}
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
		if list, err := runner.List(ctx, label, true); err == nil {
			var names []string
			for _, in := range list {
				names = append(names, in.Name)
			}
			runner.Remove(ctx, names...)
		}
		if vols, err := runner.ListVolumes(ctx, label); err == nil {
			runner.RemoveVolumes(ctx, vols...)
		}
	})
}

// distinctNodes is nodes without repeats, in their first order.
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
