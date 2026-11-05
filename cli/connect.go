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
	"strings"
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
		// Each is one shell string (tarmac shell joins its arguments with spaces) that puts
		// the password in the client's environment and execs it, so the password is gone
		// from the process list the moment the client starts.
		inside := map[string]string{"postgres": "exec psql -U " + shq(info.User) + " -d " + shq(info.Database)}
		if u, err := url.Parse(info.URL); err == nil {
			pass, _ := u.User.Password() // from the URL: containers' own variables predate rotations
			switch info.Engine {
			case "redis", "valkey":
				inside[info.Engine] = "REDISCLI_AUTH=" + shq(pass) + " VALKEYCLI_AUTH=" + shq(pass) + " exec " + info.Engine + "-cli"
			case "mongodb":
				inside["mongodb"] = "TARMAC_MONGO_PASSWORD=" + shq(pass) + " exec mongosh " + shq("mongodb://localhost/"+info.Database) +
					" --eval " + shq(fmt.Sprintf("db.getSiblingDB('admin').auth(%q, process.env.TARMAC_MONGO_PASSWORD)", info.User)) + " --shell"
			case "mysql":
				inside["mysql"] = "MYSQL_PWD=" + shq(pass) + " exec mysql -u " + shq(info.User) + " " + shq(info.Database)
			}
		}
		if cmd, ok := inside[info.Engine]; ok {
			fmt.Fprintf(os.Stderr, "%s isn't installed here; using the database's own.\n", client[0])
			return shell([]string{"-p", t.Project, "-e", t.Environment, "-s", t.Service, "--", cmd})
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

// shq quotes s for a POSIX shell.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
