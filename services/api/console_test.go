// Tests for how a `tarmac shell` session is wired to its connection (console.go): it
// ends, its command is killed and its place is freed when the client goes, when the
// client stops reading, and when an interactive shell is idle, and a quiet command
// without a terminal isn't ended for being idle. A local sh stands in for docker exec,
// and net.Pipe for the hijacked connection: its writes block until the other end reads.

package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// shellRun is a session of a local command served over a pipe, holding a place in its
// own shell limits as handleShell does.
type shellRun struct {
	client net.Conn
	limits *shellLimits
	done   chan struct{}
}

// startShell serves command (a local sh script) in a new session, with a terminal if
// tty.
func startShell(t *testing.T, command string, tty bool) *shellRun {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	one := func() int64 { return 1 }
	r := &shellRun{limits: newShellLimits("shells", one, one, one), done: make(chan struct{})}
	release, err := r.limits.take("u", "w")
	if err != nil {
		t.Fatal(err)
	}
	server, client := net.Pipe()
	r.client = client
	ss := newShellSessionIn(context.Background(), tty)
	cmd := exec.CommandContext(ss.ctx, "sh", "-c", command)
	go func() {
		defer close(r.done)
		defer release()
		serveShell(ss, cmd, server, bufio.NewReader(strings.NewReader("")), tty, 24, 80)
	}()
	t.Cleanup(func() { client.Close() })
	return r
}

// wait waits up to d for the session to end and its place to be freed.
func (r *shellRun) wait(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(d):
		t.Fatalf("the session didn't end within %s", d)
	}
	if r.limits.total != 0 {
		t.Errorf("%d places still taken", r.limits.total)
	}
}

// TestShellClientGoes checks a session ends when its client closes the connection.
// The command execs sleep so that, like docker exec, it is one process: a sh that forks
// it (dash, on Linux) leaves sleep holding the output when sh is killed, and the
// session then waits out WaitDelay (shellNoteTimeout) instead of ending.
func TestShellClientGoes(t *testing.T) {
	r := startShell(t, "exec sleep 30", false)
	time.Sleep(100 * time.Millisecond)
	r.client.Close()
	r.wait(t, 5*time.Second)
}

// TestShellClientStopsReading checks a session whose client stops reading (a suspended
// tarmac shell) ends after the idle time, with or without a terminal, rather than
// hanging in a write forever.
func TestShellClientStopsReading(t *testing.T) {
	t.Setenv("SHELL_IDLE_TIMEOUT", "500ms")
	for _, tty := range []bool{false, true} {
		r := startShell(t, "yes", tty)
		r.wait(t, 10*time.Second)
	}
}

// TestShellIdle checks an interactive shell with no activity is closed with a note
// saying why.
func TestShellIdle(t *testing.T) {
	t.Setenv("SHELL_IDLE_TIMEOUT", "1s")
	r := startShell(t, "sleep 30", true)
	out, _ := io.ReadAll(r.client)
	r.wait(t, 5*time.Second)
	if !strings.Contains(string(out), "[tarmac] closed after 1s without activity") {
		t.Errorf("output: %q", out)
	}
}

// TestShellQuietCommand checks a command without a terminal isn't ended for printing
// nothing for longer than the idle time.
func TestShellQuietCommand(t *testing.T) {
	t.Setenv("SHELL_IDLE_TIMEOUT", "1s")
	r := startShell(t, "sleep 2; echo done", false)
	out, _ := io.ReadAll(r.client)
	r.wait(t, 5*time.Second)
	if !strings.Contains(string(out), "done") {
		t.Errorf("output: %q", out)
	}
}
