// Routing docker commands to nodes: the node a context names, the fleet's map of where
// each container and volume lives, and docker CLI commands for the right node
// (dockerCmd), with secrets kept out of their arguments and the API's own environment
// kept out of theirs (toolenv.go). API requests are routed the same way (engineapi.go).

package main

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"time"

	"tarmac/api/engines"
)

// nodeKey is the context key for the node commands go to.
type nodeKey struct{}

// withNode sends the context's docker commands to a node.
func withNode(ctx context.Context, n *node) context.Context {
	return context.WithValue(ctx, nodeKey{}, n)
}

// nodeFrom is the node the context's commands go to; nil if it names none.
func nodeFrom(ctx context.Context) *node {
	n, _ := ctx.Value(nodeKey{}).(*node)
	return n
}

// nodeOrLocal is the context's node, else the local one.
func nodeOrLocal(ctx context.Context) *node {
	if n := nodeFrom(ctx); n != nil {
		return n
	}
	return fleet.node(localNode)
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

// record notes that a container or volume is on node n, kept through refreshes for a
// minute in case their listing predates it.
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

// nodeOfCmd is the node a docker command goes to, as dockerCmd picks it.
func nodeOfCmd(ctx context.Context, args []string) *node {
	if n := nodeFrom(ctx); n != nil {
		return n
	}
	return fleet.locate(args)
}

// dockerCmd is a docker command for the right node.
func dockerCmd(ctx context.Context, args ...string) *exec.Cmd {
	return dockerCmdEnv(ctx, nil, args...)
}

// dockerCmdEnv is dockerCmd with values the command passes on by name (-e KEY, see
// passEnv), as KEY=value pairs for the docker client's environment. The client starts
// with the platform's minimal environment (toolEnv), never the API's own, and nothing
// in args can add to it. Arguments holding a NUL byte (an ExecEnv element out of
// place) give a command that fails to start, so a secret never reaches docker's
// arguments.
func dockerCmdEnv(ctx context.Context, passed []string, args ...string) *exec.Cmd {
	if slices.ContainsFunc(args, func(a string) bool { return strings.ContainsRune(a, 0) }) {
		return failedCmd(ctx, engines.ErrMisplacedExecEnv) // an ExecEnv element out of place
	}
	n := nodeFrom(ctx)
	if n == nil {
		n = fleet.locate(args)
	}
	args, multiline := withMultilineEnv(args) // values an env file can't hold (variables.go)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = registryEnv(ctx, args, toolEnv(n.dockerHost, append(slices.Clone(passed), multiline...)...))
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
