// Projects and services as the API reports them, and the commands that list,
// create and delete them: tarmac status, open, projects, project, services,
// service and health. Environments are in env.go, a service's settings in
// config.go.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

// service is a service (an app, worker, cron job or database), as the API reports it.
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
	Live           *deployment       `json:"live"`
	Latest         *deployment       `json:"latest"`
	UsedBy         []string          `json:"used_by"`
	AddedVars      []string          `json:"added_variables"`
	KeptVars       []string          `json:"kept_variables"`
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

	Pending []customDomain `json:"pending_domains"` // custom domains waiting for their TXT record
}

// environment is one of a project's environments, with its services.
type environment struct {
	Name      string    `json:"name"`
	Default   bool      `json:"default"`
	Protected bool      `json:"protected"`
	ExpiresAt string    `json:"expires_at"`
	Cluster   string    `json:"cluster"`
	Services  []service `json:"services"`
}

// project is a project with its environments.
type project struct {
	Name         string        `json:"name"`
	Environments []environment `json:"environments"`
}

// table is a writer that aligns tab-separated columns on stdout; callers Flush it.
func table() *tabwriter.Writer { return tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0) }

// ago says how long ago an RFC 3339 timestamp was ("just now", "5m ago", or a
// date after a day), or returns ts unchanged if it doesn't parse.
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

// status prints what this folder deploys to and how that service is doing. A
// service that can't be fetched is reported, not returned as an error.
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
	if len(svc.UsedBy) > 0 {
		fmt.Printf("Used by:  %s\n", strings.Join(svc.UsedBy, ", "))
	}
	fmt.Printf("Dashboard: %s/p/%s/%s/%s\n", apiURL, t.Project, t.Environment, t.Service)
	return nil
}

// openCmd prints the URL of the service's dashboard page.
func openCmd(args []string) error {
	flags := flag.NewFlagSet("open", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	t := tf.resolve(".")
	fmt.Printf("%s/p/%s/%s/%s\n", apiURL, url.PathEscape(t.Project), url.PathEscape(t.Environment), url.PathEscape(t.Service))
	return nil
}

// projects lists the workspace's projects and their environments.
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

// projectCmd creates a project with its first environment, or deletes one
// after confirmation.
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

// services lists the services in the target's environment.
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

// serviceCmd creates an app, worker or cron service without deploying it, or
// deletes one after confirmation.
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

// health prints the API's health check, and fails unless it answers 200.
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
