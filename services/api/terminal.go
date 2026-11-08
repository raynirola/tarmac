// The dashboard's terminal: an interactive shell inside an app, worker or job (never a
// managed database: noShell), over a WebSocket.
// Binary messages carry keystrokes in and terminal output out; a text message
// {"cols": n, "rows": n} resizes the pseudo-terminal. (tarmac shell is the CLI's.)

package main

import (
	"cmp"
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
	_, live, releaseLive, err := s.openLive(r.Context(), liveShell, roleDeveloper)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer releaseLive()
	conn, err := websocket.Accept(w, r, nil) // same origin only
	if err != nil {
		return
	}
	release, err := shells.open(r.Context())
	if err != nil {
		conn.Close(websocket.StatusTryAgainLater, err.Error())
		return
	}
	defer release()
	conn.SetReadLimit(1 << 20) // a large paste
	if p, ok := principalFrom(r.Context()); ok {
		s.auditAs(r, p.User, p.Workspace.ID, "service.terminal", svc.Name, http.StatusSwitchingProtocols, map[string]any{"container": container})
	}
	runTerminal(live, conn, container)
}

// runTerminal runs a shell in container on a pseudo-terminal and connects it to conn
// until the shell exits, conn closes, the session times out or live (its long-lived
// connection context) closes because the caller's access was revoked; then the shell's
// docker exec is killed and reaped, and conn is closed saying why (status 1008 with the
// reason when access was revoked).
func runTerminal(live context.Context, conn *websocket.Conn, container string) {
	ss := newShellSessionIn(live, true)
	defer ss.end()
	cmd := runner.ExecCommand(ss.ctx, container, []string{"sh", "-c", defaultShell}, ExecOpts{TTY: true})
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		slog.Warn("opening a terminal", "container", container, "err", err)
		conn.Close(websocket.StatusInternalError, "couldn't open a shell; try again in a moment")
		return
	}
	defer f.Close()
	context.AfterFunc(ss.ctx, func() {
		status := websocket.StatusNormalClosure
		if ss.revoked() {
			status = websocket.StatusPolicyViolation
		}
		conn.Close(status, cmp.Or(ss.endNote(), "the shell exited"))
	})
	go func() { // output, until the shell exits
		sendTerminalOutput(conn, f, ss)
		ss.end()
	}()
	readTerminalInput(conn, f, ss)
	ss.end()
	cmd.Wait()
}

// readTerminalInput forwards keystrokes and resizes from conn to the terminal f until
// either fails.
func readTerminalInput(conn *websocket.Conn, f *os.File, ss *shellSession) {
	for {
		typ, data, err := conn.Read(context.Background()) // conn closes when the session ends
		if err != nil {
			return
		}
		ss.touch()
		if typ == websocket.MessageText {
			var size struct{ Cols, Rows int }
			if json.Unmarshal(data, &size) == nil && size.Cols > 0 && size.Rows > 0 {
				pty.Setsize(f, &pty.Winsize{Rows: uint16(min(size.Rows, 500)), Cols: uint16(min(size.Cols, 1000))})
			}
			continue
		}
		if _, err := f.Write(data); err != nil {
			return
		}
	}
}

// sendTerminalOutput copies the shell's output from f to conn as binary messages until
// either fails.
func sendTerminalOutput(conn *websocket.Conn, f *os.File, ss *shellSession) {
	buf := make([]byte, 32<<10)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			ss.touch()
			if conn.Write(context.Background(), websocket.MessageBinary, buf[:n]) != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
