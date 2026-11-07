// Running the docker CLI against the right node (nodes.go): docker and dockerOutput,
// which wait out a node whose link dropped and try again, and the helpers they share.
// Listing and removing a deployment's containers is in deploy_containers.go.

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

// docker runs a docker command on the right node (nodes.go), writing its output to out.
// If the link to its node drops (the tunnel reconnecting), it waits for the node and
// tries again, twice at most.
func docker(ctx context.Context, out io.Writer, args ...string) error {
	return dockerPassing(ctx, out, nil, args...)
}

// dockerPassing is docker with values the command passes on by name (dockerCmdEnv).
func dockerPassing(ctx context.Context, out io.Writer, passed []string, args ...string) error {
	for attempt := 0; ; attempt++ {
		var tail tailBuffer
		cmd := dockerCmdEnv(ctx, passed, args...)
		cmd.Stdout, cmd.Stderr = io.MultiWriter(out, &tail), io.MultiWriter(out, &tail)
		err := cmd.Run()
		if err == nil || attempt == 2 || !isNodeConnError(tail.String()) {
			return err
		}
		if n := nodeOfCmd(ctx, args); !waitForNode(ctx, n, nodeWait) {
			return unreachable(n, err)
		}
		slog.Warn("a node's link dropped mid-command; retrying", "cmd", args[0], "attempt", attempt+2)
	}
}

// tailBuffer keeps the last few KB written to it, for error checks on long output.
type tailBuffer struct{ b []byte }

// Write keeps p's bytes, dropping all but the last 4 KB. It never fails.
func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(p), nil
}

// String returns what the buffer holds.
func (t *tailBuffer) String() string { return string(t.b) }

// dockerOutputOnce is dockerOutput without waiting for a node: for checking whether
// nodes answer at all (fleet.refresh), which mustn't stall on one that doesn't.
func dockerOutputOnce(ctx context.Context, args ...string) (string, error) {
	out, err := dockerCmd(ctx, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
	}
	return strings.TrimSpace(string(out)), nil
}

// dockerOutput runs a docker command and returns its output; like docker, it waits out
// a node whose link dropped and tries again.
func dockerOutput(ctx context.Context, args ...string) (string, error) {
	for attempt := 0; ; attempt++ {
		out, err := dockerCmd(ctx, args...).CombinedOutput()
		if err == nil {
			return strings.TrimSpace(string(out)), nil
		}
		if attempt == 2 || !isNodeConnError(string(out)) {
			return "", fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
		}
		if n := nodeOfCmd(ctx, args); !waitForNode(ctx, n, nodeWait) {
			return "", unreachable(n, fmt.Errorf("%w: %s", err, bytes.TrimSpace(out)))
		}
		slog.Warn("a node's link dropped mid-command; retrying", "cmd", args[0], "attempt", attempt+2)
	}
}

// fields splits a tab-separated line of docker --format output into n fields. Empty
// trailing fields (labels a container doesn't have) may have been trimmed away with the
// output's trailing whitespace, so short lines are padded.
func fields(line string, n int) []string {
	f := strings.SplitN(line, "\t", n)
	for len(f) < n {
		f = append(f, "")
	}
	return f
}
