// Command tarmac is the tarmac CLI.
package main

import (
	"bytes"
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

const usageText = `tarmac: deploy apps to tarmac

Most commands act on a project, environment and service, taken from -p/-e/-s,
then from 'tarmac link' for this folder, then defaulting to the folder's name,
the project's default environment, and the folder's name.

account and workspace
  tarmac signup / tarmac login [--email e]      sign in (password from a prompt, or stdin); TARMAC_TOKEN for CI
  tarmac login --github                      sign in with GitHub (enter a code at github.com)
  tarmac logout / tarmac whoami
  tarmac password forgot [--email e]         email a reset link
  tarmac password reset <link>               choose a new password
  tarmac workspace [list | create <name> | use <slug>]
  tarmac members [invite <email> --role developer | role <email> <role> | remove <email>]
  tarmac join <invitation link>
  tarmac tokens [list | create <name> | revoke <id>]   API tokens, e.g. for CI
  tarmac audit [-n 30] [-p project]          who changed what
  tarmac usage [--days 30]                   CPU, memory, egress and storage per service
  tarmac notify [list]                       where the workspace's events go
  tarmac notify add <url> [--events a,b] [-p project] [--name n]   a Slack incoming webhook or a JSON webhook
  tarmac notify test <name> / tarmac notify rm <name>

  tarmac deploy [dir] [--worker]             build and deploy a folder (creates what's missing)
  tarmac deploy --image <image>              deploy a prebuilt public image, e.g. nginx:1.27 (no build)
  tarmac github link owner/repo [--branch b] [--dir d] [--previews] [--wait-for-ci]
                                          deploy on every push (and preview PRs); [skip deploy] skips one
  tarmac github deploy [ref]                 deploy a branch, tag or commit now
  tarmac github [status | repos | unlink]    the workspace's GitHub connection and linked services
  tarmac link [-p project] [-e env] [-s service]   remember them for this folder
  tarmac unlink
  tarmac status                              what this folder deploys to, and how it's doing
  tarmac open                                print the service's dashboard page

projects and environments (name environments whatever you like)
  tarmac projects                            list projects
  tarmac project create <name> [--env first-env]
  tarmac project delete <name> [--yes]
  tarmac env                                 list the project's environments (★ = default)
  tarmac env create <name> [--from env] [--default] [--cluster c]   the cluster: which nodes it runs on
  tarmac env clone <from> <name> [--default] [--data]   copy services, variables and links; fresh
                                          databases, or with --data a copy of their data
  tarmac env rename <name> <new-name>        its apps' URLs follow
  tarmac env default <name>                  short URLs, and used when -e is omitted
  tarmac env delete <name> [--yes]
  tarmac env protect|unprotect <name>        protected: deployments wait for approval, deletes refused
  tarmac env ttl <name> <48h|7d|"">          a preview environment, deleted later ("" = permanent)
  tarmac preview <name> [--from env] [--ttl 48h] [--data]   clone an environment as a self-deleting preview

services
  tarmac services                            list services in the environment
  tarmac service create <name> [--worker | --cron "<schedule>"] [--start "cmd"] [--healthcheck /up]
  tarmac service delete <name> [--yes]
  tarmac config                              show the service's settings
  tarmac config set start|pre-deploy|schedule|healthcheck|port|sleep "<value>"
                                          e.g. pre-deploy "php artisan migrate --force", port 80
                                          (images that ignore $PORT), sleep 10m (scale to zero when idle)
  tarmac volume [add|resize|rm <path>]      persistent directories, e.g. /data (--size GB, --name)

scheduled jobs (cron services; schedules are UTC)
  tarmac runs                                the job's run history
  tarmac run                                 run it now and follow the output

variables (values can reference others: ${{postgres.DATABASE_URL}}, ${{shared.KEY}})
  tarmac vars [--shared | --env-wide]        list (default: everything the service gets)
  tarmac vars set [--shared | --env-wide] KEY=value ...    set and redeploy what it affects
  tarmac vars set KEY                        the value from a hidden prompt, or stdin (< key.pem): not in the arguments
  tarmac vars set --file .env                every KEY=value in a file (- for stdin)
  tarmac vars unset [--shared | --env-wide] KEY ...

databases, caches, queues and storage
  tarmac db types                            engines: postgres, mysql, mongodb, redis, valkey, rabbitmq, seaweedfs (S3)
  tarmac add <engine> [name] [--link service] [--prefix P] [--version v]
                                          same as tarmac db create
  tarmac db info <name>                      connection details
  tarmac db connect <name> [--tunnel]        open psql (or the engine's client) through a tunnel;
                                          --tunnel keeps a local port open for GUI clients
  tarmac db link <name> [--to service] [--prefix P]   give a service its variables, and redeploy
  tarmac db unlink <name> [--from service]
  tarmac db backup <name>                    back up now (Postgres, MySQL)
  tarmac db backups <name>                   list backups
  tarmac db restore <backup> [-e env --into database] [--yes]   replace a database's data
  tarmac db backup-schedule <name> "0 3 * * *" [--keep 7]       scheduled backups (UTC)
  tarmac db settings <name>                  engine settings: eviction, persistence, dead letters, TTLs
  tarmac db set <name> key=value ...         change them (e.g. maxmemory-policy=allkeys-lru)
  tarmac db replicas <name> <count>          Postgres read replicas, at <name>-replica
  tarmac db restart <name>                   start a database again on its data (e.g. after it failed)
  tarmac db failover <name> on|off           promote the read replica if the primary's node goes down (Postgres)
  tarmac db upgrade <name> [--to 18]         the newest image of its version, or a newer major one
  tarmac db password <name>                  a new password; linked services redeploy with it
  tarmac db pitr <name> [on | off]           point-in-time restore: archive the log continuously (Postgres)
  tarmac db restore <name> --to-time "2026-11-04 08:39:09" [--into name] [--to-env env]
                                          a new database with the data as it was then (UTC)

operations
  tarmac shell [--replica n] [-- command]    a shell (or one command) inside the service
  tarmac scale <replicas>                    run N replicas behind the edge router (in place, no restart)
  tarmac autoscale --min 1 --max 5 [--cpu 70] [--rps 50]   follow load between bounds (off: tarmac autoscale off)
  tarmac limits [service] [--cpu 1.5] [--memory 1024]   CPU and memory; 0 is the default (apps 1 vCPU, 512 MB; databases none)
  tarmac domain [add <host> | rm <host>]     custom domains, e.g. shop.localhost or www.example.com
  tarmac ca                                  save the local HTTPS CA and show how to trust it
  tarmac requests [-n 30] [--deployment id]  network logs: recent requests through the edge
  tarmac metrics [--minutes 15]              CPU, memory, requests, p95 latency, 5xx per minute
  tarmac alert add <cpu|memory|error_rate|latency_p95> <threshold> [--for 5] [--webhook url]
  tarmac alerts / tarmac alert rm <id>

deployments
  tarmac deployments                         the service's deployments
  tarmac logs [-f] [--deployment id | --run id]   runtime output
  tarmac logs --search <text> [--since 6h] [--stream stderr] [--all]   search 7 days of output (--all: whole environment)
  tarmac redeploy                            run the live image again with the current config
  tarmac restart [service]                   start it again: a database on its data (e.g. after a failure), an app redeployed
  tarmac rollback <deployment>               restore an earlier image and its exact config
  tarmac cancel <deployment>
  tarmac rebuild                             build the live deployment's source again
  tarmac promote <deployment> --to <env>     rebuild its source in another environment
  tarmac approvals / tarmac approve <deployment> / tarmac reject <deployment>

  tarmac nodes                               the hosts apps run on, by cluster (platform operators)
  tarmac health                              platform health
`

var apiURL = func() string {
	if v := os.Getenv("TARMAC_API_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:8080"
}()

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	http.DefaultClient.Transport = authTransport{http.DefaultTransport}
	commands := map[string]func([]string) error{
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
		"password": passwordCmd, "github": githubCmd, "nodes": nodesCmd, "notify": notifyCmd, "notifications": notifyCmd,
		"deployments": deployments, "logs": logs, "redeploy": redeploy, "restart": restartCmd, "rollback": rollback, "cancel": cancelCmd,
		"health": health,
	}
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

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	return s
}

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
	return json.NewDecoder(resp.Body).Decode(v)
}

func unreachable(err error) error {
	return fmt.Errorf("can't reach the tarmac API at %s (is `just dev` running?): %w", apiURL, err)
}
