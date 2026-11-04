package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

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

func volumeCmd(args []string) error {
	flags := flag.NewFlagSet("volume", flag.ExitOnError)
	tf := addTargetFlags(flags)
	pos := parseFlags(flags, args)
	t := tf.resolve(".")
	path := t.servicePath() + "/volumes"

	switch {
	case len(pos) == 0 || pos[0] == "list":
		var vols []struct{ Path, ID string }
		if err := getJSON(path, &vols); err != nil {
			return err
		}
		if len(vols) == 0 {
			fmt.Printf("%s has no volumes.\n", t)
			return nil
		}
		for _, v := range vols {
			fmt.Printf("%s\t(docker volume tarmac-%s)\n", v.Path, v.ID)
		}
		return nil
	case pos[0] == "add" && len(pos) == 2:
		if err := sendJSON(http.MethodPost, path, map[string]string{"path": pos[1]}, nil); err != nil {
			return err
		}
		fmt.Printf("Added volume %s to %s; it's mounted from the next deploy (`tarmac redeploy`).\n", pos[1], t)
		fmt.Println("Services with volumes stop the old deployment before starting a new one, so deploys have a short outage.")
		return nil
	case pos[0] == "rm" && len(pos) == 2:
		var resp struct{ Deployment *deployment }
		if err := sendJSON(http.MethodDelete, path+"?path="+url.QueryEscape(pos[1]), nil, &resp); err != nil {
			return err
		}
		fmt.Printf("Removed volume %s from %s; its data is deleted once no deployment mounts it.\n", pos[1], t)
		if resp.Deployment != nil {
			return follow(*resp.Deployment)
		}
		return nil
	}
	return errors.New("usage: tarmac volume [list | add <path> | rm <path>]")
}
