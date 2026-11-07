// Accounts, workspaces, members, the audit log and usage. API tokens are in tokens.go.
//
// tarmac login stores an API token in ~/.config/tarmac/credentials.json (readable only by you);
// TARMAC_TOKEN overrides it, e.g. in CI. Requests act in the stored workspace, or
// TARMAC_WORKSPACE, or the account's first one. Password resets are in password.go,
// signing in with GitHub in github.go.

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/term"
)

// credentials is what tarmac login stores: the API token, the account's email
// and the workspace requests act in.
type credentials struct {
	Token     string `json:"token"`
	Email     string `json:"email"`
	Workspace string `json:"workspace"`
}

// credentialsFile is where the credentials are stored.
func credentialsFile() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "tarmac", "credentials.json")
}

// loadCredentials reads the stored credentials, with TARMAC_TOKEN and
// TARMAC_WORKSPACE overriding them. A missing or unreadable file gives empty ones.
func loadCredentials() credentials {
	var c credentials
	if b, err := os.ReadFile(credentialsFile()); err == nil {
		json.Unmarshal(b, &c)
	}
	if t := os.Getenv("TARMAC_TOKEN"); t != "" {
		c.Token = t
	}
	if w := os.Getenv("TARMAC_WORKSPACE"); w != "" {
		c.Workspace = w
	}
	return c
}

// saveCredentials writes c to the credentials file, readable only by the user.
func saveCredentials(c credentials) error {
	if err := os.MkdirAll(filepath.Dir(credentialsFile()), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(credentialsFile(), b, 0o600)
}

// authTransport signs every request to the API with the stored token and workspace.
type authTransport struct{ base http.RoundTripper }

// RoundTrip adds the token, workspace and User-Agent to a copy of a request for
// the API, leaving requests elsewhere as they are, and sends it with the base transport.
func (t authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasPrefix(r.URL.String(), apiURL) {
		c := loadCredentials()
		r = r.Clone(r.Context())
		r.Header.Set("User-Agent", "tarmac-cli/1")
		if c.Token != "" {
			r.Header.Set("Authorization", "Bearer "+c.Token)
		}
		if c.Workspace != "" {
			r.Header.Set("X-Tarmac-Workspace", c.Workspace)
		}
	}
	return t.base.RoundTrip(r)
}

// stdin buffers standard input for readLine, so successive prompts share it.
var stdin = bufio.NewReader(os.Stdin)

// readLine reads one line of input; the last line may lack a newline.
func readLine() (string, error) {
	line, err := stdin.ReadString('\n')
	if errors.Is(err, io.EOF) && line != "" {
		err = nil
	}
	return strings.TrimRight(line, "\r\n"), err
}

// readPassword prompts without echo, or reads a line from stdin when it isn't a terminal.
func readPassword(prompt string) (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	return readLine()
}

// authResponse is the API's answer to a sign-in: a token, the user, and the
// workspaces they belong to.
type authResponse struct {
	Token string `json:"token"`
	User  struct {
		Email, Name   string
		EmailVerified bool `json:"email_verified"`
	}
	Workspaces []struct{ Slug, Name, Role string }
}

// authenticate posts body to a sign-in endpoint (signup or login) and saves the
// resulting login.
func authenticate(path string, body map[string]string) error {
	var resp authResponse
	if err := sendJSON(http.MethodPost, path, body, &resp); err != nil {
		return err
	}
	return saveLogin(resp)
}

// saveLogin keeps a sign-in's token and picks its first workspace.
func saveLogin(resp authResponse) error {
	c := credentials{Token: resp.Token, Email: resp.User.Email}
	if len(resp.Workspaces) > 0 {
		c.Workspace = resp.Workspaces[0].Slug
	}
	if err := saveCredentials(c); err != nil {
		return err
	}
	fmt.Printf("Signed in as %s", resp.User.Email)
	if c.Workspace != "" {
		fmt.Printf(", in workspace %s (%s)", resp.Workspaces[0].Name, resp.Workspaces[0].Role)
	}
	fmt.Println(".")
	if !resp.User.EmailVerified {
		fmt.Printf("Confirm your email: open the link we sent to %s (or: tarmac verify <link>).\n", resp.User.Email)
	}
	return nil
}

// verifyCmd confirms the account's email with a link from its confirmation email, or,
// with no link, asks for a new one.
func verifyCmd(args []string) error {
	switch len(args) {
	case 0:
		if err := sendJSON(http.MethodPost, "/v1/me/verify", nil, nil); err != nil {
			return err
		}
		fmt.Println("A confirmation link is on its way. Then: tarmac verify <link>")
		return nil
	case 1:
		var u struct{ Email string }
		if err := sendJSON(http.MethodPost, "/v1/auth/verify", map[string]string{"token": args[0]}, &u); err != nil {
			return err
		}
		fmt.Printf("Confirmed %s. Invited to a workspace? tarmac join <invitation link>\n", u.Email)
		return nil
	}
	return errors.New("usage: tarmac verify [<link>]")
}

// emailAndPassword parses the sign-in flags of command name and returns the
// request body, with the email from --email or a prompt, and the password from
// a hidden prompt or stdin.
func emailAndPassword(args []string, name string) (map[string]string, error) {
	flags := flag.NewFlagSet(name, flag.ExitOnError)
	email := flags.String("email", "", "your email")
	display := flags.String("name", "", "your name (signup)")
	invite := flags.String("invite", "", "invitation link or token (signup)")
	parseFlags(flags, args)
	if *email == "" {
		fmt.Fprint(os.Stderr, "Email: ")
		line, _ := readLine()
		*email = strings.TrimSpace(line)
	}
	password, err := readPassword("Password: ")
	if err != nil {
		return nil, err
	}
	return map[string]string{"email": *email, "password": password, "name": *display, "invite": inviteToken(*invite)}, nil
}

// inviteToken accepts a token or an invitation URL.
func inviteToken(s string) string {
	if i := strings.LastIndex(s, "/invite/"); i >= 0 {
		return s[i+len("/invite/"):]
	}
	return s
}

// signupCmd creates an account (joining a workspace with --invite) and signs in.
func signupCmd(args []string) error {
	body, err := emailAndPassword(args, "signup")
	if err != nil {
		return err
	}
	return authenticate("/v1/auth/signup", body)
}

// loginCmd signs in with an email and password, or with --github through GitHub,
// and stores a token named after this machine.
func loginCmd(args []string) error {
	for _, a := range args {
		if a == "--github" || a == "-github" {
			return githubLogin()
		}
	}
	body, err := emailAndPassword(args, "login")
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	body["tokenname"] = "tarmac CLI on " + host
	return authenticate("/v1/auth/login", body)
}

// logoutCmd revokes the token and deletes the credentials file. A failed
// revocation is only a warning.
func logoutCmd([]string) error {
	if err := sendJSON(http.MethodPost, "/v1/auth/logout", nil, nil); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}
	os.Remove(credentialsFile())
	fmt.Println("Signed out; the token is revoked.")
	return nil
}

// whoami prints the signed-in user and their workspaces, marking the current one.
func whoami([]string) error {
	var me struct {
		User       struct{ Email, Name string }
		Workspaces []struct{ Slug, Name, Role string }
	}
	if err := getJSON("/v1/me", &me); err != nil {
		return err
	}
	current := loadCredentials().Workspace
	fmt.Printf("%s (%s)\n", me.User.Email, me.User.Name)
	for i, w := range me.Workspaces {
		mark := " "
		if w.Slug == current || (current == "" && i == 0) {
			mark = "*"
		}
		fmt.Printf(" %s %-24s %-10s %s\n", mark, w.Slug, w.Role, w.Name)
	}
	return nil
}

// workspaceCmd lists the user's workspaces, creates one, or switches to one;
// creating and switching store the workspace in the credentials.
func workspaceCmd(args []string) error {
	switch {
	case len(args) == 0 || args[0] == "list":
		return whoami(nil)
	case args[0] == "create" && len(args) >= 2:
		var w struct{ Slug, Name string }
		if err := sendJSON(http.MethodPost, "/v1/workspaces", map[string]string{"name": strings.Join(args[1:], " ")}, &w); err != nil {
			return err
		}
		c := loadCredentials()
		c.Workspace = w.Slug
		if err := saveCredentials(c); err != nil {
			return err
		}
		fmt.Printf("Created workspace %s (%s) and switched to it.\n", w.Name, w.Slug)
		return nil
	case args[0] == "use" && len(args) == 2:
		c := loadCredentials()
		c.Workspace = args[1]
		if err := saveCredentials(c); err != nil {
			return err
		}
		if err := getJSON("/v1/workspace/members", nil); err != nil {
			return err
		}
		fmt.Println("Now working in", args[1])
		return nil
	case args[0] == "suspended":
		return suspendedCmd(args[1:])
	}
	return errors.New("usage: tarmac workspace [list | create <name> | use <slug> | suspended]")
}

// suspendedUsage is how operators use tarmac workspace suspended.
const suspendedUsage = "usage: tarmac workspace suspended [list | restore <workspace> --owner <email> | delete <workspace> [--yes]]"

// suspendedCmd, for the platform's operators, lists the suspended workspaces, restores
// one to an owner (its services start again), or deletes one with everything in it.
func suspendedCmd(args []string) error {
	flags := flag.NewFlagSet("suspended", flag.ExitOnError)
	owner := flags.String("owner", "", "email of the account that owns the restored workspace")
	yes := flags.Bool("yes", false, "don't ask for confirmation")
	pos := parseFlags(flags, args)
	switch {
	case len(pos) == 0 || pos[0] == "list":
		return listSuspended()
	case pos[0] == "restore" && len(pos) == 2 && *owner != "":
		var w struct{ Slug, Name string }
		if err := sendJSON(http.MethodPost, "/v1/suspended-workspaces/"+url.PathEscape(pos[1])+"/restore", map[string]string{"owner": *owner}, &w); err != nil {
			return err
		}
		fmt.Printf("Restored %s (%s) to %s; its services are starting again.\n", w.Name, w.Slug, *owner)
		return nil
	case pos[0] == "delete" && len(pos) == 2:
		if err := confirm("This deletes workspace "+pos[1]+" with every project, service and database in it.", pos[1], *yes); err != nil {
			return err
		}
		if err := sendJSON(http.MethodDelete, "/v1/suspended-workspaces/"+url.PathEscape(pos[1]), nil, nil); err != nil {
			return err
		}
		fmt.Println("Deleted workspace", pos[1])
		return nil
	}
	return errors.New(suspendedUsage)
}

// listSuspended prints the suspended workspaces, the latest suspended first.
func listSuspended() error {
	var list []struct {
		ID, Slug, Name     string
		SuspendedAt        string `json:"suspended_at"`
		StoppedAt          string `json:"stopped_at"`
		Projects, Services int
	}
	if err := getJSON("/v1/suspended-workspaces", &list); err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("No suspended workspaces.")
		return nil
	}
	tw := table()
	fmt.Fprintln(tw, "WORKSPACE\tNAME\tSUSPENDED\tSTOPPED\tPROJECTS\tSERVICES")
	for _, w := range list {
		stopped := "not yet"
		if w.StoppedAt != "" {
			stopped = ago(w.StoppedAt)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\n", w.Slug, w.Name, ago(w.SuspendedAt), stopped, w.Projects, w.Services)
	}
	return tw.Flush()
}

// membersCmd lists the workspace's members and invitations, invites someone,
// changes a member's role, or removes a member.
func membersCmd(args []string) error {
	flags := flag.NewFlagSet("members", flag.ExitOnError)
	roleFlag := flags.String("role", "developer", "viewer, developer, admin or owner")
	pos := parseFlags(flags, args)
	switch {
	case len(pos) == 0 || pos[0] == "list":
		var m struct {
			Members     []struct{ Email, Name, Role string }
			Invitations []struct{ Email, Role string }
		}
		if err := getJSON("/v1/workspace/members", &m); err != nil {
			return err
		}
		tw := table()
		fmt.Fprintln(tw, "MEMBER\tROLE\tNAME")
		for _, x := range m.Members {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", x.Email, x.Role, x.Name)
		}
		for _, x := range m.Invitations {
			fmt.Fprintf(tw, "%s\t%s\t(invited)\n", x.Email, x.Role)
		}
		return tw.Flush()
	case pos[0] == "invite" && len(pos) == 2:
		var inv struct {
			Email, Role, URL string
			Emailed          bool
		}
		if err := sendJSON(http.MethodPost, "/v1/workspace/invitations", map[string]string{"email": pos[1], "role": *roleFlag}, &inv); err != nil {
			return err
		}
		if inv.Emailed {
			fmt.Printf("Invited %s as %s, and emailed them the link. If it doesn't arrive, send it yourself (it works once, for 7 days):\n\n  %s\n", inv.Email, inv.Role, inv.URL)
		} else {
			fmt.Printf("Invited %s as %s. Send them this link (it works once, for 7 days):\n\n  %s\n\nOr: tarmac join %s\n", inv.Email, inv.Role, inv.URL, inv.URL)
		}
		return nil
	case pos[0] == "role" && len(pos) == 3:
		if err := sendJSON(http.MethodPatch, "/v1/workspace/members/"+url.PathEscape(pos[1]), map[string]string{"role": pos[2]}, nil); err != nil {
			return err
		}
		fmt.Printf("%s is now %s.\n", pos[1], pos[2])
		return nil
	case pos[0] == "remove" && len(pos) == 2:
		if err := sendJSON(http.MethodDelete, "/v1/workspace/members/"+url.PathEscape(pos[1]), nil, nil); err != nil {
			return err
		}
		fmt.Printf("Removed %s.\n", pos[1])
		return nil
	}
	return errors.New("usage: tarmac members [list | invite <email> [--role r] | role <email> <role> | remove <email>]")
}

// joinCmd accepts an invitation and switches to its workspace.
func joinCmd(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: tarmac join <invitation link or token>")
	}
	var w struct{ Slug, Name, Role string }
	if err := sendJSON(http.MethodPost, "/v1/invitations/accept", map[string]string{"token": inviteToken(args[0])}, &w); err != nil {
		return err
	}
	c := loadCredentials()
	c.Workspace = w.Slug
	if err := saveCredentials(c); err != nil {
		return err
	}
	fmt.Printf("Joined %s as %s, and switched to it.\n", w.Name, w.Role)
	return nil
}

// auditCmd prints the workspace's audit log, newest first.
func auditCmd(args []string) error {
	flags := flag.NewFlagSet("audit", flag.ExitOnError)
	limit := flags.Int("n", 30, "how many")
	projectFlag := flags.String("p", "", "only this project")
	parseFlags(flags, args)
	var events []struct {
		Actor, Via, Action, Target, At string
		Status                         int
		Details                        map[string]any
	}
	q := url.Values{"limit": {fmt.Sprint(*limit)}, "project": {*projectFlag}}
	if err := getJSON("/v1/audit?"+q.Encode(), &events); err != nil {
		return err
	}
	tw := table()
	fmt.Fprintln(tw, "WHEN\tWHO\tVIA\tACTION\tTARGET\tRESULT")
	for _, e := range events {
		target := e.Target
		for k, v := range e.Details {
			target += fmt.Sprintf(" %s=%v", k, v)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n", ago(e.At), e.Actor, e.Via, e.Action, target, e.Status)
	}
	return tw.Flush()
}

// usageCmd prints each service's resource usage over the last --days days, and the total.
func usageCmd(args []string) error {
	flags := flag.NewFlagSet("usage", flag.ExitOnError)
	days := flags.Int("days", 30, "how far back")
	parseFlags(flags, args)
	type row struct {
		Project, Environment, Service, Type string
		CPU                                 float64 `json:"cpu_core_hours"`
		Mem                                 float64 `json:"memory_gb_hours"`
		Egress                              float64 `json:"egress_gb"`
		Requests                            int64
		Backups                             float64 `json:"backup_storage_gb"`
	}
	var u struct {
		Days     int
		Services []row
		Total    row
	}
	if err := getJSON(fmt.Sprintf("/v1/usage?days=%d", *days), &u); err != nil {
		return err
	}
	tw := table()
	fmt.Fprintf(tw, "SERVICE (last %d days)\tCPU CORE-H\tMEMORY GB-H\tEGRESS GB\tREQUESTS\tBACKUPS GB\n", u.Days)
	for _, r := range append(u.Services, u.Total) {
		name := r.Project + "/" + r.Environment + "/" + r.Service
		if r.Service == "" {
			name = "TOTAL"
		}
		fmt.Fprintf(tw, "%s\t%.3f\t%.3f\t%.4f\t%d\t%.4f\n", name, r.CPU, r.Mem, r.Egress, r.Requests, r.Backups)
	}
	return tw.Flush()
}
