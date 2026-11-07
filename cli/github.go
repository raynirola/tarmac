// tarmac github: the workspace's GitHub connection, linking a service to a
// repository so pushes deploy it, deploying a ref now, and signing in with
// GitHub (tarmac login --github).

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// repoLink is a service that deploys from a GitHub repository.
type repoLink struct {
	Project, Environment, Service string
	Repo, Branch                  string
	RootDir                       string `json:"root_dir"`
	Previews                      bool
	WaitForCI                     bool `json:"wait_for_ci"`
}

// githubArgs is one tarmac github invocation: its positional arguments (the
// verb first), the target flags, resolved only by verbs that act on a service,
// and the link flags.
type githubArgs struct {
	pos                                []string
	tf                                 *targetFlags
	branch, dir                        string
	previews, waitCI, noDeploy, worker bool
}

// githubVerbs are tarmac github's verbs, tried in order; no arguments means status.
var githubVerbs = []verb[githubArgs]{
	{noneOr("status"), githubStatus},
	{firstIs("repos"), githubRepos},
	{argsN(2, "link"), githubLink},
	{func(pos []string) bool { return firstIs("deploy")(pos) && len(pos) <= 2 }, githubDeploy},
	{firstIs("unlink"), githubUnlink},
	{argsN(2, "disconnect"), githubDisconnect},
}

// githubCmd runs tarmac github <verb>, or returns its usage for arguments no verb takes.
func githubCmd(args []string) error {
	flags := flag.NewFlagSet("github", flag.ExitOnError)
	tf := addTargetFlags(flags)
	branch := flags.String("branch", "", "branch to deploy (default: the repository's default branch)")
	dir := flags.String("dir", "", "build from this subdirectory (monorepos)")
	previews := flags.Bool("previews", false, "a preview environment for each pull request into the branch")
	waitCI := flags.Bool("wait-for-ci", false, "deploy pushes only once the commit's checks pass")
	noDeploy := flags.Bool("no-deploy", false, "link without deploying the branch's latest commit now")
	worker := flags.Bool("worker", false, "create the service as a worker if it doesn't exist")
	pos := parseFlags(flags, args)
	a := githubArgs{pos: pos, tf: tf, branch: *branch, dir: *dir, previews: *previews, waitCI: *waitCI,
		noDeploy: *noDeploy, worker: *worker}
	return runVerb(githubVerbs, pos, a,
		errors.New("usage: tarmac github [status | repos | link owner/repo [--branch b] [--dir d] [--previews] [--wait-for-ci] | deploy [ref] | unlink | disconnect <installation>]"))
}

// githubStatus prints whether GitHub is configured and connected, and which
// services deploy from it.
func githubStatus(githubArgs) error {
	var st struct {
		Configured    bool
		App           string
		ConnectURL    string `json:"connect_url"`
		Installations []struct {
			ID                   int64
			Account, AccountType string
			SettingsURL          string `json:"settings_url"`
			Confirmed            bool
		}
		Links []repoLink
	}
	if err := getJSON("/v1/github", &st); err != nil {
		return err
	}
	if !st.Configured {
		fmt.Println("GitHub deploys aren't available yet.")
		return nil
	}
	if len(st.Installations) == 0 {
		fmt.Printf("GitHub isn't connected to this workspace. An admin connects it in the dashboard:\n  %s\n", st.ConnectURL)
		return nil
	}
	for _, in := range st.Installations {
		fmt.Printf("Connected: the %s app on %s (%s). Choose its repositories at %s\n", st.App, in.Account, strings.ToLower(in.AccountType), in.SettingsURL)
		if !in.Confirmed {
			fmt.Printf("  Its private repositories can't be deployed until an admin of %s reconnects it from the dashboard's workspace page.\n", in.Account)
		}
	}
	if len(st.Links) == 0 {
		fmt.Println("\nNo services deploy from GitHub yet: tarmac github link owner/repo [-s service] [--previews]")
		return nil
	}
	fmt.Println()
	return printRepoLinks(st.Links)
}

// printRepoLinks prints a table of the services that deploy from GitHub.
func printRepoLinks(links []repoLink) error {
	tw := table()
	fmt.Fprintln(tw, "SERVICE\tREPOSITORY\tBRANCH\tPREVIEWS")
	for _, l := range links {
		repo := l.Repo
		if l.RootDir != "" {
			repo += " (" + l.RootDir + ")"
		}
		branch := l.Branch
		if l.WaitForCI {
			branch += " (after CI)"
		}
		fmt.Fprintf(tw, "%s/%s/%s\t%s\t%s\t%s\n", l.Project, l.Environment, l.Service, repo, branch, onOff(l.Previews))
	}
	return tw.Flush()
}

// githubRepos lists the repositories the workspace's GitHub app can see.
func githubRepos(githubArgs) error {
	var repos []struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
		Private       bool
	}
	if err := getJSON("/v1/github/repos", &repos); err != nil {
		return err
	}
	tw := table()
	fmt.Fprintln(tw, "REPOSITORY\tDEFAULT BRANCH\tVISIBILITY")
	for _, r := range repos {
		vis := "public"
		if r.Private {
			vis = "private"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", r.FullName, r.DefaultBranch, vis)
	}
	return tw.Flush()
}

// githubLink links the service (creating it if it's new) to a repository and,
// unless --no-deploy, follows the deploy of the branch's latest commit.
func githubLink(a githubArgs) error {
	t := a.tf.resolve(".")
	typ := "app"
	if a.worker {
		typ = "worker"
	}
	body := map[string]any{"repo": a.pos[1], "branch": a.branch, "dir": a.dir, "previews": a.previews, "wait_for_ci": a.waitCI, "deploy": !a.noDeploy}
	var resp struct {
		GitHub     *repoLink   `json:"github"`
		Deployment *deployment `json:"deployment"`
		Error      string
	}
	if err := sendJSON(http.MethodPut, t.servicePath()+"/github?create=1&type="+typ, body, &resp); err != nil {
		return err
	}
	l := resp.GitHub
	fmt.Printf("Linked %s to %s: pushes to %s deploy it", t, l.Repo, l.Branch)
	if l.WaitForCI {
		fmt.Print(" once CI passes")
	}
	if l.Previews {
		fmt.Printf(", and pull requests into %s get preview environments", l.Branch)
	}
	fmt.Println(".")
	if resp.Error != "" {
		return fmt.Errorf("deploying the latest commit: %s", resp.Error)
	}
	if resp.Deployment != nil {
		fmt.Println()
		return follow(*resp.Deployment)
	}
	return nil
}

// githubDeploy deploys a branch, tag or commit of the linked repository (its
// branch by default) and follows it.
func githubDeploy(a githubArgs) error {
	t := a.tf.resolve(".")
	ref := ""
	if len(a.pos) == 2 {
		ref = a.pos[1]
	}
	var d deployment
	if err := sendJSON(http.MethodPost, t.servicePath()+"/github/deploy", map[string]string{"ref": ref}, &d); err != nil {
		return err
	}
	return follow(d)
}

// githubUnlink stops the service deploying from GitHub; what's live keeps running.
func githubUnlink(a githubArgs) error {
	t := a.tf.resolve(".")
	if err := sendJSON(http.MethodDelete, t.servicePath()+"/github", nil, nil); err != nil {
		return err
	}
	fmt.Printf("%s no longer deploys from GitHub. Its live deployment keeps running.\n", t)
	return nil
}

// githubDisconnect removes a GitHub app installation from the workspace.
func githubDisconnect(a githubArgs) error {
	if err := sendJSON(http.MethodDelete, "/v1/github/installations/"+url.PathEscape(a.pos[1]), nil, nil); err != nil {
		return err
	}
	fmt.Println("Disconnected. The app is still installed on GitHub; uninstall it there too if you're done with it.")
	return nil
}

// onOff is "on" for true and "off" for false.
func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// githubLogin signs in with GitHub's device flow: the platform holds the device code and
// hands back a tarmac token once the code is entered at GitHub.
func githubLogin() error {
	var start struct {
		Handle          string `json:"handle"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	if err := sendJSON(http.MethodPost, "/v1/auth/github/device", nil, &start); err != nil {
		return err
	}
	fmt.Printf("Open %s and enter the code:\n\n    %s\n\nWaiting for GitHub...", start.VerificationURI, start.UserCode)
	host, _ := os.Hostname()
	deadline := time.Now().Add(time.Duration(start.ExpiresIn) * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(time.Duration(max(start.Interval, 5)) * time.Second)
		req, _ := json.Marshal(map[string]string{"handle": start.Handle, "token_name": "tarmac CLI on " + host})
		resp, err := http.Post(apiURL+"/v1/auth/github/device/poll", "application/json", bytes.NewReader(req))
		if err != nil {
			return unreachable(err)
		}
		if resp.StatusCode == http.StatusAccepted {
			resp.Body.Close()
			fmt.Print(".")
			continue
		}
		fmt.Println()
		var auth authResponse
		if err := decode(resp, &auth); err != nil {
			return err
		}
		return saveLogin(auth)
	}
	fmt.Println()
	return errors.New("the code expired; run tarmac login --github again")
}
