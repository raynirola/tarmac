// Commands on a service's deployments and output: listing, logs and log
// search, redeploy, rebuild, rollback, cancel, approvals, promote, preview
// environments and restarts. Deploying a folder is in deploy.go.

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
	"time"
)

// deployments lists the service's deployments.
func deployments(args []string) error {
	flags := flag.NewFlagSet("deployments", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	t := tf.resolve(".")
	var ds []deployment
	if err := getJSON(t.servicePath()+"/deployments", &ds); err != nil {
		return err
	}
	if len(ds) == 0 {
		fmt.Printf("%s has no deployments yet.\n", t)
		return nil
	}
	tw := table()
	fmt.Fprintln(tw, "DEPLOYMENT\tSTATUS\tTRIGGER\tCREATED\tERROR")
	for _, d := range ds {
		trigger := d.Trigger
		if d.RollbackOf != "" {
			trigger += " of " + d.RollbackOf
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", d.ID, d.Status, trigger, ago(d.CreatedAt), d.Error)
	}
	return tw.Flush()
}

// logs prints (or with -f follows) the runtime output of the live deployment,
// a given deployment or a job run, or searches it with --search, --since or --all.
func logs(args []string) error {
	flags := flag.NewFlagSet("logs", flag.ExitOnError)
	tf := addTargetFlags(flags)
	followFlag := flags.Bool("f", false, "follow the output")
	id := flags.String("deployment", "", "a specific deployment's output (default: the live one)")
	runID := flags.String("run", "", "a scheduled job run's output")
	search := flags.String("search", "", "search the last 7 days of output for this text (case-insensitive)")
	since := flags.String("since", "", "with --search: how far back, e.g. 30m, 6h, 2d (default 1h)")
	stream := flags.String("stream", "", "with --search: stdout or stderr")
	limit := flags.Int("n", 200, "with --search: at most this many lines")
	all := flags.Bool("all", false, "with --search: every service in the environment")
	before := flags.String("before", "", "with --search: only lines older than this time (RFC 3339), to page back")
	parseFlags(flags, args)
	if *runID != "" {
		return followRun(*runID)
	}
	t := tf.resolve(".")
	if *search != "" || *since != "" || *all || *before != "" {
		return searchLogs(t, logSearch{*search, *since, *stream, *id, *before}, *limit, *all)
	}
	u := apiURL + t.servicePath() + "/logs"
	if *id != "" {
		u = apiURL + "/v1/deployments/" + url.PathEscape(*id) + "/runtime-logs"
	}
	if *followFlag {
		u += "?follow=1"
	}
	resp, err := http.Get(u)
	if err != nil {
		return unreachable(err)
	}
	if resp.StatusCode != http.StatusOK {
		return decode(resp, nil)
	}
	defer resp.Body.Close()
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}

// redeploy runs the live image again with the current config, and follows it.
func redeploy(args []string) error {
	flags := flag.NewFlagSet("redeploy", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	var d deployment
	if err := sendJSON(http.MethodPost, tf.resolve(".").servicePath()+"/redeploy", nil, &d); err != nil {
		return err
	}
	return follow(d)
}

// rollback redeploys an earlier deployment's image and config, and follows it.
func rollback(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: tarmac rollback <deployment> (see tarmac deployments)")
	}
	var d deployment
	if err := sendJSON(http.MethodPost, "/v1/deployments/"+url.PathEscape(args[0])+"/rollback", nil, &d); err != nil {
		return err
	}
	return follow(d)
}

// cancelCmd asks the API to cancel a deployment; it doesn't wait for it to stop.
func cancelCmd(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: tarmac cancel <deployment>")
	}
	if err := sendJSON(http.MethodPost, "/v1/deployments/"+url.PathEscape(args[0])+"/cancel", nil, nil); err != nil {
		return err
	}
	fmt.Println("Cancelling", args[0])
	return nil
}

// approve lets a deployment awaiting approval go ahead, and follows it.
func approve(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: tarmac approve <deployment> (see tarmac approvals)")
	}
	var d deployment
	if err := sendJSON(http.MethodPost, "/v1/deployments/"+url.PathEscape(args[0])+"/approve", nil, &d); err != nil {
		return err
	}
	fmt.Printf("Approved %s.\n", d.ID)
	return follow(d)
}

// reject refuses a deployment awaiting approval.
func reject(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: tarmac reject <deployment>")
	}
	if err := sendJSON(http.MethodPost, "/v1/deployments/"+url.PathEscape(args[0])+"/reject", nil, nil); err != nil {
		return err
	}
	fmt.Println("Rejected", args[0])
	return nil
}

// approvals lists the project's deployments awaiting approval.
func approvals(args []string) error {
	flags := flag.NewFlagSet("approvals", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	t := tf.resolve(".")
	var ds []deployment
	if err := getJSON(t.projectPath()+"/approvals", &ds); err != nil {
		return err
	}
	if len(ds) == 0 {
		fmt.Printf("Nothing in %s is awaiting approval.\n", t.Project)
		return nil
	}
	tw := table()
	fmt.Fprintln(tw, "DEPLOYMENT\tENVIRONMENT\tSERVICE\tTRIGGER\tREQUESTED")
	for _, d := range ds {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", d.ID, d.Environment, d.Service, d.Trigger, ago(d.CreatedAt))
	}
	return tw.Flush()
}

// promoteCmd rebuilds a deployment's source in another environment.
func promoteCmd(args []string) error {
	flags := flag.NewFlagSet("promote", flag.ExitOnError)
	to := flags.String("to", "", "environment to promote to")
	pos := parseFlags(flags, args)
	if len(pos) != 1 || *to == "" {
		return errors.New("usage: tarmac promote <deployment> --to <environment>")
	}
	var d deployment
	if err := sendJSON(http.MethodPost, "/v1/deployments/"+url.PathEscape(pos[0])+"/promote", map[string]string{"environment": *to}, &d); err != nil {
		return err
	}
	return follow(d)
}

// rebuild builds the live deployment's source again, and follows it.
func rebuild(args []string) error {
	flags := flag.NewFlagSet("rebuild", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	var d deployment
	if err := sendJSON(http.MethodPost, tf.resolve(".").servicePath()+"/rebuild", nil, &d); err != nil {
		return err
	}
	return follow(d)
}

// preview clones an environment as a preview that deletes itself.
func preview(args []string) error {
	flags := flag.NewFlagSet("preview", flag.ExitOnError)
	tf := addTargetFlags(flags)
	from := flags.String("from", "", "environment to clone (default: the project's default)")
	ttl := flags.String("ttl", "48h", "how long it lives")
	data := flags.Bool("data", false, "copy the databases' data too, not just empty ones")
	pos := parseFlags(flags, args)
	if len(pos) != 1 {
		return errors.New("usage: tarmac preview <name> [--from env] [--ttl 48h] [--data]")
	}
	t := tf.resolve(".")
	src := *from
	if src == "" {
		src = defaultEnv(t.Project)
	}
	args = []string{"clone", src, pos[0], "--ttl", *ttl, "-p", t.Project}
	if *data {
		args = append(args, "--data")
	}
	return envCmd(args)
}

// logSearch is what tarmac logs --search looks for.
type logSearch struct{ text, since, stream, deployment, before string }

// searchLogs prints matching lines, oldest first, like a log file, and says when older
// ones match too.
func searchLogs(t target, s logSearch, limit int, all bool) error {
	q := url.Values{"q": {s.text}, "since": {s.since}, "stream": {s.stream}, "deployment": {s.deployment}, "before": {s.before},
		"limit": {strconv.Itoa(limit)}}
	for k, v := range q {
		if v[0] == "" {
			q.Del(k)
		}
	}
	path := t.servicePath()
	if all {
		path = t.envPath()
	}
	var entries []struct {
		TS                       time.Time
		Service, Deployment, Run string
		Container, Stream, Line  string
	}
	resp, err := http.Get(apiURL + path + "/logs/search?" + q.Encode())
	if err != nil {
		return unreachable(err)
	}
	if err := decode(resp, &entries); err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Fprintln(os.Stderr, "No matching lines.")
		return nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		src := e.Deployment
		if e.Run != "" {
			src = "run " + e.Run
		} else if src == "" {
			src = e.Container
		}
		if all {
			src = e.Service + " " + src
		}
		marker := " "
		if e.Stream == "stderr" {
			marker = "!"
		}
		fmt.Printf("%s %s %s %s\n", e.TS.Local().Format("Jan 02 15:04:05"), src, marker, e.Line)
	}
	if next := resp.Header.Get("X-Next-Before"); next != "" {
		fmt.Fprintf(os.Stderr, "(older lines match too: --before %s for the next page)\n", next)
	}
	return nil
}

// restartCmd starts a service again: a database is recreated on its data (and this waits
// for it), an app or worker is redeployed.
func restartCmd(args []string) error {
	flags := flag.NewFlagSet("restart", flag.ExitOnError)
	tf := addTargetFlags(flags)
	pos := parseFlags(flags, args)
	t := tf.resolve(".")
	if len(pos) == 1 {
		t.Service = pos[0]
	}
	return restartService(t)
}

// restartService restarts t: an app or worker is redeployed and followed, a
// database is started again on its data and waited for.
func restartService(t target) error {
	req, _ := http.NewRequest(http.MethodPost, apiURL+t.servicePath()+"/restart", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return unreachable(err)
	}
	if resp.StatusCode == http.StatusCreated { // an app or worker: a redeploy
		var d deployment
		if err := decode(resp, &d); err != nil {
			return err
		}
		return follow(d)
	}
	if err := decode(resp, nil); err != nil {
		return err
	}
	fmt.Printf("Restarting %s", t)
	return awaitService(t)
}

// awaitService waits for a database that's starting (after "Doing X..." without a
// newline) to be ready, printing dots meanwhile.
func awaitService(t target) error {
	if status, errMsg, err := waitService(t); err == nil {
		if status == "failed" {
			fmt.Println()
			return fmt.Errorf("%s didn't start: %s", t.Service, errMsg)
		}
		fmt.Printf("\n✓ %s is %s\n", t.Service, status)
		return nil
	}
	for { // the stream isn't available: poll
		time.Sleep(2 * time.Second)
		var svc service
		if err := getJSON(t.servicePath(), &svc); err != nil {
			return err
		}
		switch svc.Status {
		case "ready":
			fmt.Printf("\n✓ %s is ready\n", t.Service)
			return nil
		case "failed":
			fmt.Println()
			return fmt.Errorf("%s didn't start: %s", t.Service, svc.Error)
		}
		fmt.Print(".")
	}
}
