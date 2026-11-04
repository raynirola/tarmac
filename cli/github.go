package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type repoLink struct {
	Project, Environment, Service string
	Repo, Branch                  string
	RootDir                       string `json:"root_dir"`
	Previews                      bool
}

func githubCmd(args []string) error {
	flags := flag.NewFlagSet("github", flag.ExitOnError)
	tf := addTargetFlags(flags)
	branch := flags.String("branch", "", "branch to deploy (default: the repository's default branch)")
	dir := flags.String("dir", "", "build from this subdirectory (monorepos)")
	previews := flags.Bool("previews", false, "a preview environment for each pull request into the branch")
	noDeploy := flags.Bool("no-deploy", false, "link without deploying the branch's latest commit now")
	worker := flags.Bool("worker", false, "create the service as a worker if it doesn't exist")
	pos := parseFlags(flags, args)
	switch {
	case len(pos) == 0 || pos[0] == "status":
		var st struct {
			Configured    bool
			App           string
			ConnectURL    string `json:"connect_url"`
			Installations []struct {
				ID                   int64
				Account, AccountType string
				SettingsURL          string `json:"settings_url"`
			}
			Links []repoLink
		}
		if err := getJSON("/v1/github", &st); err != nil {
			return err
		}
		if !st.Configured {
			fmt.Println("GitHub isn't configured on this platform (set GITHUB_APP_ID and friends in .env).")
			return nil
		}
		if len(st.Installations) == 0 {
			fmt.Printf("GitHub isn't connected to this workspace. An admin connects it in the dashboard:\n  %s\n", st.ConnectURL)
			return nil
		}
		for _, in := range st.Installations {
			fmt.Printf("Connected: the %s app on %s (%s). Choose its repositories at %s\n", st.App, in.Account, strings.ToLower(in.AccountType), in.SettingsURL)
		}
		if len(st.Links) == 0 {
			fmt.Println("\nNo services deploy from GitHub yet: neo github link owner/repo [-s service] [--previews]")
			return nil
		}
		fmt.Println()
		tw := table()
		fmt.Fprintln(tw, "SERVICE\tREPOSITORY\tBRANCH\tPREVIEWS")
		for _, l := range st.Links {
			repo := l.Repo
			if l.RootDir != "" {
				repo += " (" + l.RootDir + ")"
			}
			fmt.Fprintf(tw, "%s/%s/%s\t%s\t%s\t%s\n", l.Project, l.Environment, l.Service, repo, l.Branch, onOff(l.Previews))
		}
		return tw.Flush()
	case pos[0] == "repos":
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
	case pos[0] == "link" && len(pos) == 2:
		t := tf.resolve(".")
		typ := "app"
		if *worker {
			typ = "worker"
		}
		body := map[string]any{"repo": pos[1], "branch": *branch, "dir": *dir, "previews": *previews, "deploy": !*noDeploy}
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
	case pos[0] == "unlink":
		t := tf.resolve(".")
		if err := sendJSON(http.MethodDelete, t.servicePath()+"/github", nil, nil); err != nil {
			return err
		}
		fmt.Printf("%s no longer deploys from GitHub. Its live deployment keeps running.\n", t)
		return nil
	case pos[0] == "disconnect" && len(pos) == 2:
		if err := sendJSON(http.MethodDelete, "/v1/github/installations/"+url.PathEscape(pos[1]), nil, nil); err != nil {
			return err
		}
		fmt.Println("Disconnected. The app is still installed on GitHub; uninstall it there too if you're done with it.")
		return nil
	}
	return errors.New("usage: neo github [status | repos | link owner/repo [--branch b] [--dir d] [--previews] | unlink | disconnect <installation>]")
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
