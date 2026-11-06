// Finding and removing deployments' containers across the fleet's nodes, by their
// tarmac.deployment label. The docker CLI helpers are in deploy_docker.go.

package main

import (
	"context"
	"strings"
)

// deploymentContainers names a deployment's containers, on every node.
func deploymentContainers(ctx context.Context, deploymentID string) ([]string, error) {
	return labelled(ctx, "label=tarmac.deployment="+deploymentID)
}

// labelled names the containers matching a docker ps filter, on every reachable node.
// It records each container's node (fleet.record); on an error it returns the names
// found so far.
func labelled(ctx context.Context, filter string) ([]string, error) {
	var names []string
	for _, n := range fleet.all() {
		if !n.up.Load() {
			continue
		}
		list, err := runner.List(withNode(ctx, n), strings.TrimPrefix(filter, "label="), true)
		if err != nil {
			return names, err
		}
		for _, in := range list {
			fleet.record(in.Name, n)
			names = append(names, in.Name)
		}
	}
	return names, nil
}

// removeContainers removes containers by name, each on its node.
func removeContainers(ctx context.Context, names []string) {
	byNode := map[*node][]string{}
	for _, name := range names {
		n := fleet.nodeOf(name)
		byNode[n] = append(byNode[n], name)
	}
	for n, group := range byNode {
		runner.Remove(withNode(ctx, n), group...)
	}
}

// removeDeploymentContainers removes a deployment's containers on every reachable node,
// best effort: if they can't be listed, nothing is removed.
func removeDeploymentContainers(ctx context.Context, deploymentID string) {
	if names, err := deploymentContainers(ctx, deploymentID); err == nil && len(names) > 0 {
		removeContainers(ctx, names)
	}
}

// ensureNetwork creates a network if it doesn't exist yet.
func ensureNetwork(ctx context.Context, name string) error {
	return runner.EnsureNetwork(ctx, name)
}
