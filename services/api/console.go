// The console: a shell (or one command) inside a running service. `tarmac shell` upgrades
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

// serviceContainer is the container a console attaches to: an engine's, or the first
// replica of the live deployment (?replica= picks another).
func (s *server) serviceContainer(ctx context.Context, svc Service, replica int) (string, error) {
	if svc.engineBacked() {
		if svc.Container == "" {
			return "", conflictf("%s isn't running yet", svc.Name)
		}
		return svc.Container, nil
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
	auditNote(r.Context(), "command", command)
	if command == "" {
		command = defaultShell
	}
	tty := r.URL.Query().Get("tty") == "1"
	cmd := runner.ExecCommand(context.Background(), container, []string{"sh", "-c", command}, ExecOpts{Stdin: true, TTY: tty})

	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeErr(w, err)
		return
	}
	defer conn.Close()
	fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\nConnection: Upgrade\r\n\r\n", shellUpgradeID)

	if !tty {
		cmd.Stdout, cmd.Stderr = conn, conn
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(conn, "\r\n[tarmac] %s\r\n", shellError(err))
		}
		return
	}
	rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
	cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: uint16(max(rows, 24)), Cols: uint16(max(cols, 80))})
	if err != nil {
		fmt.Fprintf(conn, "[tarmac] %s\r\n", platformFault("starting a shell: "+err.Error()))
		return
	}
	defer f.Close()
	go copyInput(f, buf.Reader, conn)
	io.Copy(conn, f)
	cmd.Wait()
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

// guard only answers requests addressed to localhost or to a name in DASHBOARD_HOSTS
// (e.g. tarmac.local, which the edge router forwards here from the local network), which
// defeats DNS rebinding, and refuses cross-site requests that change things (CSRF).
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if host := requestHost(r); host != "localhost" && host != "127.0.0.1" && host != "::1" && !dashboardHosts[host] {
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
