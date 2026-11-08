// The CLI's entry point and its command table, plus the helpers every command
// shares: flag parsing, confirmation prompts and JSON calls to the API.
// Verb dispatch within a command is in verbs.go.

package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
)

// usageText is what tarmac help prints, and what a missing or unknown command
// prints to stderr.
//
//go:embed usage.txt
var usageText string

// apiURL is the platform's API, from TARMAC_API_URL without a trailing slash,
// or the local development one.
var apiURL = func() string {
	if v := os.Getenv("TARMAC_API_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:8080"
}()

// commands maps each top-level command, and its aliases, to the function that
// runs it with the arguments after its name.
var commands = map[string]func([]string) error{
	"deploy": deploy, "link": linkCmd, "unlink": unlinkCmd, "status": status, "open": openCmd,
	"projects": projects, "project": projectCmd, "env": envCmd, "services": services, "service": serviceCmd,
	"config": configCmd, "vars": varsCmd, "db": dbCmd, "volume": volumeCmd, "volumes": volumeCmd,
	"add":  func(args []string) error { return dbCmd(append([]string{"create"}, args...)) },
	"runs": runs, "run": runNow,
	"shell": shell, "domain": domainCmd, "domains": domainCmd, "scale": scale, "autoscale": autoscale, "limits": limits,
	"requests": requests, "metrics": metrics, "alert": alertCmd, "alerts": alertCmd, "ca": caCmd,
	"approve": approve, "reject": reject, "approvals": approvals, "promote": promoteCmd, "rebuild": rebuild,
	"preview": preview,
	"signup":  signupCmd, "login": loginCmd, "logout": logoutCmd, "whoami": whoami, "workspace": workspaceCmd,
	"workspaces": workspaceCmd, "members": membersCmd, "join": joinCmd, "tokens": tokensCmd, "audit": auditCmd, "usage": usageCmd,
	"password": passwordCmd, "verify": verifyCmd, "github": githubCmd, "nodes": nodesCmd, "notify": notifyCmd, "notifications": notifyCmd,
	"deployments": deployments, "logs": logs, "redeploy": redeploy, "restart": restartCmd, "rollback": rollback, "cancel": cancelCmd,
	"health": health, "operator": operatorCmd,
}

// main runs the command named by the first argument. It exits 2 for a missing
// or unknown command and 1 when the command fails.
func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	http.DefaultClient.Transport = authTransport{http.DefaultTransport}
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		fmt.Print(usageText)
		return
	}
	run, ok := commands[cmd]
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usageText)
		os.Exit(2)
	}
	if err := run(args); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// parseFlags parses flags that may come before, between or after positional
// arguments, and returns the positional ones.
func parseFlags(flags *flag.FlagSet, args []string) []string {
	var positional []string
	for {
		flags.Parse(args)
		args = flags.Args()
		if len(args) == 0 {
			return positional
		}
		positional, args = append(positional, args[0]), args[1:]
	}
}

// nonSlug matches the runs of characters a slug replaces with a dash.
var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// slugify turns s into a lowercase, dash-separated name of at most 40 characters,
// as the platform names projects and services.
func slugify(s string) string {
	s = strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	return s
}

// confirm asks the user to type name to go ahead with what prompt describes,
// unless yes is set. It returns an error ("cancelled") for any other answer.
func confirm(prompt, name string, yes bool) error {
	if yes {
		return nil
	}
	fmt.Printf("%s Type %q to confirm: ", prompt, name)
	var line string
	fmt.Scanln(&line)
	if strings.TrimSpace(line) != name {
		return errors.New("cancelled")
	}
	return nil
}

// getJSON GETs path from the API and decodes the response into v (if non-nil).
func getJSON(path string, v any) error {
	resp, err := http.Get(apiURL + path)
	if err != nil {
		return unreachable(err)
	}
	return decode(resp, v)
}

// sendJSON sends body (if non-nil) as JSON and decodes the response into out (if non-nil).
func sendJSON(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, apiURL+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return unreachable(err)
	}
	return decode(resp, out)
}

// decode reads a JSON response into v (if non-nil), turning API errors into Go errors.
func decode(resp *http.Response, v any) error {
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.NewDecoder(resp.Body).Decode(&e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("API returned %s", resp.Status)
	}
	if v == nil {
		return nil
	}
	// An empty body (204, or an older server's reply) leaves v as it was.
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// unreachable wraps a failed request's error with where the CLI looked for the API.
func unreachable(err error) error {
	return fmt.Errorf("can't reach tarmac at %s; check your connection (or TARMAC_API_URL): %w", apiURL, err)
}
