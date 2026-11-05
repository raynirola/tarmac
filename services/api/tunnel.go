package main

// The SSH tunnel to remote nodes: one connection, supervised (restarted with backoff),
// carrying
//
//   - each node's Docker socket, forwarded to var/nodes/<node>.sock (their DOCKER_HOST);
//   - a SOCKS proxy (nodes.json "socks") through which the edge router and health checks
//     reach apps' ports on the nodes;
//   - object storage for the nodes: a reverse forward to it, which socat on the SSH host
//     relays to the nodes' network ("relay"), for databases' point-in-time archives.
//
// In production the nodes would sit on a private network with the control plane, and
// none of this would be needed; it's what makes a home lab of two Macs work.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func (s *server) runTunnel() {
	remote := fleet.remoteNodes()
	if len(remote) == 0 {
		return
	}
	cfg := fleet.cfg
	args := []string{"-N", "-o", "ExitOnForwardFailure=yes", "-o", "StreamLocalBindUnlink=yes",
		"-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3"}
	if cfg.SSH.Config != "" {
		args = append(args, "-F", cfg.SSH.Config)
	}
	for _, n := range remote {
		local := n.dockerHost[len("unix://"):]
		os.MkdirAll(filepath.Dir(local), 0o700)
		os.Remove(local)
		args = append(args, "-L", local+":"+n.Socket)
	}
	if cfg.Socks != "" {
		args = append(args, "-D", cfg.Socks)
	}
	relay := ""
	if cfg.Relay.Listen != "" {
		// The reverse forward listens on the SSH host's loopback; socat relays from the nodes' network.
		args = append(args, "-R", "127.0.0.1:18334:"+env("S3_TUNNEL_TARGET", "localhost:8333"))
		if cfg.Relay.Registry != "" { // the image registry, the same way (runtime.go)
			args = append(args, "-R", "127.0.0.1:15051:"+env("REGISTRY_URL", "localhost:5050"))
		}
		socat := cfg.Relay.Socat
		if socat == "" {
			socat = "socat"
		}
		// A relay left from an earlier connection would hold the port: stop it first (the
		// [x] keeps pkill from matching its own command line). -tt gives the relay a
		// terminal, so it's hung up on when this connection drops.
		port := portOf(cfg.Relay.Listen)
		relay = fmt.Sprintf("pkill -f 'TCP-LISTEN:[%s]%s,bind=%s'; exec %s TCP-LISTEN:%s,bind=%s,fork,reuseaddr TCP:127.0.0.1:18334",
			port[:1], port[1:], hostOf(cfg.Relay.Listen), socat, port, hostOf(cfg.Relay.Listen))
		if r := cfg.Relay.Registry; r != "" { // a second relay, beside it, ended with the connection too
			rp := portOf(r)
			relay = fmt.Sprintf("pkill -f 'TCP-LISTEN:[%s]%s,bind=%s'; %s TCP-LISTEN:%s,bind=%s,fork,reuseaddr TCP:127.0.0.1:15051 & ",
				rp[:1], rp[1:], hostOf(r), socat, rp, hostOf(r)) + relay
		}
		args = append([]string{"-tt"}, args[1:]...) // a remote command instead of -N
	}
	args = append(args, cfg.SSH.Host)
	if relay != "" {
		args = append(args, relay)
	}

	// An ssh left by an API that died (its child outlives it) holds the forwards and the
	// SOCKS port, so ours could never connect. We hold the instance lock (failsafe.go), so
	// any tunnel to these sockets is a stale one.
	killStaleTunnels(remote[0].dockerHost[len("unix://"):])

	backoff := 2 * time.Second
	for {
		started := time.Now()
		cmd := exec.Command("ssh", args...)
		var stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = io.Discard, &stderr
		slog.Info("connecting to the nodes", "host", cfg.SSH.Host, "nodes", len(remote))
		err := cmd.Start()
		if err == nil {
			s.tunnelPID.Store(int64(cmd.Process.Pid))
			go func() { // once the forwards are up, find out what runs where
				time.Sleep(3 * time.Second)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				fleet.refresh(ctx)
				cancel()
			}()
			err = cmd.Wait()
		}
		for _, n := range remote {
			n.up.Store(false)
		}
		if strings.Contains(stderr.String(), "forwarding") || strings.Contains(stderr.String(), "Address already in use") {
			killStaleTunnels(remote[0].dockerHost[len("unix://"):]) // something took the ports since
		}
		slog.Warn("the tunnel to the nodes closed; reconnecting", "err", err, "ssh", lastLine(stderr.String()), "retry_in", backoff)
		tunnelDrops.Lock()
		tunnelDrops.at = append(tunnelDrops.at, time.Now())
		tunnelDrops.Unlock()
		if time.Since(started) > time.Minute {
			backoff = 2 * time.Second // it was up for a while: retry quickly
		}
		time.Sleep(backoff)
		backoff = min(backoff*2, 30*time.Second)
	}
}

// tunnelDrops are when the tunnel closed, for the platform checks.
var tunnelDrops struct {
	sync.Mutex
	at []time.Time
}

func tunnelDropsSince(d time.Duration) int {
	tunnelDrops.Lock()
	defer tunnelDrops.Unlock()
	n := 0
	for i := len(tunnelDrops.at) - 1; i >= 0 && time.Since(tunnelDrops.at[i]) < d; i-- {
		n++
	}
	if len(tunnelDrops.at) > 100 {
		tunnelDrops.at = tunnelDrops.at[len(tunnelDrops.at)-100:]
	}
	return n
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

// killStaleTunnels stops ssh processes forwarding to this platform's node sockets.
func killStaleTunnels(sock string) {
	out, err := exec.Command("pgrep", "-f", "ssh .*-L "+regexp.QuoteMeta(sock)+":").Output()
	if err != nil {
		return // none
	}
	for _, f := range strings.Fields(string(out)) {
		if pid, err := strconv.Atoi(f); err == nil && pid != os.Getpid() {
			slog.Warn("stopping a stale tunnel left by an earlier API", "pid", pid)
			syscall.Kill(pid, syscall.SIGTERM)
		}
	}
	time.Sleep(500 * time.Millisecond)
}

// stopTunnel ends our ssh when the API exits, so it isn't left holding the ports.
func (s *server) stopTunnel() {
	if pid := s.tunnelPID.Load(); pid > 0 {
		syscall.Kill(int(pid), syscall.SIGTERM)
	}
}

func hostOf(addr string) string { h, _, _ := net.SplitHostPort(addr); return h }
func portOf(addr string) string { _, p, _ := net.SplitHostPort(addr); return p }
