package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

type service struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	Engine       string `json:"engine"`
	Version      string `json:"version"`
	Status       string `json:"status"`
	Error        string `json:"error"`
	URL          string `json:"url"`
	PrivateHost  string `json:"private_host"`
	StartCommand string `json:"start_command"`
	PreDeploy    string `json:"pre_deploy"`
	Schedule     string `json:"schedule"`
	Healthcheck  string `json:"healthcheck_path"`
	NextRun      string `json:"next_run"`
	Volumes      []struct {
		Path string `json:"path"`
	} `json:"volumes"`
	Live   *deployment `json:"live"`
	Latest *deployment `json:"latest"`
	Links  []struct {
		Target, Engine, Prefix string
	} `json:"links"`
	LinkedBy       []string          `json:"linked_by"`
	Domains        []string          `json:"domains"`
	Replicas       int               `json:"replicas"`
	Port           int               `json:"port"`
	MinReplicas    int               `json:"min_replicas"`
	MaxReplicas    int               `json:"max_replicas"`
	TargetCPU      int               `json:"target_cpu"`
	TargetRPS      int               `json:"target_rps"`
	SleepAfter     int               `json:"sleep_after_s"`
	Sleeping       bool              `json:"sleeping"`
	BackupSchedule string            `json:"backup_schedule"`
	ReadReplicas   int               `json:"read_replicas"`
	PITR           bool              `json:"pitr"`
	Failover       bool              `json:"failover"`
	CPULimit       float64           `json:"cpu_limit"`
	MemoryLimitMB  int               `json:"memory_limit_mb"`
	Settings       map[string]string `json:"settings"`
	SettingDefs    []struct {
		Key, Description, Default string
		Choices                   []string
	} `json:"setting_defs"`
	BackupRetention int    `json:"backup_retention"`
	ConnURL         string `json:"connection_url"`
}

type environment struct {
	Name      string    `json:"name"`
	Default   bool      `json:"default"`
	Protected bool      `json:"protected"`
	ExpiresAt string    `json:"expires_at"`
	Cluster   string    `json:"cluster"`
	Services  []service `json:"services"`
}

type project struct {
	Name         string        `json:"name"`
	Environments []environment `json:"environments"`
}

func table() *tabwriter.Writer { return tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0) }

func ago(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	switch d := time.Since(t); {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return t.Format("Jan 2")
}

func status(args []string) error {
	flags := flag.NewFlagSet("status", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	t := tf.resolve(".")
	fmt.Printf("Target:   %s\n", t)
	var svc service
	if err := getJSON(t.servicePath(), &svc); err != nil {
		fmt.Printf("Status:   %v\n(`tarmac deploy` creates it)\n", err)
		return nil
	}
	fmt.Printf("Type:     %s%s\n", svc.Type, strings.TrimSpace(" "+svc.Engine+" "+svc.Version))
	fmt.Printf("Status:   %s\n", svc.Status)
	if svc.URL != "" {
		fmt.Printf("URL:      %s\n", svc.URL)
	}
	fmt.Printf("Private:  %s (within %s)\n", svc.PrivateHost, t.Environment)
	if svc.Live != nil {
		fmt.Printf("Live:     %s, deployed %s\n", svc.Live.ID, ago(svc.Live.CreatedAt))
	}
	for _, l := range svc.Links {
		as := ""
		if l.Prefix != "" {
			as = " as " + l.Prefix + "_*"
		}
		fmt.Printf("Linked:   %s (%s)%s\n", l.Target, l.Engine, as)
	}
	fmt.Printf("Dashboard: %s/p/%s/%s/%s\n", apiURL, t.Project, t.Environment, t.Service)
	return nil
}

func openCmd(args []string) error {
	flags := flag.NewFlagSet("open", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	t := tf.resolve(".")
	fmt.Printf("%s/p/%s/%s/%s\n", apiURL, url.PathEscape(t.Project), url.PathEscape(t.Environment), url.PathEscape(t.Service))
	return nil
}

func projects([]string) error {
	var ps []project
	if err := getJSON("/v1/projects", &ps); err != nil {
		return err
	}
	if len(ps) == 0 {
		fmt.Println("No projects yet. Run `tarmac deploy` in an app folder.")
		return nil
	}
	tw := table()
	fmt.Fprintln(tw, "PROJECT\tENVIRONMENTS")
	for _, p := range ps {
		var envs []string
		for _, e := range p.Environments {
			envs = append(envs, e.Name)
		}
		fmt.Fprintf(tw, "%s\t%s\n", p.Name, strings.Join(envs, ", "))
	}
	return tw.Flush()
}

func projectCmd(args []string) error {
	flags := flag.NewFlagSet("project", flag.ExitOnError)
	yes := flags.Bool("yes", false, "don't ask for confirmation")
	env := flags.String("env", "production", "name of the project's first environment")
	pos := parseFlags(flags, args)
	if len(pos) != 2 || (pos[0] != "create" && pos[0] != "delete") {
		return errors.New("usage: tarmac project create <name> [--env first-env] | tarmac project delete <name> [--yes]")
	}
	name := pos[1]
	if pos[0] == "create" {
		var p project
		if err := sendJSON(http.MethodPost, "/v1/projects", map[string]string{"name": name, "environment": *env}, &p); err != nil {
			return err
		}
		fmt.Printf("Created project %s with environment %s (its default).\n", p.Name, *env)
		return nil
	}
	if err := confirm("This deletes "+name+": every environment, service, deployment and database with its data.", name, *yes); err != nil {
		return err
	}
	if err := sendJSON(http.MethodDelete, "/v1/projects/"+url.PathEscape(name), nil, nil); err != nil {
		return err
	}
	fmt.Println("Deleted project", name)
	return nil
}

const envUsage = `usage:
  tarmac env                                  list the project's environments
  tarmac env create <name> [--from env] [--default]
  tarmac env clone <from> <name> [--default] [--data]   copy services, variables, links (--data: and database data)
  tarmac env rename <name> <new-name>         its apps' URLs follow
  tarmac env default <name>                   make it the default (short URLs, used when -e is omitted)
  tarmac env delete <name> [--yes]
  tarmac env protect|unprotect <name>         protected: deployments wait for approval, deletes refused
  tarmac env ttl <name> <48h|7d|"">           make it a preview that's deleted later ("" = permanent)`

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
	t := tf.resolve(".")
	verb := "list"
	if len(pos) > 0 {
		verb = pos[0]
	}
	envPath := func(name string) string { return t.projectPath() + "/environments/" + url.PathEscape(name) }

	switch {
	case verb == "list" && len(pos) <= 1:
		var p project
		if err := getJSON(t.projectPath(), &p); err != nil {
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

	case verb == "create" && len(pos) == 2, verb == "clone" && len(pos) == 3:
		name, src := pos[1], *from
		if verb == "clone" {
			name, src = pos[2], pos[1]
		}
		var e environment
		if err := sendJSON(http.MethodPost, t.projectPath()+"/environments",
			map[string]any{"name": name, "from": src, "default": *makeDefault, "ttl": *ttl, "cluster": *clusterFlag, "data": *data}, &e); err != nil {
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
			if *data {
				fmt.Printf("Copied %s's services, variables and links; its databases are provisioning, then get a copy of %s's data.\n", src, src)
			} else {
				fmt.Printf("Copied %s's services, variables and links; its databases are provisioning fresh and empty.\n", src)
			}
			fmt.Printf("Deploy apps into it with: tarmac deploy -e %s\n", e.Name)
		}
		return nil

	case verb == "rename" && len(pos) == 3:
		old, name := pos[1], pos[2]
		if err := sendJSON(http.MethodPatch, envPath(old), map[string]string{"name": name}, nil); err != nil {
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

	case (verb == "protect" || verb == "unprotect") && len(pos) == 2:
		if err := sendJSON(http.MethodPatch, envPath(pos[1]), map[string]bool{"protected": verb == "protect"}, nil); err != nil {
			return err
		}
		if verb == "protect" {
			fmt.Printf("%s/%s is protected: deployments wait for approval (tarmac approve), and deletes are refused.\n", t.Project, pos[1])
		} else {
			fmt.Printf("%s/%s is no longer protected.\n", t.Project, pos[1])
		}
		return nil

	case verb == "ttl" && len(pos) == 3:
		var e environment
		if err := sendJSON(http.MethodPatch, envPath(pos[1]), map[string]string{"ttl": pos[2]}, &e); err != nil {
			return err
		}
		if e.ExpiresAt == "" {
			fmt.Printf("%s/%s is now permanent.\n", t.Project, pos[1])
		} else {
			fmt.Printf("%s/%s will be deleted %s.\n", t.Project, pos[1], e.ExpiresAt)
		}
		return nil

	case verb == "default" && len(pos) == 2:
		if err := sendJSON(http.MethodPatch, envPath(pos[1]), map[string]bool{"default": true}, nil); err != nil {
			return err
		}
		fmt.Printf("%s is now %s's default environment; its apps have the short URLs.\n", pos[1], t.Project)
		return nil

	case verb == "delete" && len(pos) == 2:
		name := pos[1]
		if err := confirm("This deletes "+t.Project+"/"+name+" with all its services and their data.", name, *yes); err != nil {
			return err
		}
		if err := sendJSON(http.MethodDelete, envPath(name), nil, nil); err != nil {
			return err
		}
		fmt.Println("Deleted environment", name)
		return nil
	}
	return errors.New(envUsage)
}

func services(args []string) error {
	flags := flag.NewFlagSet("services", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	t := tf.resolve(".")
	var e environment
	if err := getJSON(t.envPath(), &e); err != nil {
		return err
	}
	if len(e.Services) == 0 {
		fmt.Printf("No services in %s/%s yet.\n", t.Project, t.Environment)
		return nil
	}
	tw := table()
	fmt.Fprintln(tw, "SERVICE\tTYPE\tSTATUS\tURL / PRIVATE ADDRESS")
	for _, s := range e.Services {
		addr := s.PrivateHost
		if s.URL != "" && s.Live != nil {
			addr = s.URL
		}
		typ := s.Type
		if s.Engine != "" {
			typ += " (" + s.Engine + " " + s.Version + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, typ, s.Status, addr)
	}
	return tw.Flush()
}

func serviceCmd(args []string) error {
	flags := flag.NewFlagSet("service", flag.ExitOnError)
	tf := addTargetFlags(flags)
	worker := flags.Bool("worker", false, "a worker (no HTTP) instead of an app")
	schedule := flags.String("cron", "", `a scheduled job on this schedule (UTC), e.g. "*/5 * * * *" or @daily`)
	start := flags.String("start", "", "start command (for a job: the command each run executes)")
	healthcheck := flags.String("healthcheck", "", "path an app must answer with 2xx/3xx before it goes live, e.g. /up")
	yes := flags.Bool("yes", false, "don't ask for confirmation")
	pos := parseFlags(flags, args)
	if len(pos) != 2 || (pos[0] != "create" && pos[0] != "delete") {
		return errors.New(`usage: tarmac service create <name> [--worker | --cron "<schedule>"] [--start "cmd"] [--healthcheck /path]
       tarmac service delete <name> [--yes]`)
	}
	t := tf.resolve(".")
	t.Service = pos[1]
	if pos[0] == "delete" {
		if err := confirm("This deletes "+t.String()+" and everything it runs.", t.Service, *yes); err != nil {
			return err
		}
		if err := sendJSON(http.MethodDelete, t.servicePath(), nil, nil); err != nil {
			return err
		}
		fmt.Println("Deleted service", t)
		return nil
	}
	typ := "app"
	switch {
	case *worker && *schedule != "":
		return errors.New("pick one of --worker and --cron")
	case *worker:
		typ = "worker"
	case *schedule != "":
		typ = "cron"
	}
	var svc service
	if err := sendJSON(http.MethodPost, t.envPath()+"/services", map[string]string{"name": t.Service, "type": typ,
		"start_command": *start, "schedule": *schedule, "healthcheck_path": *healthcheck}, &svc); err != nil {
		return err
	}
	fmt.Printf("Created %s %s. Deploy it with: tarmac deploy -s %s\n", svc.Type, t, svc.Name)
	return nil
}

func configCmd(args []string) error {
	flags := flag.NewFlagSet("config", flag.ExitOnError)
	tf := addTargetFlags(flags)
	pos := parseFlags(flags, args)
	t := tf.resolve(".")
	var svc service
	if len(pos) == 0 {
		if err := getJSON(t.servicePath(), &svc); err != nil {
			return err
		}
	} else {
		usage := errors.New(`usage: tarmac config set start|pre-deploy|schedule|healthcheck|port|sleep "<value>" (empty to clear)`)
		if len(pos) < 2 || pos[0] != "set" {
			return usage
		}
		value := strings.Join(pos[2:], " ")
		var body map[string]any
		switch pos[1] {
		case "port": // the port the app listens on, for images that ignore $PORT
			n := 0
			if value != "" {
				var err error
				if n, err = strconv.Atoi(value); err != nil {
					return errors.New("usage: tarmac config set port <1-65535> (empty: $PORT, 8080)")
				}
			}
			body = map[string]any{"port": n}
		case "sleep": // scale to zero after this long without requests
			secs := 0
			if value != "" && value != "off" && value != "never" {
				d, err := time.ParseDuration(value)
				if err != nil {
					return errors.New("usage: tarmac config set sleep <10m | 1h | off>")
				}
				secs = int(d.Seconds())
			}
			body = map[string]any{"sleep_after_s": secs}
		default:
			field, ok := map[string]string{"start": "start_command", "pre-deploy": "pre_deploy",
				"schedule": "schedule", "healthcheck": "healthcheck_path"}[pos[1]]
			if !ok {
				return usage
			}
			body = map[string]any{field: value}
		}
		if err := sendJSON(http.MethodPatch, t.servicePath(), body, &svc); err != nil {
			return err
		}
		if pos[1] == "sleep" {
			fmt.Println("Saved; it applies now.")
		} else if pos[1] == "schedule" {
			fmt.Println("Saved; it applies from the next minute.")
		} else {
			fmt.Println("Saved; it applies from the next deploy (`tarmac redeploy` to apply it now).")
		}
	}
	orNone := func(s string) string {
		if s == "" {
			return "(default)"
		}
		return s
	}
	fmt.Printf("type:        %s\nstart:       %s\npre-deploy:  %s\n", svc.Type, orNone(svc.StartCommand), orNone(svc.PreDeploy))
	if svc.Type == "cron" {
		fmt.Printf("schedule:    %s (UTC)\nnext run:    %s\n", svc.Schedule, orNone(svc.NextRun))
	}
	if svc.Type == "app" {
		fmt.Printf("healthcheck: %s\n", orNone(svc.Healthcheck))
		port := "$PORT (8080)"
		if svc.Port > 0 {
			port = strconv.Itoa(svc.Port)
		}
		sleep := "never"
		if svc.SleepAfter > 0 {
			sleep = "after " + (time.Duration(svc.SleepAfter) * time.Second).String() + " without requests"
			if svc.Sleeping {
				sleep += " (asleep now; the next request wakes it)"
			}
		}
		fmt.Printf("port:        %s\nsleep:       %s\n", port, sleep)
	}
	if svc.MaxReplicas > 0 {
		fmt.Printf("autoscale:   %s\n", autoscaleText(svc))
	}
	for _, v := range svc.Volumes {
		fmt.Printf("volume:      %s\n", v.Path)
	}
	return nil
}

func health([]string) error {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(apiURL + "/healthz")
	if err != nil {
		return unreachable(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	fmt.Printf("%s %s", resp.Status, body)
	if resp.StatusCode != http.StatusOK {
		return errors.New("platform unhealthy")
	}
	return nil
}
