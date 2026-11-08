// The nodes as the platform's operators see them: GET /v1/nodes lists each node, whether
// it answers, and what's reserved on it.

package main

import (
	"context"
	"net/http"
)

// NodeInfo is a node as the API lists it.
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
	// NetworkPolicy is "ok" once its containers are kept from the node and the platform
	// (egress.go), else what's wrong.
	NetworkPolicy string `json:"network_policy"`
}

// nodeInfos describes every node, the local one first.
func nodeInfos() []NodeInfo {
	var out []NodeInfo
	for _, n := range fleet.all() {
		info := NodeInfo{ID: n.ID, Cluster: n.Cluster, Up: n.up.Load(), Address: n.Address, CPUs: n.CPUs, MemoryMB: n.MemoryMB,
			ReservedMB: fleet.load(n), Default: n.Cluster == fleet.defaultCluster, NetworkPolicy: nodePolicies.status(n.ID)}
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
		return &apiError{http.StatusForbidden, "you don't have access to this"}
	}
	return nil
}

// operatorRequest says r, on a public route, is signed in as one of the platform's
// operators. Any full credential counts, a read-only token too (it only lets them read
// more), but not a sign-in still waiting for its second factor.
func (s *server) operatorRequest(r *http.Request) bool {
	c, err := s.credentialFor(r)
	if err != nil || c.Pending {
		return false
	}
	return s.needOperator(context.WithValue(r.Context(), principalKey, principal{User: c.User})) == nil
}
