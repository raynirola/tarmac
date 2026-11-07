// Caps that keep one tenant's workload from starving the others: the processes and log
// files of every tenant container, how much a source archive may unpack to, how much
// output a deploy, run or operation log keeps, how long a pre-deploy command or job run
// may take, how many shells and database tunnels a user, a workspace and the API host
// may hold open, and how much log a workspace may keep. Each has a default an operator
// can change through the environment (.env.example).

package main

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// envCount is the environment variable key as a whole number of at least min, or
// fallback when it's unset or not one.
func envCount(key string, fallback, min int64) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(env(key, "")), 10, 64)
	if err != nil || n < min {
		return fallback
	}
	return n
}

// envBytes is the environment variable key as a size, like 50mb or 4gb (see parseBytes),
// or fallback when it's unset or not one.
func envBytes(key string, fallback int64) int64 {
	if n, ok := parseBytes(env(key, "")); ok {
		return n
	}
	return fallback
}

// envDuration is the environment variable key as a positive duration, like 30m, or
// fallback when it's unset or not one.
func envDuration(key string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(env(key, "")))
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

// parseBytes reads a positive size: a number of bytes, optionally followed by k, m, g
// or t (with or without a trailing b, any case; powers of 1024).
func parseBytes(s string) (int64, bool) {
	s = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), "b")
	shift := 0
	if i := len(s) - 1; i >= 0 {
		if k := strings.IndexByte("kmgt", s[i]); k >= 0 {
			shift, s = 10*(k+1), s[:i]
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > (1<<62)>>shift {
		return 0, false
	}
	return n << shift, true
}

// containerPidsLimit is how many processes and threads a tenant container may run at
// once (CONTAINER_PIDS_LIMIT, default 4096; 0 for none): enough for any app or
// database, too few for a fork bomb to exhaust its node.
func containerPidsLimit() int64 { return envCount("CONTAINER_PIDS_LIMIT", 4096, 0) }

// containerLogMaxSize and containerLogMaxFiles bound a tenant container's own log on
// its node: Docker rotates it at CONTAINER_LOG_MAX_SIZE (default 10mb) and keeps
// CONTAINER_LOG_MAX_FILES files (default 3). The platform collects the output as it's
// written, so rotation loses nothing it keeps.
func containerLogMaxSize() int64  { return envBytes("CONTAINER_LOG_MAX_SIZE", 10<<20) }
func containerLogMaxFiles() int64 { return envCount("CONTAINER_LOG_MAX_FILES", 3, 1) }

// containerLogOpts are the json-file log driver's options for a tenant container.
func containerLogOpts() map[string]string {
	return map[string]string{
		"max-size": strconv.FormatInt(containerLogMaxSize(), 10),
		"max-file": strconv.FormatInt(containerLogMaxFiles(), 10),
	}
}

// cappedBuilders are the builders capBuilder has capped since the API started.
var cappedBuilders sync.Map

// capBuilder gives the builder called name's BuildKit container, which runs every build
// step on it, the tenant containers' PIDs limit (buildx can't set one at creation).
// It's done once per builder container per API start (fresh: the builder was just
// made); a failure is only logged.
func capBuilder(ctx context.Context, name string, fresh bool) {
	n := containerPidsLimit()
	if _, done := cappedBuilders.Load(name); (done && !fresh) || n <= 0 {
		return
	}
	if err := setPidsLimit(ctx, "buildx_buildkit_"+name+"0", n); err != nil {
		slog.Warn("capping a builder's processes", "builder", name, "err", err)
		return
	}
	cappedBuilders.Store(name, true)
}

// setPidsLimit sets a running container's PIDs limit to n.
var setPidsLimit = func(ctx context.Context, container string, n int64) error {
	return docker(ctx, io.Discard, "update", "--pids-limit", strconv.FormatInt(n, 10), container)
}

// nodePidMax is the least kernel.pid_max and kernel.threads-max every node is set to
// (NODE_PID_MAX, default 4194304, the most Linux allows; 0 leaves them be), so the
// containers' PIDs limits, not the node's, are what a fork bomb runs into: on a node
// left at the kernel's usual 32768, a few capped containers could use every PID.
func nodePidMax() int64 { return envCount("NODE_PID_MAX", 4<<20, 0) }

// Source archives unpack to at most SOURCE_MAX_SIZE in all (default 4gb), no file over
// SOURCE_MAX_FILE_SIZE (default 1gb), and at most SOURCE_MAX_FILES entries (default
// 100000).
func sourceMaxSize() int64     { return envBytes("SOURCE_MAX_SIZE", 4<<30) }
func sourceMaxFileSize() int64 { return envBytes("SOURCE_MAX_FILE_SIZE", 1<<30) }
func sourceMaxFiles() int64    { return envCount("SOURCE_MAX_FILES", 100_000, 1) }

// logFileMax is how much output a deploy, run or operation log keeps (LOG_FILE_MAX,
// default 50mb); the rest is dropped after a note saying so.
func logFileMax() int64 { return envBytes("LOG_FILE_MAX", 50<<20) }

// preDeployTimeout is how long a pre-deploy command may run before the deployment fails
// (PRE_DEPLOY_TIMEOUT, default 30m).
func preDeployTimeout() time.Duration { return envDuration("PRE_DEPLOY_TIMEOUT", 30*time.Minute) }

// runTimeout is how long a job run may take before it's stopped and failed
// (JOB_RUN_TIMEOUT, default 1h).
func runTimeout() time.Duration { return envDuration("JOB_RUN_TIMEOUT", time.Hour) }

// Shells (tarmac shell and the dashboard's terminal): at most SHELLS_PER_USER open per
// user (default 5), SHELLS_PER_WORKSPACE per workspace (default 20) and SHELLS_MAX on
// the API host (default 256, well below its pseudo-terminals: macOS has 511). An
// interactive one is closed after SHELL_IDLE_TIMEOUT with no input or output (default
// 1h), any one whose client reads nothing it's sent for as long, and every one after
// SHELL_MAX_DURATION (default 12h).
func shellsPerUser() int64      { return envCount("SHELLS_PER_USER", 5, 1) }
func shellsPerWorkspace() int64 { return envCount("SHELLS_PER_WORKSPACE", 20, 1) }
func shellsMax() int64          { return envCount("SHELLS_MAX", 256, 1) }

// commandsMax is how many commands without a terminal (tarmac shell -- cmd) may run
// at once on the API host (COMMANDS_MAX, default 1024): they hold no pseudo-terminal,
// so they're counted apart from shells, with the same per-user and workspace limits.
func commandsMax() int64              { return envCount("COMMANDS_MAX", 1024, 1) }
func shellIdleTimeout() time.Duration { return envDuration("SHELL_IDLE_TIMEOUT", time.Hour) }
func shellMaxDuration() time.Duration { return envDuration("SHELL_MAX_DURATION", 12*time.Hour) }

// Database tunnels (tarmac db connect, one per client connection): at most
// TUNNELS_PER_USER open per user (default 50), TUNNELS_PER_WORKSPACE per workspace
// (default 200) and TUNNELS_MAX on the API host (default 2000).
func tunnelsPerUser() int64      { return envCount("TUNNELS_PER_USER", 50, 1) }
func tunnelsPerWorkspace() int64 { return envCount("TUNNELS_PER_WORKSPACE", 200, 1) }
func tunnelsMax() int64          { return envCount("TUNNELS_MAX", 2000, 1) }

// A database tunnel is closed after TUNNEL_IDLE_TIMEOUT with nothing sent either way
// (default 1h), when its client reads nothing it's sent for as long, and after
// TUNNEL_MAX_DURATION (default 24h).
func tunnelIdleTimeout() time.Duration { return envDuration("TUNNEL_IDLE_TIMEOUT", time.Hour) }
func tunnelMaxDuration() time.Duration { return envDuration("TUNNEL_MAX_DURATION", 24*time.Hour) }

// App logs wait to be stored in a queue of at most LOG_QUEUE_LINES lines (default
// 20000), shared fairly between workspaces and, within each, between services. While
// it's more than half full, each service may add only LOG_LINES_PER_SECOND lines a
// second (default 1000, with bursts of up to five seconds' worth); its lines beyond
// that are dropped, with a note saying how many (logs_queue.go).
func logQueueLines() int64     { return envCount("LOG_QUEUE_LINES", 20_000, 100) }
func logLinesPerSecond() int64 { return envCount("LOG_LINES_PER_SECOND", 1000, 1) }

// logWorkspaceMax is how much deploy, run and operation log one workspace may keep on
// the API host (LOG_WORKSPACE_MAX, default 10gb): past it, the log sweep deletes its
// oldest (logfiles.go).
func logWorkspaceMax() int64 { return envBytes("LOG_WORKSPACE_MAX", 10<<30) }
