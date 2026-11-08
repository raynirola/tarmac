// tarmac db connect: a local port that tunnels to a database through the API (POST .../tunnel),
// so it's reachable from this machine wherever it runs, with no public port. It opens
// the database's client (psql, mysql, mongosh, redis-cli; never with the password on its
// command line), or with --tunnel stays open for GUI clients like TablePlus or DBeaver.

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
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

	client, ok := databaseClient(info.Engine, info.URL)
	if tunnelOnly || !ok {
		fmt.Printf("%s is reachable on 127.0.0.1:%d. Connect to:\n\n  %s\n\nCtrl-C closes it.\n", t.Service, port, info.URL)
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt)
		<-stop
		return nil
	}
	if _, err := exec.LookPath(client.argv[0]); err != nil && info.Engine == "valkey" {
		client.argv[0] = "redis-cli" // speaks to Valkey just as well
	}
	if _, err := exec.LookPath(client.argv[0]); err != nil {
		return fmt.Errorf("%s isn't installed; use --tunnel and connect to the URL it prints", client.argv[0])
	}
	return client.run()
}

// localClient is how to open an engine's own client: its command, the environment it
// adds, and the contents of a file only this user can read (file, its path standing in
// for fileArg in argv, removed once the client exits). The password goes in one of the
// last two, never in argv, which anyone on this machine can read in the process list.
type localClient struct {
	argv []string
	env  []string
	file string
}

// fileArg is where a client's private file's path goes in its argv.
const fileArg = "\x00file"

// run runs the client on this terminal, with its environment and private file.
func (c localClient) run() error {
	argv := slices.Clone(c.argv)
	if c.file != "" {
		f, err := os.CreateTemp("", "tarmac-db-*") // 0600
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, err = f.WriteString(c.file)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		for i, a := range argv {
			argv[i] = strings.ReplaceAll(a, fileArg, f.Name())
		}
	}
	signal.Ignore(os.Interrupt) // Ctrl-C is the client's, e.g. to cancel a query
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), c.env...)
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

// databaseClient is how to open an engine's own client on a URL, if it has one: psql
// with the password in PGPASSWORD, mysql with it in an option file, mongosh connecting
// from a script file, redis-cli and valkey-cli with it in their AUTH variables.
func databaseClient(engine, raw string) (localClient, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return localClient{}, false
	}
	pass, _ := u.User.Password()
	bare := *u
	bare.User = url.User(u.User.Username())
	switch engine {
	case "postgres":
		return localClient{argv: []string{"psql", bare.String()}, env: []string{"PGPASSWORD=" + pass}}, true
	case "mysql":
		return localClient{argv: []string{"mysql", "--defaults-extra-file=" + fileArg, "--host", u.Hostname(), "--port", u.Port(),
			"--user", u.User.Username(), strings.TrimPrefix(u.Path, "/")}, file: "[client]\npassword=" + optionValue(pass) + "\n"}, true
	case "mongodb":
		uri, _ := json.Marshal(raw)
		return localClient{argv: []string{"mongosh", "--nodb", "--shell", fileArg}, file: "db = connect(" + string(uri) + ");\n"}, true
	case "valkey", "redis":
		argv := []string{engine + "-cli", "-h", u.Hostname(), "-p", u.Port(), "--user", u.User.Username()}
		if db := strings.TrimPrefix(u.Path, "/"); db != "" {
			argv = append(argv, "-n", db)
		}
		return localClient{argv: argv, env: []string{"REDISCLI_AUTH=" + pass, "VALKEYCLI_AUTH=" + pass}}, true
	}
	return localClient{}, false
}

// optionValue is s quoted for a MySQL option file, where # would start a comment.
func optionValue(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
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
