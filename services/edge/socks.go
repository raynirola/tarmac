// A minimal SOCKS5 client (no authentication, CONNECT only): how the edge reaches apps
// on remote nodes, through the control plane's SSH tunnel (EDGE_SOCKS). The same as the
// API's services/api/socks.go.

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// socksDial connects to target (host:port) through the SOCKS5 proxy at proxy.
// ctx's deadline, if any, bounds the handshake; the returned connection has none.
func socksDial(ctx context.Context, proxy, target string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", proxy)
	if err != nil {
		return nil, fmt.Errorf("SOCKS proxy %s: %w", proxy, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	fail := func(err error) (net.Conn, error) { conn.Close(); return nil, err }
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil { // version 5, one method: no auth
		return fail(err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return fail(err)
	}
	if reply[0] != 5 || reply[1] != 0 {
		return fail(errors.New("SOCKS proxy refused the no-auth method"))
	}
	req := []byte{5, 1, 0} // CONNECT
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		req = append(append(req, 1), ip.To4()...)
	} else {
		req = append(append(req, 3, byte(len(host))), host...)
	}
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := conn.Write(req); err != nil {
		return fail(err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return fail(err)
	}
	if head[1] != 0 {
		return fail(fmt.Errorf("SOCKS proxy couldn't connect to %s (code %d)", target, head[1]))
	}
	skip := map[byte]int{1: 4, 4: 16}[head[3]]
	if head[3] == 3 {
		l := make([]byte, 1)
		if _, err := io.ReadFull(conn, l); err != nil {
			return fail(err)
		}
		skip = int(l[0])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(skip+2)); err != nil { // bound address and port
		return fail(err)
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}
