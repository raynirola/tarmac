// tarmac env: listing, creating, cloning, renaming, protecting, expiring and
// deleting a project's environments. tarmac preview (deployments.go) clones
// through it.

package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
)

// envUsage is the error tarmac env returns for arguments no verb takes.
const envUsage = `usage:
  tarmac env                                  list the project's environments
  tarmac env create <name> [--from env] [--default]
  tarmac env clone <from> <name> [--default] [--data]   copy services, variables, links (--data: and database data)
  tarmac env rename <name> <new-name>         its apps' URLs follow
  tarmac env default <name>                   make it the default (short URLs, used when -e is omitted)
  tarmac env delete <name> [--yes]
  tarmac env protect|unprotect <name>         protected: deployments wait for approval, deletes refused
  tarmac env ttl <name> <48h|7d|"">           make it a preview that's deleted later ("" = permanent)`

// envArgs is one tarmac env invocation: its positional arguments (the verb
// first), the resolved target and the flags.
type envArgs struct {
	pos               []string
	t                 target
	from, cluster     string
	ttl               string
	makeDefault, data bool
	yes               bool
}

// envNamed is the API path of the environment called name in the target's project.
func (a envArgs) envNamed(name string) string {
	return a.t.projectPath() + "/environments/" + url.PathEscape(name)
}

// envVerbs are tarmac env's verbs, tried in order; no arguments means list.
var envVerbs = []verb[envArgs]{
	{func(pos []string) bool { return len(pos) == 0 || (pos[0] == "list" && len(pos) == 1) }, envList},
	{func(pos []string) bool { return argsN(2, "create")(pos) || argsN(3, "clone")(pos) }, envCreate},
	{argsN(3, "rename"), envRename},
	{argsN(2, "protect", "unprotect"), envProtect},
	{argsN(3, "ttl"), envTTL},
	{argsN(2, "default"), envDefault},
	{argsN(2, "delete"), envDelete},
}

// envCmd runs tarmac env <verb>, or returns envUsage for arguments no verb takes.
func envCmd(args []string) error {
	flags := flag.NewFlagSet("env", flag.ExitOnError)
	tf := addTargetFlags(flags)
	from := flags.String("from", "", "environment to clone services, variables and links from")
	makeDefault := flags.Bool("default", false, "make the new environment the project's default")
	clusterFlag := flags.String("cluster", "", "the nodes it runs on (default: the platform's default cluster; see tarmac nodes)")
	ttl := flags.String("ttl", "", "make it a preview environment, deleted after this long (e.g. 48h, 7d)")
	data := flags.Bool("data", false, "clone: copy the databases' data too (Postgres, MySQL), not just empty ones")
	yes := flags.Bool("yes", false, "don't ask for confirmation")
	pos := parseFlags(flags, args)
	a := envArgs{pos: pos, t: tf.resolve("."), from: *from, cluster: *clusterFlag, ttl: *ttl,
		makeDefault: *makeDefault, data: *data, yes: *yes}
	return runVerb(envVerbs, pos, a, errors.New(envUsage))
}

// envList lists the project's environments.
func envList(a envArgs) error {
	var p project
	if err := getJSON(a.t.projectPath(), &p); err != nil {
		return err
	}
	tw := table()
	fmt.Fprintln(tw, "ENVIRONMENT\tDEFAULT\tPROTECTED\tEXPIRES\tCLUSTER\tSERVICES")
	for _, e := range p.Environments {
		def, prot := "", ""
		if e.Default {
			def = "★"
		}
		if e.Protected {
			prot = "🔒"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n", e.Name, def, prot, orDash(e.ExpiresAt), e.Cluster, len(e.Services))
	}
	return tw.Flush()
}

// envCreate runs tarmac env create <name> and tarmac env clone <from> <name>:
// a new environment, empty or (cloned, or with --from) a copy of another's
// services, variables and links.
func envCreate(a envArgs) error {
	t, pos := a.t, a.pos
	name, src := pos[1], a.from
	if pos[0] == "clone" {
		name, src = pos[2], pos[1]
	}
	var e environment
	if err := sendJSON(http.MethodPost, t.projectPath()+"/environments",
		map[string]any{"name": name, "from": src, "default": a.makeDefault, "ttl": a.ttl, "cluster": a.cluster, "data": a.data}, &e); err != nil {
		return err
	}
	note := ""
	if e.Default {
		note = " (now the default)"
	}
	if e.ExpiresAt != "" {
		note += " (a preview: deleted " + e.ExpiresAt + ")"
	}
	fmt.Printf("Created environment %s in %s%s.\n", e.Name, t.Project, note)
	if src != "" {
		if a.data {
			fmt.Printf("Copied %s's services, variables and links; its databases are provisioning, then get a copy of %s's data.\n", src, src)
		} else {
			fmt.Printf("Copied %s's services, variables and links; its databases are provisioning fresh and empty.\n", src)
		}
		fmt.Printf("Deploy apps into it with: tarmac deploy -e %s\n", e.Name)
	}
	return nil
}

// envRename renames an environment and moves the folder links that named it.
func envRename(a envArgs) error {
	t := a.t
	old, name := a.pos[1], a.pos[2]
	if err := sendJSON(http.MethodPatch, a.envNamed(old), map[string]string{"name": name}, nil); err != nil {
		return err
	}
	// Keep folders linked to the old name working.
	links := loadLinks()
	for dir, l := range links {
		if l.Project == t.Project && l.Environment == old {
			l.Environment = name
			links[dir] = l
		}
	}
	if err := saveLinks(links); err != nil {
		return err
	}
	fmt.Printf("Renamed %s/%s to %s; its apps' URLs moved with it.\n", t.Project, old, name)
	return nil
}

// envProtect runs tarmac env protect and tarmac env unprotect.
func envProtect(a envArgs) error {
	verb, name := a.pos[0], a.pos[1]
	if err := sendJSON(http.MethodPatch, a.envNamed(name), map[string]bool{"protected": verb == "protect"}, nil); err != nil {
		return err
	}
	if verb == "protect" {
		fmt.Printf("%s/%s is protected: deployments wait for approval (tarmac approve), and deletes are refused.\n", a.t.Project, name)
	} else {
		fmt.Printf("%s/%s is no longer protected.\n", a.t.Project, name)
	}
	return nil
}

// envTTL makes an environment a preview deleted after a while, or ("") permanent.
func envTTL(a envArgs) error {
	name := a.pos[1]
	var e environment
	if err := sendJSON(http.MethodPatch, a.envNamed(name), map[string]string{"ttl": a.pos[2]}, &e); err != nil {
		return err
	}
	if e.ExpiresAt == "" {
		fmt.Printf("%s/%s is now permanent.\n", a.t.Project, name)
	} else {
		fmt.Printf("%s/%s will be deleted %s.\n", a.t.Project, name, e.ExpiresAt)
	}
	return nil
}

// envDefault makes an environment the project's default.
func envDefault(a envArgs) error {
	name := a.pos[1]
	if err := sendJSON(http.MethodPatch, a.envNamed(name), map[string]bool{"default": true}, nil); err != nil {
		return err
	}
	fmt.Printf("%s is now %s's default environment; its apps have the short URLs.\n", name, a.t.Project)
	return nil
}

// envDelete deletes an environment and everything in it, after confirmation.
func envDelete(a envArgs) error {
	name := a.pos[1]
	if err := confirm("This deletes "+a.t.Project+"/"+name+" with all its services and their data.", name, a.yes); err != nil {
		return err
	}
	if err := sendJSON(http.MethodDelete, a.envNamed(name), nil, nil); err != nil {
		return err
	}
	fmt.Println("Deleted environment", name)
	return nil
}
