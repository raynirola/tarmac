package main

// tarmac db connect: a local port that tunnels to a database through the API (POST .../tunnel),
// so it's reachable from this machine wherever it runs, with no public port. It opens
// the database's client (psql, mysql, redis-cli), or with --tunnel stays open for GUI
// clients like TablePlus or DBeaver.

import (
	"errors"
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

func dbConnect(t target, tunnelOnly bool, port int) error {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("listening on port %d: %w (pick another with --port)", port, err)
	}
	defer ln.Close()
	port = ln.Addr().(*net.TCPAddr).Port
	var info struct{ URL, Engine, User, Database string }
	if err := getJSON(t.servicePath()+"/connection?"+url.Values{"port": {strconv.Itoa(port)}}.Encode(), &info); err != nil {
		return err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go tunnelConn(t, c)
		}
	}()

	client := databaseClient(info.Engine, info.URL)
	if tunnelOnly || client == nil {
		fmt.Printf("Tunnel to %s open on 127.0.0.1:%d. Connect to:\n\n  %s\n\nCtrl-C closes it.\n", t.Service, port, info.URL)
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt)
		<-stop
		return nil
	}
	if _, err := exec.LookPath(client[0]); err != nil && info.Engine == "valkey" {
		client[0] = "redis-cli" // speaks to Valkey just as well
	}
	if _, err := exec.LookPath(client[0]); err != nil {
		// No client here: run the database's own, inside its container.
		inside := map[string][]string{"postgres": {"psql", "-U", info.User, "-d", info.Database}}
		if u, err := url.Parse(info.URL); err == nil && (info.Engine == "redis" || info.Engine == "valkey") {
			pass, _ := u.User.Password()
			inside[info.Engine] = []string{info.Engine + "-cli", "--no-auth-warning", "-a", pass}
		} else if err == nil && info.Engine == "mongodb" {
			pass, _ := u.User.Password()
			inside["mongodb"] = []string{"mongosh", "--username", info.User, "--password", pass, "--authenticationDatabase", "admin", info.Database}
		} else if err == nil && info.Engine == "mysql" {
			pass, _ := u.User.Password() // from the URL: the container's MYSQL_PASSWORD predates rotations
			inside["mysql"] = []string{"sh", "-c", `MYSQL_PWD="$1" exec mysql -u "$2" "$3"`, "sh", pass, info.User, info.Database}
		}
		if cmd, ok := inside[info.Engine]; ok {
			fmt.Fprintf(os.Stderr, "%s isn't installed here; using the database's own.\n", client[0])
			return shell(append([]string{"-p", t.Project, "-e", t.Environment, "-s", t.Service, "--"}, cmd...))
		}
		return fmt.Errorf("%s isn't installed; use --tunnel and connect to the URL it prints", client[0])
	}
	signal.Ignore(os.Interrupt) // Ctrl-C is the client's, e.g. to cancel a query
	cmd := exec.Command(client[0], client[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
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
		fmt.Fprintln(os.Stderr, "tunnel:", err)
		return
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		fmt.Fprintln(os.Stderr, "tunnel:", decode(resp, nil))
		return
	}
	remote, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		fmt.Fprintln(os.Stderr, "tunnel:", errors.New("the API didn't open a stream"))
		return
	}
	defer remote.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(remote, local); done <- struct{}{} }()
	go func() { io.Copy(local, remote); done <- struct{}{} }()
	<-done
}
