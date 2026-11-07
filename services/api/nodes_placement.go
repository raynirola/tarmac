// Placement: which node runs what. Replicas spread across their cluster's reachable
// nodes, most free memory first; a service whose data lives on one node (a database, an
// app with volumes) is pinned there.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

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
// spread across nodes before doubling up. It fails if none of the cluster's nodes is up.
func (f *nodeFleet) placeOn(clusterID string, count int) ([]*node, error) {
	var candidates []*node
	for _, n := range f.clusterNodes(clusterID) {
		if n.up.Load() {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) == 0 {
		slog.Error("no node of the cluster is reachable", "cluster", clusterID)
		return nil, fmt.Errorf("there's no room to run this right now; try again in a few minutes")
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
		if !n.up.Load() && !waitForNode(ctx, n, nodeWait) { // its link may be reconnecting
			slog.Error("the node holding a service's data isn't reachable", "service", svc.ID, "node", n.ID)
			return nil, fmt.Errorf("%s is temporarily unavailable; try again in a few minutes", svc.Name)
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
