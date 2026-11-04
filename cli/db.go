package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

type database struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	Version      string   `json:"version"`
	Status       string   `json:"status"`
	Error        string   `json:"error"`
	AttachedTo   []string `json:"attached_to"`
	InternalHost string   `json:"internal_host"`
	InternalPort int      `json:"internal_port"`
	EnvKeys      []string `json:"env_keys"`
	URL          string   `json:"url"`
}

func dbCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: neo db <types|create|list|info|attach|detach|destroy> (see neo help)")
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "types":
		return dbTypes()
	case "create":
		return dbCreate(args)
	case "list", "ls":
		return dbList()
	case "info":
		return dbInfo(args)
	case "attach":
		return dbAttach(args)
	case "detach":
		return dbDetach(args)
	case "destroy", "rm":
		return dbDestroy(args)
	}
	return fmt.Errorf("unknown command: neo db %s (see neo help)", sub)
}

func dbTypes() error {
	var types []struct {
		Type     string   `json:"type"`
		Name     string   `json:"name"`
		Versions []string `json:"versions"`
	}
	if err := getJSON("/v1/database-types", &types); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "TYPE\tNAME\tVERSIONS (default first)")
	for _, t := range types {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", t.Type, t.Name, strings.Join(t.Versions, ", "))
	}
	return tw.Flush()
}

func dbCreate(args []string) error {
	flags := flag.NewFlagSet("db create", flag.ExitOnError)
	version := flags.String("version", "", "version (default: the newest supported)")
	attach := flags.String("attach", "", "app to attach the database to")
	prefix := flags.String("prefix", "", "prefix for the variables injected into the app, e.g. CACHE")
	pos := parseFlags(flags, args)
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New("usage: neo db create <type> [name] [--version v] [--attach app] [--prefix PREFIX] (see neo db types)")
	}
	req := map[string]string{"type": pos[0], "version": *version, "attach": *attach, "prefix": *prefix}
	if len(pos) == 2 {
		req["name"] = pos[1]
	}
	var d database
	if err := sendJSON(http.MethodPost, "/v1/databases", req, &d); err != nil {
		return err
	}
	fmt.Printf("Creating %s (%s %s)", d.Name, d.Type, d.Version)
	for d.Status == "provisioning" {
		time.Sleep(time.Second)
		fmt.Print(".")
		if err := getJSON("/v1/databases/"+url.PathEscape(d.Name), &d); err != nil {
			return err
		}
	}
	fmt.Println()
	if d.Status != "ready" {
		return fmt.Errorf("%s failed: %s", d.Name, d.Error)
	}
	fmt.Printf("✓ %s is ready; apps reach it at %s:%d\n", d.Name, d.InternalHost, d.InternalPort)
	if *attach == "" {
		fmt.Printf("Attach it to an app with: neo db attach %s --app <app>\n", d.Name)
		return nil
	}
	fmt.Printf("Attached to %s.\n", *attach)
	return followLatest(*attach)
}

// followLatest follows an app's newest deployment if it's still in progress.
func followLatest(app string) error {
	var p struct{ Deployments []deployment }
	if err := getJSON("/v1/projects/"+url.PathEscape(app), &p); err != nil {
		return err
	}
	if len(p.Deployments) == 0 || !inProgress(p.Deployments[0].Status) {
		return followIfAny(nil, app)
	}
	fmt.Printf("Redeploying %s...\n", app)
	return follow(p.Deployments[0])
}

func dbList() error {
	var dbs []database
	if err := getJSON("/v1/databases", &dbs); err != nil {
		return err
	}
	if len(dbs) == 0 {
		fmt.Println("No databases yet. Create one with: neo db create postgres --attach <app>")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "NAME\tTYPE\tSTATUS\tATTACHED TO")
	for _, d := range dbs {
		attached := strings.Join(d.AttachedTo, ", ")
		if attached == "" {
			attached = "-"
		}
		fmt.Fprintf(tw, "%s\t%s %s\t%s\t%s\n", d.Name, d.Type, d.Version, d.Status, attached)
	}
	return tw.Flush()
}

func dbInfo(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: neo db info <name>")
	}
	var d database
	if err := getJSON("/v1/databases/"+url.PathEscape(args[0]), &d); err != nil {
		return err
	}
	attached := strings.Join(d.AttachedTo, ", ")
	if attached == "" {
		attached = "nothing"
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "Name:\t%s\n", d.Name)
	fmt.Fprintf(tw, "Type:\t%s %s\n", d.Type, d.Version)
	fmt.Fprintf(tw, "Status:\t%s\n", d.Status)
	if d.Error != "" {
		fmt.Fprintf(tw, "Error:\t%s\n", d.Error)
	}
	fmt.Fprintf(tw, "From apps:\t%s:%d\n", d.InternalHost, d.InternalPort)
	if d.URL != "" {
		fmt.Fprintf(tw, "From this machine:\t%s\n", d.URL)
	}
	fmt.Fprintf(tw, "Attached to:\t%s\n", attached)
	fmt.Fprintf(tw, "Injects:\t%s\n", strings.Join(d.EnvKeys, " "))
	return tw.Flush()
}

func dbAttach(args []string) error {
	flags := flag.NewFlagSet("db attach", flag.ExitOnError)
	app := appFlag(flags)
	prefix := flags.String("prefix", "", "prefix for the injected variables, e.g. CACHE")
	pos := parseFlags(flags, args)
	if len(pos) != 1 {
		return errors.New("usage: neo db attach <name> [--app app] [--prefix PREFIX]")
	}
	var resp struct{ Deployment *deployment }
	err := sendJSON(http.MethodPost, "/v1/projects/"+url.PathEscape(*app)+"/attachments",
		map[string]string{"database": pos[0], "prefix": *prefix}, &resp)
	if err != nil {
		return err
	}
	fmt.Printf("Attached %s to %s.\n", pos[0], *app)
	return followIfAny(resp.Deployment, *app)
}

func dbDetach(args []string) error {
	flags := flag.NewFlagSet("db detach", flag.ExitOnError)
	app := appFlag(flags)
	pos := parseFlags(flags, args)
	if len(pos) != 1 {
		return errors.New("usage: neo db detach <name> [--app app]")
	}
	var resp struct{ Deployment *deployment }
	err := sendJSON(http.MethodDelete, "/v1/projects/"+url.PathEscape(*app)+"/attachments/"+url.PathEscape(pos[0]), nil, &resp)
	if err != nil {
		return err
	}
	fmt.Printf("Detached %s from %s.\n", pos[0], *app)
	return followIfAny(resp.Deployment, *app)
}

func dbDestroy(args []string) error {
	flags := flag.NewFlagSet("db destroy", flag.ExitOnError)
	yes := flags.Bool("yes", false, "don't ask for confirmation")
	pos := parseFlags(flags, args)
	if len(pos) != 1 {
		return errors.New("usage: neo db destroy <name> [--yes]")
	}
	name := pos[0]
	if !*yes {
		fmt.Printf("This permanently deletes %s and all its data. Type its name to confirm: ", name)
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != name {
			return errors.New("cancelled")
		}
	}
	if err := sendJSON(http.MethodDelete, "/v1/databases/"+url.PathEscape(name), nil, nil); err != nil {
		return err
	}
	fmt.Printf("Destroyed %s\n", name)
	return nil
}
