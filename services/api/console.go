// The console: a shell (or one command) inside a running app, worker or job (never a
// managed database: noShell). `tarmac shell` upgrades
// an HTTP request to a raw byte stream attached to `docker exec`; the dashboard runs
// single commands and shows their output.

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/creack/pty"
)

// Console settings: the shell started when no command is given (bash if the image has
// it), how long a single command may run and how much output it keeps, and the Upgrade
// protocol `tarmac shell` asks for.
const (
	defaultShell   = `command -v bash >/dev/null 2>&1 && exec bash || exec sh`
	execTimeout    = time.Minute
	maxExecOutput  = 1 << 20
	shellUpgradeID = "tarmac-shell"
)

// serviceContainer is the container a console attaches to: the first replica of the
// live deployment (?replica= picks another). A managed database has none (noShell).
func (s *server) serviceContainer(ctx context.Context, svc Service, replica int) (string, error) {
	if err := noShell(svc); err != nil {
		return "", err
	}
	if svc.Type == typeCron {
		return "", badRequestf("%s is a scheduled job; its runs exit when done. Use `tarmac run` to run it", svc.Name)
	}
	live, err := s.liveDeployment(ctx, svc.ID)
	if errors.Is(err, errNotFound) {
		return "", conflictf("%s has nothing live to attach to", svc.Name)
	}
	if err != nil {
		return "", err
	}
	if replica < 0 || replica >= len(live.Instances) {
		return "", badRequestf("%s has %d replica(s); pick 0 to %d", svc.Name, len(live.Instances), len(live.Instances)-1)
	}
	return live.Instances[replica].Container, nil
}

// noShell refuses a managed database: inside its container, the engine's admin access
// is a step away. Its data is reached as the app account, with `tarmac db connect`.
// Shells, the dashboard's terminal and console commands all go through here; the
// platform's own commands in engine containers don't.
func noShell(svc Service) error {
	if svc.engineBacked() {
		return badRequestf("%s is a managed database and has no shell; use `tarmac db connect %s`", svc.Name, svc.Name)
	}
	return nil
}

// handleShell attaches to `docker exec` in the service. ?cmd= runs a command instead of a
// shell. With ?tty=1 it allocates a pseudo-terminal of ?rows= by ?cols= and forwards
// input; without, it runs the command with no input, for scripts.
func (s *server) handleShell(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), shellUpgradeID) {
		writeErr(w, badRequestf("this endpoint needs `Upgrade: %s`; use `tarmac shell`", shellUpgradeID))
		return
	}
	svc, err := s.pathService(r)
	var container string
	if err == nil {
		replica, _ := strconv.Atoi(r.URL.Query().Get("replica"))
		container, err = s.serviceContainer(r.Context(), svc, replica)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	command := r.URL.Query().Get("cmd")
	if err := checkCommand(command); err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "command", commandName(command))
	if command == "" {
		command = defaultShell
	}
	// One place per user and workspace (shells.open for one on a terminal, which the host
	// has few of; commands.open for a plain command), and a long-lived connection
	// watched for revocation (openLive).
	tty := r.URL.Query().Get("tty") == "1"
	limits := commands
	if tty {
		limits = shells
	}
	release, err := limits.open(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	defer release()
	_, live, releaseLive, err := s.openLive(r.Context(), liveShell, roleDeveloper)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer releaseLive()

	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeErr(w, err)
		return
	}
	fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\nConnection: Upgrade\r\n\r\n", shellUpgradeID)

	// A command without a terminal (a script, a migration) may print nothing for long
	// stretches, so only an interactive shell ends when idle.
	ss := newShellSessionIn(live, tty)
	cmd := runner.ExecCommand(ss.ctx, container, []string{"sh", "-c", command}, ExecOpts{Stdin: true, TTY: tty})
	rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
	cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
	serveShell(ss, cmd, conn, buf.Reader, tty, rows, cols)
}

// shellNoteTimeout is how long the note saying why a shell ended may take to send; a
// client that isn't reading doesn't get it.
const shellNoteTimeout = 5 * time.Second

// serveShell runs cmd, made with ss.ctx, connected to the hijacked conn (with input
// already buffered at hijack), on a terminal of rows by cols if tty, until it's done;
// then conn is closed. The shell, its docker exec and the connection all end together:
// when the client goes or stops reading for the session's idle time, when the command
// exits, when the session times out, or when the caller's access is revoked. Cancelling
// ss.ctx is the one thing that kills the docker exec; it's reaped before this returns.
func serveShell(ss *shellSession, cmd *exec.Cmd, conn net.Conn, buffered *bufio.Reader, tty bool, rows, cols int) {
	cmd.WaitDelay = shellNoteTimeout // never wait on output nobody can take
	closed := make(chan struct{})
	go func() {
		<-ss.ctx.Done()
		if note := ss.endNote(); note != "" {
			conn.SetWriteDeadline(time.Now().Add(shellNoteTimeout))
			fmt.Fprintf(conn, "\r\n[tarmac] %s\r\n", note)
		}
		conn.Close()
		close(closed)
	}()
	defer func() { ss.end(); <-closed }()
	out := ss.clientWriter(conn)
	if tty {
		runShellTTY(ss, cmd, out, conn, buffered, rows, cols)
		return
	}
	go func() { // the command has no input: the client only ever closes
		io.Copy(io.Discard, conn)
		ss.end()
	}()
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil && ss.ctx.Err() == nil {
		fmt.Fprintf(out, "\r\n[tarmac] %s\r\n", shellError(err))
	}
}

// runShellTTY runs cmd on a pseudo-terminal of rows by cols (at least 24 by 80), its
// output going to out and its input read from conn (after what was buffered at hijack),
// until the shell exits or the session ends; then it reaps the shell's docker exec
// (killed by the session ending) and closes the terminal.
func runShellTTY(ss *shellSession, cmd *exec.Cmd, out io.Writer, conn net.Conn, buffered *bufio.Reader, rows, cols int) {
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: uint16(max(rows, 24)), Cols: uint16(max(cols, 80))})
	if err != nil {
		fmt.Fprintf(out, "[tarmac] %s\r\n", platformFault("starting a shell: "+err.Error()))
		return
	}
	stop := context.AfterFunc(ss.ctx, func() { f.Close() }) // unblocks the output copy
	defer stop()
	go func() {
		copyInput(activeWriter{f, ss}, buffered, conn)
		ss.end() // the client went
	}()
	io.Copy(out, f)
	ss.end() // the shell exited
	cmd.Wait()
	f.Close()
}

// checkCommand refuses a console command with a NUL byte: no shell command can hold
// one, and the platform's own markers start with one (engines.ExecEnv).
func checkCommand(command string) error {
	if strings.ContainsRune(command, 0) {
		return badRequestf("commands can't contain NUL characters")
	}
	return nil
}

// copyInput forwards the client's keystrokes, including any already buffered at hijack.
func copyInput(dst io.Writer, buffered *bufio.Reader, conn net.Conn) {
	if n := buffered.Buffered(); n > 0 {
		b, _ := buffered.Peek(n)
		dst.Write(b)
	}
	io.Copy(dst, conn)
}

// execCommand runs one command in a service and returns its combined output.
func (s *server) execCommand(ctx context.Context, svc Service, command string) (string, int, error) {
	if err := checkCommand(command); err != nil {
		return "", 0, err
	}
	container, err := s.serviceContainer(ctx, svc, 0)
	if err != nil {
		return "", 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	out, err := runner.ExecCommand(ctx, container, []string{"sh", "-c", command}, ExecOpts{}).CombinedOutput()
	if len(out) > maxExecOutput {
		out = append(out[:maxExecOutput], "\n[output truncated]"...)
	}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		return string(out), exit.ExitCode(), nil
	case ctx.Err() != nil:
		return string(out), -1, fmt.Errorf("timed out after %s", execTimeout)
	}
	if err != nil {
		return string(out), 0, errors.New(platformFault("running a console command: " + err.Error()))
	}
	return string(out), 0, nil
}

// shellError is how a finished shell's error reads in the user's terminal: the
// command's own exit status, or the plain platform message for anything else.
func shellError(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return err.Error()
	}
	return platformFault("running a shell: " + err.Error())
}

// handleCA serves the edge router's local CA certificate, for trusting its HTTPS.
func (s *server) handleCA(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/x-pem-file")
	http.ServeFile(w, r, s.caFile)
}

// guard only answers requests addressed to localhost, the dashboard's host or, over
// HTTPS, a name in DASHBOARD_HOSTS (e.g. tarmac.local, which the edge router forwards
// here from the local network), which defeats DNS rebinding, and refuses cross-origin
// requests that change things (CSRF), apps under the dashboard's own name included.
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !servedRequest(r) {
			http.Error(w, "tarmac: this address isn't served here", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if origin := r.Header.Get("Origin"); origin != "" {
				if u, err := url.Parse(origin); err != nil || u.Host != r.Host {
					http.Error(w, "tarmac API: cross-site request refused", http.StatusForbidden)
					return
				}
			}
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				http.Error(w, "tarmac API: cross-site request refused", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
