package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
)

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

func logs(args []string) error {
	flags := flag.NewFlagSet("logs", flag.ExitOnError)
	tf := addTargetFlags(flags)
	followFlag := flags.Bool("f", false, "follow the output")
	id := flags.String("deployment", "", "a specific deployment's output (default: the live one)")
	runID := flags.String("run", "", "a scheduled job run's output")
	parseFlags(flags, args)
	if *runID != "" {
		return followRun(*runID)
	}
	t := tf.resolve(".")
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

func rollback(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: neo rollback <deployment> (see neo deployments)")
	}
	var d deployment
	if err := sendJSON(http.MethodPost, "/v1/deployments/"+url.PathEscape(args[0])+"/rollback", nil, &d); err != nil {
		return err
	}
	return follow(d)
}

func cancelCmd(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: neo cancel <deployment>")
	}
	if err := sendJSON(http.MethodPost, "/v1/deployments/"+url.PathEscape(args[0])+"/cancel", nil, nil); err != nil {
		return err
	}
	fmt.Println("Cancelling", args[0])
	return nil
}
