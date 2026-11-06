// Tests for placing replicas on nodes (nodes_placement.go), and for splitting docker
// ps output (fields, deploy.go).

package main

import (
	"context"
	"testing"
)

// TestFields splits docker ps lines, padding ones that lost their trailing tabs.
func TestFields(t *testing.T) {
	// The last line of docker ps output loses its trailing tabs when output is trimmed.
	for in, want := range map[string][]string{"a\tb\tc\td": {"a", "b", "c", "d"}, "a\tb": {"a", "b", "", ""}, "a": {"a", "", "", ""}} {
		got := fields(in, 4)
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("fields(%q) = %q, want %q", in, got, want)
				break
			}
		}
	}
}

// TestPlaceOn spreads replicas across a cluster's reachable nodes, least loaded first.
func TestPlaceOn(t *testing.T) {
	f := &nodeFleet{nodes: map[string]*node{}, clusters: map[string]*cluster{"c": {ID: "c"}}, where: map[string]string{}}
	for _, id := range []string{"n1", "n2", "n3"} {
		n := &node{ID: id, Cluster: "c", MemoryMB: 3584}
		n.up.Store(true)
		f.nodes[id] = n
	}
	f.nodes[localNode] = &node{ID: localNode, Cluster: localNode}
	f.where["tarmac-svc_a-1"], f.where["tarmac-svc_b-1"] = "n1", "n1" // n1 is busiest
	got, err := f.placeOn("c", 3)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, n := range got {
		seen[n.ID] = true
	}
	if len(seen) != 3 {
		t.Errorf("three replicas should land on three nodes: %v", []string{got[0].ID, got[1].ID, got[2].ID})
	}
	if got[0].ID == "n1" {
		t.Error("the busiest node got the first replica")
	}
	f.nodes["n2"].up.Store(false)
	f.nodes["n3"].up.Store(false)
	if got, _ := f.placeOn("c", 2); got[0].ID != "n1" || got[1].ID != "n1" {
		t.Error("with one node up, every replica goes there")
	}
	f.nodes["n1"].up.Store(false)
	if _, err := f.placeOn("c", 1); err == nil {
		t.Error("placed on a cluster with no node up")
	}
	_ = context.Background
}
