// dockerRuntime's commands inside instances (RuntimeExecs): ones it runs and waits for
// over the Engine API, and ones for the caller to run (ExecCommand, RunCommand, and
// Exec with a terminal or standard input), which use the docker CLI (nodes_routing.go).

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"

	"tarmac/api/engines"
)

// execArgs are docker exec's arguments for running cmd in a container with opts, and
// the KEY=value pairs they pass on by name: cmd's leading engines.ExecEnv elements
// become -e options (passEnv), and the rest of cmd goes after the container's name,
// where docker reads none of it. A command with an ExecEnv element anywhere else is an
// error (engines.SplitExecEnvs), never passed on.
func execArgs(name string, cmd []string, opts ExecOpts) (args, passed []string, err error) {
	env, argv, err := engines.SplitExecEnvs(cmd)
	if err != nil {
		return nil, nil, err
	}
	args = []string{"exec"}
	if opts.Stdin || opts.TTY {
		args = append(args, "-i")
	}
	if opts.TTY {
		args = append(args, "-t", "-e", "TERM=xterm-256color")
	}
	if opts.User != "" {
		args = append(args, "-u", opts.User)
	}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		flags, p := passEnv(k, v)
		args = append(args, flags...)
		if p != "" {
			passed = append(passed, p)
		}
	}
	return append(append(args, name), argv...), passed, nil
}

// ExecCommand is docker exec, for the container's node, unstarted. A command execArgs
// refuses gives a command that fails to start with its error.
func (dockerRuntime) ExecCommand(ctx context.Context, name string, cmd []string, opts ExecOpts) *exec.Cmd {
	args, passed, err := execArgs(name, cmd, opts)
	if err != nil {
		return failedCmd(ctx, err)
	}
	return dockerCmdEnv(ctx, passed, args...)
}

// failedCmd is a command that never runs: starting it returns err.
func failedCmd(ctx context.Context, err error) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker")
	cmd.Err = err
	return cmd
}

// RunCommand is docker run --rm, for the spec's node, unstarted.
func (dockerRuntime) RunCommand(ctx context.Context, spec InstanceSpec) *exec.Cmd {
	return dockerCmd(ctx, append([]string{"run", "--rm", "--name", spec.Name}, spec.args()...)...)
}

// Exec runs cmd in a container: through the docker CLI when it needs standard input or
// a terminal, otherwise over the API.
func (r dockerRuntime) Exec(ctx context.Context, name string, cmd []string, out io.Writer, opts ...ExecOpts) error {
	var o ExecOpts
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Stdin || o.TTY {
		args, passed, err := execArgs(name, cmd, o)
		if err != nil {
			return err
		}
		return dockerPassing(ctx, out, passed, args...)
	}
	return execIn(ctx, name, cmd, o.User, out, out)
}

// ExecOutput runs cmd in a container over the API and returns its output, trimmed.
func (dockerRuntime) ExecOutput(ctx context.Context, name string, cmd []string) (string, error) {
	var out bytes.Buffer
	err := execIn(ctx, name, cmd, "", &out, &out)
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, bytes.TrimSpace(out.Bytes()))
	}
	return strings.TrimSpace(out.String()), nil
}

// execIn runs a command in a container and waits for it. Its leading engines.ExecEnv
// elements become the command's environment: in the request, never in an argument
// list; one anywhere else is an error, and nothing runs. A non-zero exit is an
// *exitError.
func execIn(ctx context.Context, name string, cmd []string, user string, stdout, stderr io.Writer) error {
	env, argv, err := engines.SplitExecEnvs(cmd)
	if err != nil {
		return err
	}
	body := map[string]any{"AttachStdout": true, "AttachStderr": true, "Cmd": argv, "Env": env, "User": user}
	return onNode(ctx, nodeFor(ctx, name), func(c *engineClient) error {
		var created struct{ Id string }
		if err := c.Call(ctx, http.MethodPost, "/containers/"+name+"/exec", nil, body, &created); err != nil {
			return err
		}
		start := map[string]bool{"Detach": false, "Tty": false}
		if err := c.Stream(ctx, http.MethodPost, "/exec/"+created.Id+"/start", nil, start, stdout, stderr); err != nil {
			return err
		}
		var done struct {
			Running  bool
			ExitCode int
		}
		if err := c.Call(ctx, http.MethodGet, "/exec/"+created.Id+"/json", nil, nil, &done); err != nil {
			return err
		}
		if done.ExitCode != 0 {
			return &exitError{Code: done.ExitCode}
		}
		return nil
	})
}
