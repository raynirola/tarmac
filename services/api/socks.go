// A minimal SOCKS5 client (no authentication, CONNECT only): how the platform reaches
// apps' ports on remote nodes, through the SSH tunnel's dynamic forward (tunnel.go,
// nodeDialer in nodes_network.go).

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"time"
)

// socksDial connects to target (host:port) through the SOCKS5 proxy at proxy, within
// ctx's deadline if it has one, and returns the connection with no deadline set.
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
		slog.Warn("dialing the SOCKS proxy", "proxy", proxy, "target", target, "err", err)
		return nil, errors.New("couldn't connect; try again in a moment")
	}
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	if err := socksConnect(conn, target, host, port); err != nil {
		conn.Close()
		slog.Warn("connecting through the SOCKS proxy", "proxy", proxy, "target", target, "err", err)
		return nil, errors.New("couldn't connect; try again in a moment")
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// socksConnect negotiates no authentication with the proxy on conn and has it connect to
// host:port (target, for errors), reading its whole reply.
func socksConnect(conn net.Conn, target, host string, port int) error {
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil { // version 5, one method: no auth
		return err
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return err
	}
	if reply[0] != 5 || reply[1] != 0 {
		return errors.New("SOCKS proxy refused the no-auth method")
	}
	req := []byte{5, 1, 0} // CONNECT
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		req = append(append(req, 1), ip.To4()...)
	} else {
		req = append(append(req, 3, byte(len(host))), host...)
	}
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := conn.Write(req); err != nil {
		return err
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return err
	}
	if head[1] != 0 {
		return fmt.Errorf("SOCKS proxy couldn't connect to %s (code %d)", target, head[1])
	}
	skip := map[byte]int{1: 4, 4: 16}[head[3]]
	if head[3] == 3 {
		l := make([]byte, 1)
		if _, err := io.ReadFull(conn, l); err != nil {
			return err
		}
		skip = int(l[0])
	}
	_, err := io.CopyN(io.Discard, conn, int64(skip+2)) // bound address and port
	return err
}
