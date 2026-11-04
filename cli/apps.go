package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"text/tabwriter"
	"time"
)

func apps() error {
	var projects []struct {
		Name        string       `json:"name"`
		URL         string       `json:"url"`
		Live        *deployment  `json:"live"`
		Deployments []deployment `json:"deployments"`
	}
	if err := getJSON("/v1/projects", &projects); err != nil {
		return err
	}
	if len(projects) == 0 {
		fmt.Println("No apps yet. Run `neo deploy` in a project folder.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "APP\tSTATUS\tURL")
	for _, p := range projects {
		status, link := "not deployed", "-"
		if len(p.Deployments) > 0 {
			status = p.Deployments[0].Status
		}
		if p.Live != nil {
			link = p.URL
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", p.Name, status, link)
	}
	return tw.Flush()
}

func logs(args []string) error {
	flags := flag.NewFlagSet("logs", flag.ExitOnError)
	follow := flags.Bool("f", false, "follow the output")
	pos := parseFlags(flags, args)
	if len(pos) != 1 {
		return errors.New("usage: neo logs [-f] <app>")
	}
	u := apiURL + "/v1/projects/" + url.PathEscape(pos[0]) + "/logs"
	if *follow {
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

func destroy(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: neo destroy <app>")
	}
	if err := sendJSON(http.MethodDelete, "/v1/projects/"+url.PathEscape(args[0]), nil, nil); err != nil {
		return err
	}
	fmt.Printf("Destroyed %s\n", args[0])
	return nil
}

func status() error {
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
