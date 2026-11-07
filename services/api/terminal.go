// The dashboard's terminal: an interactive shell inside a service, over a WebSocket.
// Binary messages carry keystrokes in and terminal output out; a text message
// {"cols": n, "rows": n} resizes the pseudo-terminal. (tarmac shell is the CLI's.)

package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strconv"

	"github.com/coder/websocket"
	"github.com/creack/pty"
)

// handleTerminal opens a shell in one of a service's containers (?replica=, default the
// first) over a WebSocket, until either side ends it. It needs a developer, and is
// audited.
func (s *server) handleTerminal(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleDeveloper); err != nil {
		writeErr(w, err)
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
	conn, err := websocket.Accept(w, r, nil) // same origin only
	if err != nil {
		return
	}
	conn.SetReadLimit(1 << 20) // a large paste
	if p, ok := principalFrom(r.Context()); ok {
		s.auditAs(r, p.User, p.Workspace.ID, "service.terminal", svc.Name, http.StatusSwitchingProtocols, map[string]any{"container": container})
	}
	runTerminal(conn, container)
}

// runTerminal runs a shell in container on a pseudo-terminal and connects it to conn
// until the shell exits or conn closes; then the shell is killed and reaped.
func runTerminal(conn *websocket.Conn, container string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := runner.ExecCommand(ctx, container, []string{"sh", "-c", defaultShell}, ExecOpts{TTY: true})
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		slog.Warn("opening a terminal", "container", container, "err", err)
		conn.Close(websocket.StatusInternalError, "couldn't open a shell; try again in a moment")
		return
	}
	defer f.Close()
	go func() { // output, until the shell exits
		sendTerminalOutput(ctx, conn, f)
		cancel()
	}()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		if typ == websocket.MessageText {
			var size struct{ Cols, Rows int }
			if json.Unmarshal(data, &size) == nil && size.Cols > 0 && size.Rows > 0 {
				pty.Setsize(f, &pty.Winsize{Rows: uint16(min(size.Rows, 500)), Cols: uint16(min(size.Cols, 1000))})
			}
			continue
		}
		if _, err := f.Write(data); err != nil {
			break
		}
	}
	if cmd.Process != nil {
		cmd.Process.Kill()
	}
	cmd.Wait()
}

// sendTerminalOutput copies the shell's output from f to conn as binary messages until
// either fails, then closes conn.
func sendTerminalOutput(ctx context.Context, conn *websocket.Conn, f *os.File) {
	buf := make([]byte, 32<<10)
	for {
		n, err := f.Read(buf)
		if n > 0 && conn.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
			break
		}
		if err != nil {
			break
		}
	}
	conn.Close(websocket.StatusNormalClosure, "the shell exited")
}
