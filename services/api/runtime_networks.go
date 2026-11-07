// dockerRuntime's networks (RuntimeNetworks): environments' private networks, a bridge
// on one host or an attachable overlay across a Swarm cluster, over the Engine API.
// Which kind an environment gets is decided in nodes_network.go.

package main

import (
	"context"
	"net/http"
	"strings"
)

// ensureNetworkOn creates a network with create's settings (and tarmac's environment
// label, unless create has labels of its own) on its node, unless one of that name is
// already there.
func ensureNetworkOn(ctx context.Context, name string, create map[string]any) error {
	n := nodeFor(ctx, name)
	return onNode(ctx, n, func(c *engineClient) error {
		if c.Call(ctx, http.MethodGet, "/networks/"+name, nil, nil, nil) == nil {
			return nil
		}
		create["Name"] = name
		if create["Labels"] == nil {
			create["Labels"] = map[string]string{"tarmac.network": "environment"}
		}
		err := c.Call(ctx, http.MethodPost, "/networks/create", nil, create, nil)
		if isEngineStatus(err, http.StatusConflict) || (err != nil && strings.Contains(err.Error(), "already exists")) {
			return nil
		}
		return err
	})
}

// EnsureNetwork creates a bridge network if it doesn't exist.
func (dockerRuntime) EnsureNetwork(ctx context.Context, name string) error {
	return ensureNetworkOn(ctx, name, map[string]any{})
}

// EnsureClusterNetwork creates an attachable overlay network if it doesn't exist.
func (dockerRuntime) EnsureClusterNetwork(ctx context.Context, name string) error {
	return ensureNetworkOn(ctx, name, map[string]any{"Driver": "overlay", "Attachable": true})
}

// RemoveNetwork deletes a network on its node.
func (dockerRuntime) RemoveNetwork(ctx context.Context, name string) error {
	return onNode(ctx, nodeFor(ctx, name), func(c *engineClient) error {
		return c.Call(ctx, http.MethodDelete, "/networks/"+name, nil, nil, nil)
	})
}
