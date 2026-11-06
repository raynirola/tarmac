// The target a command acts on (project, environment, service): the -p/-e/-s
// flags, folder links (tarmac link and unlink), and the defaults that resolve
// what's left.

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// target is the project, environment and service a command acts on.
type target struct {
	Project     string `json:"project"`
	Environment string `json:"environment"`
	Service     string `json:"service"`
}

// projectPath is the API path of the target's project.
func (t target) projectPath() string { return "/v1/projects/" + url.PathEscape(t.Project) }

// envPath is the API path of the target's environment.
func (t target) envPath() string {
	return t.projectPath() + "/environments/" + url.PathEscape(t.Environment)
}

// servicePath is the API path of the target's service.
func (t target) servicePath() string { return t.envPath() + "/services/" + url.PathEscape(t.Service) }

// String is project/environment/service.
func (t target) String() string { return t.Project + "/" + t.Environment + "/" + t.Service }

// targetFlags holds the values of -p/--project, -e/--env and -s/--service.
type targetFlags struct{ project, env, service string }

// addTargetFlags adds -p/--project, -e/--env and -s/--service to flags, and
// returns where their values land once flags is parsed.
func addTargetFlags(flags *flag.FlagSet) *targetFlags {
	f := &targetFlags{}
	for _, v := range []struct {
		p           *string
		long, short string
		usage       string
	}{
		{&f.project, "project", "p", "project (default: linked, else the folder's name)"},
		{&f.env, "env", "e", "environment (default: linked, else production)"},
		{&f.service, "service", "s", "service (default: linked, else the folder's name)"},
	} {
		flags.StringVar(v.p, v.long, "", v.usage)
		flags.StringVar(v.p, v.short, "", v.usage)
	}
	return f
}

// resolve fills in the target: flags first, then the folder's link (unless a flag
// names a different project), then defaults from dir's name.
func (f *targetFlags) resolve(dir string) target {
	t := target{f.project, f.env, f.service}
	abs, _ := filepath.Abs(dir)
	if l, ok := findLink(abs); ok && (t.Project == "" || t.Project == l.Project) {
		t.Project = l.Project
		if t.Environment == "" {
			t.Environment = l.Environment
		}
		if t.Service == "" {
			t.Service = l.Service
		}
	}
	name := slugify(filepath.Base(abs))
	if t.Project == "" {
		t.Project = name
	}
	if t.Environment == "" {
		t.Environment = defaultEnv(t.Project)
	}
	if t.Service == "" {
		t.Service = name
	}
	return t
}

// defaultEnv is the project's default environment, or "production" for a project that
// doesn't exist yet; deploying creates it with that as its first environment.
func defaultEnv(projectName string) string {
	var p project
	if getJSON("/v1/projects/"+url.PathEscape(projectName), &p) == nil {
		for _, e := range p.Environments {
			if e.Default {
				return e.Name
			}
		}
	}
	return "production"
}

// linksFile is where links map folders to targets: ~/.config/tarmac/links.json,
// so repos stay clean.
func linksFile() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "tarmac", "links.json")
}

// loadLinks reads the links, by absolute folder path. A missing or unreadable
// file gives none.
func loadLinks() map[string]target {
	links := map[string]target{}
	if b, err := os.ReadFile(linksFile()); err == nil {
		json.Unmarshal(b, &links)
	}
	return links
}

// saveLinks writes the links file, replacing it.
func saveLinks(links map[string]target) error {
	if err := os.MkdirAll(filepath.Dir(linksFile()), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(links, "", "  ")
	return os.WriteFile(linksFile(), b, 0o644)
}

// findLink returns the link for dir or its nearest linked parent.
func findLink(dir string) (target, bool) {
	links := loadLinks()
	for {
		if t, ok := links[dir]; ok {
			return t, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return target{}, false
		}
		dir = parent
	}
}

// linkCmd links the working folder to the resolved target, creating its project
// and environment if they're new.
func linkCmd(args []string) error {
	flags := flag.NewFlagSet("link", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	t := tf.resolve(".")
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	// Create the project and environment if they're new, so variables and databases
	// can be set up before the first deploy. The service appears on deploy.
	if err := ignoreExists(sendJSON(http.MethodPost, "/v1/projects", map[string]string{"name": t.Project, "environment": t.Environment}, nil)); err != nil {
		return err
	}
	if err := ignoreExists(sendJSON(http.MethodPost, t.projectPath()+"/environments", map[string]string{"name": t.Environment}, nil)); err != nil {
		return err
	}
	links := loadLinks()
	links[wd] = t
	if err := saveLinks(links); err != nil {
		return err
	}
	fmt.Printf("Linked %s to %s\n", wd, t)
	return nil
}

// ignoreExists is err, or nil when err says the thing already exists.
func ignoreExists(err error) error {
	if err != nil && strings.Contains(err.Error(), "already") {
		return nil
	}
	return err
}

// unlinkCmd removes the working folder's own link; a parent's link is untouched.
func unlinkCmd([]string) error {
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	links := loadLinks()
	if _, ok := links[wd]; !ok {
		return errors.New("this folder isn't linked (links apply to the exact folder you ran `tarmac link` in)")
	}
	delete(links, wd)
	if err := saveLinks(links); err != nil {
		return err
	}
	fmt.Println("Unlinked", wd)
	return nil
}
