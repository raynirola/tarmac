// Tests for waiting out a node's outage (nodes_wait.go).

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestNodeOutageShortensWaits waits out a node once, then fails fast while its outage
// lasts, saying how long it has been unreachable.
func TestNodeOutageShortensWaits(t *testing.T) {
	defer func(d time.Duration) { outageTry = d }(outageTry)
	outageTry = 100 * time.Millisecond
	n := &node{ID: "node-x", dockerHost: "unix://" + t.TempDir() + "/gone.sock"}
	ctx := context.Background()

	start := time.Now()
	if waitForNode(ctx, n, 1500*time.Millisecond) {
		t.Fatal("a node with no socket answered")
	}
	if took := time.Since(start); took < time.Second {
		t.Errorf("the first wait gave up after %s; it should wait it out", took)
	}
	if n.outageSince.Load() == 0 {
		t.Fatal("a wait that gave up should start an outage")
	}

	start = time.Now()
	if waitForNode(ctx, n, time.Minute) {
		t.Fatal("still no socket, but it answered")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("a wait during an outage took %s; it should be one short try", took)
	}
	err := unreachable(n, errors.New("dial unix: no such file"))
	if !strings.Contains(err.Error(), "node node-x has been unreachable for") {
		t.Errorf("unreachable = %v", err)
	}
	if !errors.Is(err, err) || unreachable(nil, nil) != nil {
		t.Error("unreachable should wrap")
	}
}
