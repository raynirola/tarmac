// tarmac db connect: a local port that tunnels to a database through the API (POST .../tunnel),
// so it's reachable from this machine wherever it runs, with no public port. It opens
// the database's client (psql, mysql, redis-cli), or with --tunnel stays open for GUI
// clients like TablePlus or DBeaver.

package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
)

// dbConnect opens a local port (port, or any free one for 0) that tunnels to
// database t, then runs the engine's client on it, as the app account. With
// tunnelOnly, or for an engine without a client, it prints the URL and blocks until
// Ctrl-C.
func dbConnect(t target, tunnelOnly bool, port int) error {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("listening on port %d: %w (pick another with --port)", port, err)
	}
	defer ln.Close()
	port = ln.Addr().(*net.TCPAddr).Port
	var info connectionInfo
	if err := getJSON(t.servicePath()+"/connection?"+url.Values{"port": {strconv.Itoa(port)}}.Encode(), &info); err != nil {
		return err
	}
	go serveTunnel(t, ln)

	client := databaseClient(info.Engine, info.URL)
	if tunnelOnly || client == nil {
		fmt.Printf("%s is reachable on 127.0.0.1:%d. Connect to:\n\n  %s\n\nCtrl-C closes it.\n", t.Service, port, info.URL)
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt)
		<-stop
		return nil
	}
	if _, err := exec.LookPath(client[0]); err != nil && info.Engine == "valkey" {
		client[0] = "redis-cli" // speaks to Valkey just as well
	}
	if _, err := exec.LookPath(client[0]); err != nil {
		return fmt.Errorf("%s isn't installed; use --tunnel and connect to the URL it prints", client[0])
	}
	signal.Ignore(os.Interrupt) // Ctrl-C is the client's, e.g. to cancel a query
	cmd := exec.Command(client[0], client[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// connectionInfo is how to reach a database through a local tunnel port, as the
// API reports it.
type connectionInfo struct{ URL, Engine string }

// serveTunnel carries each connection ln accepts to database t, until ln is closed.
func serveTunnel(t target, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go tunnelConn(t, c)
	}
}

// databaseClient is the command that opens an engine's own client on a URL, if it has one.
func databaseClient(engine, raw string) []string {
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	switch engine {
	case "postgres":
		return []string{"psql", raw}
	case "mysql":
		pass, _ := u.User.Password()
		return []string{"mysql", "--host", u.Hostname(), "--port", u.Port(), "--user", u.User.Username(), "--password=" + pass, u.Path[1:]}
	case "mongodb":
		return []string{"mongosh", raw}
	case "valkey":
		return []string{"valkey-cli", "-u", raw}
	case "redis":
		return []string{"redis-cli", "-u", raw}
	}
	return nil
}

// tunnelConn carries one local connection to the database.
func tunnelConn(t target, local net.Conn) {
	defer local.Close()
	req, err := http.NewRequest(http.MethodPost, apiURL+t.servicePath()+"/tunnel", nil)
	if err != nil {
		return
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tarmac-tunnel")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "couldn't connect to %s: %v\n", t.Service, err)
		return
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		fmt.Fprintf(os.Stderr, "couldn't connect to %s: %v\n", t.Service, decode(resp, nil))
		return
	}
	remote, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		fmt.Fprintf(os.Stderr, "couldn't connect to %s; try again in a moment\n", t.Service)
		return
	}
	defer remote.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(remote, local); done <- struct{}{} }()
	go func() { io.Copy(local, remote); done <- struct{}{} }()
	<-done
}
