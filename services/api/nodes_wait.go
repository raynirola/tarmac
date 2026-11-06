// Waiting for nodes: riding out the tunnel's reconnects, and failing fast once a node
// has been found to be in an outage. onNode (engineapi.go) and docker (deploy.go) wait
// here when a node's link drops.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// nodeWait is how long a command waits for a node to come back before failing.
const nodeWait = 90 * time.Second

// outageTry is how long a call waits for a node already found to be in an outage.
var outageTry = 5 * time.Second

// waitForNode waits until node n answers again (a ping to its Docker through its
// socket's /_ping), for up to max. The local node never needs it.
//
// Once a full wait has given up, the node is in an outage: later calls get one short try
// instead of another full wait, so a deploy (or anything) needing a node that stays
// down fails within seconds, saying so, rather than stalling call after call. The
// outage ends when the node answers.
func waitForNode(ctx context.Context, n *node, max time.Duration) bool {
	if n == nil || !n.remote() {
		return false
	}
	if n.outageSince.Load() != 0 {
		max = min(max, outageTry)
	}
	ok := pingUntil(ctx, n, max)
	if ok {
		n.outageSince.Store(0)
	} else if ctx.Err() == nil {
		n.outageSince.CompareAndSwap(0, time.Now().UnixNano())
	}
	return ok
}

// unreachable is err from a call to node n that waiting couldn't save, saying so.
func unreachable(n *node, err error) error {
	if n == nil || err == nil {
		return err
	}
	if since := n.outageSince.Load(); since != 0 {
		return fmt.Errorf("node %s has been unreachable for %s: %w", n.ID, (time.Since(time.Unix(0, since)) + nodeWait).Round(time.Second), err)
	}
	return err
}

// pingUntil pings node n every second until it answers (true) or max has passed or ctx
// ended (false). Each ping gets 5 seconds.
func pingUntil(ctx context.Context, n *node, max time.Duration) bool {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := ping(pctx, n)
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

// waitForRemoteNodes waits for every remote node that doesn't answer, e.g. before
// retrying something whose node isn't known.
func waitForRemoteNodes(ctx context.Context, max time.Duration) {
	for _, n := range fleet.remoteNodes() {
		waitForNode(ctx, n, max)
	}
}

// waitForNodes waits (briefly) until the remote nodes answer, so start-up work that
// touches every node (recovering interrupted runs, routes) sees them.
func waitForNodes(timeout time.Duration) {
	if len(fleet.remoteNodes()) == 0 {
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		fleet.refresh(ctx)
		cancel()
		all := true
		for _, n := range fleet.remoteNodes() {
			all = all && n.up.Load()
		}
		if all {
			return
		}
		time.Sleep(time.Second)
	}
	slog.Warn("not every node answered at start-up; work on them waits until they do")
}
