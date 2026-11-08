// Day-2 operations: shell, domains, scaling, resource limits, network logs,
// metrics, alerts, the local HTTPS CA and the platform's nodes.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

// shell opens an interactive shell in the service, or runs `tarmac shell -- <command>`.
// The API refuses databases, saying to use `tarmac db connect`.
func shell(args []string) error {
	var command []string
	for i, a := range args {
		if a == "--" {
			args, command = args[:i], args[i+1:]
			break
		}
	}
	flags := flag.NewFlagSet("shell", flag.ExitOnError)
	tf := addTargetFlags(flags)
	replica := flags.Int("replica", 0, "which replica to attach to")
	parseFlags(flags, args)
	t := tf.resolve(".")

	stdin := int(os.Stdin.Fd())
	tty := term.IsTerminal(stdin) && term.IsTerminal(int(os.Stdout.Fd()))
	q := url.Values{"replica": {strconv.Itoa(*replica)}, "cmd": {strings.Join(command, " ")}}
	if tty {
		cols, rows, _ := term.GetSize(int(os.Stdout.Fd()))
		q.Set("tty", "1")
		q.Set("rows", strconv.Itoa(rows))
		q.Set("cols", strconv.Itoa(cols))
	}
	req, err := http.NewRequest(http.MethodPost, apiURL+t.servicePath()+"/shell?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tarmac-shell")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return unreachable(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return decode(resp, nil)
	}
	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		return errors.New("couldn't open a shell; try again in a moment")
	}
	defer conn.Close()
	if tty {
		old, err := term.MakeRaw(stdin)
		if err != nil {
			return err
		}
		defer term.Restore(stdin, old)
		go io.Copy(conn, os.Stdin)
	}
	_, err = io.Copy(os.Stdout, conn)
	return err
}

// customDomain is a custom domain as the API returns it; a pending one comes with the
// TXT record that verifies it.
type customDomain struct {
	Hostname string `json:"hostname"`
	Verified bool   `json:"verified"`
	URL      string `json:"url"`
	HTTPSURL string `json:"https_url"`
	TXTName  string `json:"txt_name"`
	TXTValue string `json:"txt_value"`
}

// printTXT tells how to verify a pending domain.
func printTXT(d customDomain) {
	fmt.Printf("To verify it, add this DNS record, then run: tarmac domain verify %s\n", d.Hostname)
	fmt.Printf("  TXT  %s  %s\n", d.TXTName, d.TXTValue)
	fmt.Println("It's also checked every few minutes, and served once verified.")
}

// domainCmd lists the service's generated and custom domains, adds, verifies or
// removes one.
func domainCmd(args []string) error {
	flags := flag.NewFlagSet("domain", flag.ExitOnError)
	tf := addTargetFlags(flags)
	pos := parseFlags(flags, args)
	t := tf.resolve(".")
	switch {
	case len(pos) == 0 || pos[0] == "list":
		var svc service
		if err := getJSON(t.servicePath(), &svc); err != nil {
			return err
		}
		if svc.URL != "" {
			fmt.Printf("%s\t(generated)\n", strings.TrimPrefix(svc.URL, "http://"))
		}
		for _, d := range svc.Domains {
			fmt.Println(d)
		}
		for _, d := range svc.Pending {
			fmt.Printf("%s\t(not verified: TXT %s %s)\n", d.Hostname, d.TXTName, d.TXTValue)
		}
		return nil
	case pos[0] == "add" && len(pos) == 2:
		var d customDomain
		if err := sendJSON(http.MethodPost, t.servicePath()+"/domains", map[string]string{"hostname": pos[1]}, &d); err != nil {
			return err
		}
		if d.Verified {
			fmt.Printf("Added %s to %s: %s and %s\n", d.Hostname, t, d.URL, d.HTTPSURL)
			return nil
		}
		fmt.Printf("Added %s to %s. Point its DNS at the same address as the service's generated domain.\n", d.Hostname, t)
		printTXT(d)
		return nil
	case pos[0] == "verify" && len(pos) == 2:
		var d customDomain
		if err := sendJSON(http.MethodPost, t.servicePath()+"/domains/"+url.PathEscape(pos[1])+"/verify", nil, &d); err != nil {
			return err
		}
		fmt.Printf("Verified %s: %s and %s\n", d.Hostname, d.URL, d.HTTPSURL)
		return nil
	case pos[0] == "rm" && len(pos) == 2:
		if err := sendJSON(http.MethodDelete, t.servicePath()+"/domains/"+url.PathEscape(pos[1]), nil, nil); err != nil {
			return err
		}
		fmt.Printf("Removed %s from %s\n", pos[1], t)
		return nil
	}
	return errors.New("usage: tarmac domain [list | add <hostname> | verify <hostname> | rm <hostname>]")
}

// scale sets the replica count and redeploys if the service is live.
func scale(args []string) error {
	flags := flag.NewFlagSet("scale", flag.ExitOnError)
	tf := addTargetFlags(flags)
	pos := parseFlags(flags, args)
	n, err := strconv.Atoi(strings.Join(pos, ""))
	if len(pos) != 1 || err != nil {
		return errors.New("usage: tarmac scale <replicas>")
	}
	t := tf.resolve(".")
	fmt.Printf("Scaling %s to %d replica(s)...\n", t, n)
	var svc service
	if err := sendJSON(http.MethodPost, t.servicePath()+"/scale", map[string]int{"replicas": n}, &svc); err != nil {
		return err
	}
	if svc.Live == nil {
		fmt.Printf("%s will run %d replica(s) from its first deploy.\n", t, n)
		return nil
	}
	fmt.Printf("✓ %s runs %d replica(s), with no restart.\n", t, n)
	return nil
}

// autoscale sets autoscaling bounds and targets, or turns it off.
func autoscale(args []string) error {
	flags := flag.NewFlagSet("autoscale", flag.ExitOnError)
	tf := addTargetFlags(flags)
	lo := flags.Int("min", 1, "fewest replicas")
	hi := flags.Int("max", 0, "most replicas")
	cpu := flags.Int("cpu", 0, "target CPU per replica, % of its limit (default 70)")
	rps := flags.Int("rps", 0, "target requests per second per replica (apps; default: CPU only)")
	pos := parseFlags(flags, args)
	usage := errors.New("usage: tarmac autoscale --min 1 --max 5 [--cpu 70] [--rps 50] | tarmac autoscale off | tarmac autoscale")
	t := tf.resolve(".")
	var svc service
	switch {
	case len(pos) == 1 && pos[0] == "off":
		if err := sendJSON(http.MethodPatch, t.servicePath(), map[string]int{"max_replicas": 0}, &svc); err != nil {
			return err
		}
		fmt.Printf("Autoscaling is off; %s stays at %d replica(s).\n", t, max(svc.Replicas, 1))
		return nil
	case len(pos) > 0:
		return usage
	case *hi == 0:
		if err := getJSON(t.servicePath(), &svc); err != nil {
			return err
		}
		if svc.MaxReplicas == 0 {
			fmt.Printf("Autoscaling is off for %s (%d replica(s)). Turn it on with --min and --max.\n", t, max(svc.Replicas, 1))
			return nil
		}
	default:
		if err := sendJSON(http.MethodPatch, t.servicePath(), map[string]int{"min_replicas": *lo, "max_replicas": *hi,
			"target_cpu": *cpu, "target_rps": *rps}, &svc); err != nil {
			return err
		}
	}
	fmt.Printf("%s autoscales: %s; now at %d replica(s).\n", t, autoscaleText(svc), max(svc.Replicas, 1))
	return nil
}

// autoscaleText describes a service's autoscaling bounds and targets.
func autoscaleText(svc service) string {
	cpu := cmpOr(svc.TargetCPU, 70)
	text := fmt.Sprintf("%d to %d replicas, aiming for %d%% CPU", max(svc.MinReplicas, 1), svc.MaxReplicas, cpu)
	if svc.TargetRPS > 0 {
		text += fmt.Sprintf(" and %d requests/s per replica", svc.TargetRPS)
	}
	return text
}

// cmpOr is v, or fallback when v is 0.
func cmpOr(v, fallback int) int {
	if v == 0 {
		return fallback
	}
	return v
}

// limits shows a service's CPU and memory limits, or sets them with --cpu and
// --memory (0 restores the default).
func limits(args []string) error {
	flags := flag.NewFlagSet("limits", flag.ExitOnError)
	tf := addTargetFlags(flags)
	cpu := flags.Float64("cpu", -1, "vCPU, e.g. 0.5 or 2 (0: the default)")
	mem := flags.Int("memory", -1, "memory in MB (0: the default)")
	pos := parseFlags(flags, args)
	if len(pos) > 1 {
		return errors.New("usage: tarmac limits [service] [--cpu 1.5] [--memory 1024]")
	}
	t := tf.resolve(".")
	if len(pos) == 1 {
		t.Service = pos[0]
	}
	req := map[string]any{}
	if *cpu >= 0 {
		req["cpu_limit"] = *cpu
	}
	if *mem >= 0 {
		req["memory_limit_mb"] = *mem
	}
	var svc service
	var err error
	if len(req) == 0 {
		err = getJSON(t.servicePath(), &svc)
	} else {
		err = sendJSON(http.MethodPatch, t.servicePath(), req, &svc)
	}
	if err != nil {
		return err
	}
	c, m := "no CPU limit", "no memory limit"
	if svc.Engine == "" { // apps, workers and jobs: 1 vCPU and 512 MB unless set
		c, m = "1 vCPU (default)", "512 MB (default)"
	}
	if svc.CPULimit > 0 {
		c = strconv.FormatFloat(svc.CPULimit, 'f', -1, 64) + " vCPU"
	}
	if svc.MemoryLimitMB > 0 {
		m = strconv.Itoa(svc.MemoryLimitMB) + " MB"
	}
	if len(req) > 0 {
		fmt.Print("✓ ")
	}
	fmt.Printf("%s: %s, %s\n", t.Service, c, m)
	return nil
}

// requests prints the service's recent requests through the edge router, oldest first.
func requests(args []string) error {
	flags := flag.NewFlagSet("requests", flag.ExitOnError)
	tf := addTargetFlags(flags)
	limit := flags.Int("n", 30, "how many")
	dep := flags.String("deployment", "", "only this deployment's requests")
	parseFlags(flags, args)
	t := tf.resolve(".")
	var logs []struct {
		TS, Host, Method, Path, Upstream string
		Status                           int
		DurationMS                       float64 `json:"duration_ms"`
		TLS                              bool
	}
	q := url.Values{"limit": {strconv.Itoa(*limit)}, "deployment": {*dep}}
	if err := getJSON(t.servicePath()+"/requests?"+q.Encode(), &logs); err != nil {
		return err
	}
	if len(logs) == 0 {
		fmt.Printf("No requests to %s yet.\n", t)
		return nil
	}
	tw := table()
	fmt.Fprintln(tw, "TIME (UTC)\tSTATUS\tDURATION\tREQUEST\tHOST")
	for i := len(logs) - 1; i >= 0; i-- {
		l := logs[i]
		scheme := "http"
		if l.TLS {
			scheme = "https"
		}
		fmt.Fprintf(tw, "%s\t%d\t%.1fms\t%s %s\t%s://%s\n", l.TS, l.Status, l.DurationMS, l.Method, l.Path, scheme, l.Host)
	}
	return tw.Flush()
}

// metrics prints the service's per-minute CPU, memory, requests, p95 latency and 5xx count.
func metrics(args []string) error {
	flags := flag.NewFlagSet("metrics", flag.ExitOnError)
	tf := addTargetFlags(flags)
	minutes := flags.Int("minutes", 15, "how far back")
	parseFlags(flags, args)
	t := tf.resolve(".")
	var points []struct {
		T        int64   `json:"t"`
		CPU      float64 `json:"cpu_pct"`
		MemoryMB float64 `json:"memory_mb"`
		Requests int     `json:"requests"`
		Errors   int     `json:"errors"`
		P95MS    float64 `json:"p95_ms"`
	}
	if err := getJSON(fmt.Sprintf("%s/metrics?minutes=%d", t.servicePath(), *minutes), &points); err != nil {
		return err
	}
	tw := table()
	fmt.Fprintln(tw, "MINUTE (UTC)\tCPU\tMEMORY\tREQUESTS\tP95\t5XX")
	for _, p := range points {
		fmt.Fprintf(tw, "%s\t%.1f%%\t%.0f MB\t%d\t%.0f ms\t%d\n",
			time.Unix(p.T, 0).UTC().Format("15:04"), p.CPU, p.MemoryMB, p.Requests, p.P95MS, p.Errors)
	}
	return tw.Flush()
}

// alertCmd lists the service's alert rules with their state, adds one, or removes one.
func alertCmd(args []string) error {
	flags := flag.NewFlagSet("alert", flag.ExitOnError)
	tf := addTargetFlags(flags)
	window := flags.Int("for", 5, "minutes the metric is averaged over")
	webhook := flags.String("webhook", "", "URL to POST to when the alert fires or resolves (e.g. a Slack incoming webhook)")
	pos := parseFlags(flags, args)
	t := tf.resolve(".")
	path := t.servicePath() + "/alerts"
	switch {
	case len(pos) == 0 || pos[0] == "list":
		var rules []struct {
			ID, Metric, Unit, State string
			Threshold               float64
			Window                  int      `json:"window_minutes"`
			Last                    *float64 `json:"last_value"`
			Webhook                 string   `json:"webhook_url"`
		}
		if err := getJSON(path, &rules); err != nil {
			return err
		}
		if len(rules) == 0 {
			fmt.Printf("No alerts on %s. Add one: tarmac alert add cpu 80 --for 5\n", t)
			return nil
		}
		tw := table()
		fmt.Fprintln(tw, "ALERT\tRULE\tSTATE\tLAST VALUE\tWEBHOOK")
		for _, r := range rules {
			last := "-"
			if r.Last != nil {
				last = fmt.Sprintf("%.1f", *r.Last)
			}
			fmt.Fprintf(tw, "%s\t%s > %g %s over %dm\t%s\t%s\t%s\n", r.ID, r.Metric, r.Threshold, r.Unit, r.Window, r.State, last, orDash(r.Webhook))
		}
		return tw.Flush()
	case pos[0] == "add" && len(pos) == 3:
		threshold, err := strconv.ParseFloat(pos[2], 64)
		if err != nil {
			return fmt.Errorf("threshold %q isn't a number", pos[2])
		}
		var a struct{ ID string }
		if err := sendJSON(http.MethodPost, path, map[string]any{"metric": pos[1], "threshold": threshold,
			"window_minutes": *window, "webhook_url": *webhook}, &a); err != nil {
			return err
		}
		fmt.Printf("Added alert %s: %s > %g over %d minutes on %s (checked every minute).\n", a.ID, pos[1], threshold, *window, t)
		return nil
	case pos[0] == "rm" && len(pos) == 2:
		if err := sendJSON(http.MethodDelete, path+"/"+url.PathEscape(pos[1]), nil, nil); err != nil {
			return err
		}
		fmt.Println("Removed alert", pos[1])
		return nil
	}
	return errors.New("usage: tarmac alert [list | add <cpu|memory|error_rate|latency_p95> <threshold> [--for minutes] [--webhook url] | rm <id>]")
}

// caCmd saves the edge router's local CA certificate and explains how to trust it.
func caCmd([]string) error {
	resp, err := http.Get(apiURL + "/v1/ca")
	if err != nil {
		return unreachable(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("the HTTPS certificate isn't ready yet; try again in a minute")
	}
	pem, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	file := filepath.Join(home, ".config", "tarmac", "ca.crt")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(file, pem, 0o644); err != nil {
		return err
	}
	fmt.Printf("Saved the local CA certificate to %s\n\n", file)
	fmt.Println("Every app is also served over HTTPS. To get padlocks")
	fmt.Println("instead of warnings, trust this CA. On macOS (asks for your password):")
	fmt.Printf("\n  sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain %s\n\n", file)
	fmt.Printf("Or per command: curl --cacert %s https://...\n", file)
	return nil
}

// nodesCmd lists the platform's nodes by cluster, with their capacity and load, and
// whether their containers are kept from the node and the platform.
func nodesCmd(args []string) error {
	var nodes []struct {
		ID, Cluster, Address string
		Up                   bool
		CPUs                 int `json:"cpus"`
		MemoryMB             int `json:"memory_mb"`
		ReservedMB           int `json:"reserved_mb"`
		Containers           int
		Default              bool   `json:"default_cluster"`
		NetworkPolicy        string `json:"network_policy"`
	}
	if err := getJSON("/v1/nodes", &nodes); err != nil {
		return err
	}
	tw := table()
	fmt.Fprintln(tw, "NODE\tCLUSTER\tSTATUS\tCPUS\tMEMORY\tRESERVED\tCONTAINERS\tISOLATED")
	var notes []string
	for _, n := range nodes {
		status, cluster := "up", n.Cluster
		if !n.Up {
			status = "unreachable"
		}
		if n.Default {
			cluster += " (default)"
		}
		mem, cpus := "-", "-"
		if n.MemoryMB > 0 {
			mem, cpus = fmt.Sprintf("%.1f GB", float64(n.MemoryMB)/1024), fmt.Sprint(n.CPUs)
		}
		isolated := "yes"
		if n.NetworkPolicy == "" { // an older API
			isolated = "-"
		} else if n.NetworkPolicy != "ok" {
			isolated = "no"
			notes = append(notes, fmt.Sprintf("%s: network policy %s", n.ID, n.NetworkPolicy))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%.1f GB\t%d\t%s\n", n.ID, cluster, status, cpus, mem, float64(n.ReservedMB)/1024, n.Containers, isolated)
	}
	defer func() {
		for _, note := range notes {
			fmt.Println(note)
		}
	}()
	return tw.Flush()
}
