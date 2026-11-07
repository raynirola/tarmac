// Scheduled jobs: tarmac runs lists a cron service's run history, and tarmac
// run starts one now and follows its output.

package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

// run is one run of a scheduled job, as the API reports it.
type run struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Trigger    string `json:"trigger"`
	ExitCode   *int   `json:"exit_code"`
	Error      string `json:"error"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at"`
	Service    string `json:"service"`
}

// runs lists the target job's runs.
func runs(args []string) error {
	flags := flag.NewFlagSet("runs", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	t := tf.resolve(".")
	var rs []run
	if err := getJSON(t.servicePath()+"/runs", &rs); err != nil {
		return err
	}
	if len(rs) == 0 {
		fmt.Printf("%s hasn't run yet.\n", t)
		return nil
	}
	tw := table()
	fmt.Fprintln(tw, "RUN\tSTATUS\tTRIGGER\tSTARTED\tEXIT\tERROR")
	for _, r := range rs {
		exit := ""
		if r.ExitCode != nil {
			exit = fmt.Sprint(*r.ExitCode)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Status, r.Trigger, ago(r.StartedAt), exit, r.Error)
	}
	return tw.Flush()
}

// runNow starts a scheduled job once and follows its output.
func runNow(args []string) error {
	flags := flag.NewFlagSet("run", flag.ExitOnError)
	tf := addTargetFlags(flags)
	parseFlags(flags, args)
	var r run
	if err := sendJSON(http.MethodPost, tf.resolve(".").servicePath()+"/runs", nil, &r); err != nil {
		return err
	}
	fmt.Printf("Run %s of %s: %s/runs/%s\n\n", r.ID, r.Service, apiURL, r.ID)
	return followRun(r.ID)
}

// followRun polls run id's output onto stdout until the run ends. It returns
// an error if the run failed.
func followRun(id string) error {
	offset := "0"
	for {
		resp, err := http.Get(fmt.Sprintf("%s/v1/runs/%s/logs?offset=%s", apiURL, url.PathEscape(id), offset))
		if err != nil {
			return unreachable(err)
		}
		if resp.StatusCode != http.StatusOK {
			return decode(resp, nil)
		}
		io.Copy(os.Stdout, resp.Body)
		resp.Body.Close()
		offset = resp.Header.Get("X-Next-Offset")
		if resp.Header.Get("X-More-Log") == "true" { // the log comes a page at a time
			continue
		}
		switch resp.Header.Get("X-Run-Status") {
		case "succeeded":
			fmt.Println("\n✓ run succeeded")
			return nil
		case "failed":
			return fmt.Errorf("run %s failed", id)
		}
		time.Sleep(700 * time.Millisecond)
	}
}
