package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func dbCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: neo db <types|create|info|link|unlink> (see neo help)")
	}
	sub, args := args[0], args[1:]
	flags := flag.NewFlagSet("db "+sub, flag.ExitOnError)
	tf := addTargetFlags(flags)
	version := flags.String("version", "", "version (default: the newest supported)")
	linkTo := flags.String("link", "", "service to link the new database to")
	to := flags.String("to", "", "service to link to (default: this folder's service)")
	from := flags.String("from", "", "service to unlink from (default: this folder's service)")
	prefix := flags.String("prefix", "", "prefix for the injected variables, e.g. CACHE")
	pos := parseFlags(flags, args)
	t := tf.resolve(".")

	switch sub {
	case "types":
		var types []struct {
			Type, Category, Name string
			Versions, Injects    []string
		}
		if err := getJSON("/v1/engines", &types); err != nil {
			return err
		}
		tw := table()
		fmt.Fprintln(tw, "ENGINE\tCATEGORY\tNAME\tVERSIONS (default first)")
		for _, e := range types {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Type, e.Category, e.Name, strings.Join(e.Versions, ", "))
		}
		return tw.Flush()

	case "create":
		if len(pos) < 1 || len(pos) > 2 {
			return errors.New("usage: neo db create <engine> [name] [--link service] [--prefix P] [--version v] (see neo db types)")
		}
		req := map[string]string{"engine": pos[0], "version": *version, "link": *linkTo, "prefix": *prefix}
		if len(pos) == 2 {
			req["name"] = pos[1]
		}
		var svc service
		if err := sendJSON(http.MethodPost, t.envPath()+"/services", req, &svc); err != nil {
			return err
		}
		fmt.Printf("Creating %s (%s %s) in %s/%s", svc.Name, svc.Engine, svc.Version, t.Project, t.Environment)
		db := target{t.Project, t.Environment, svc.Name}
		for svc.Status == "provisioning" {
			time.Sleep(time.Second)
			fmt.Print(".")
			if err := getJSON(db.servicePath(), &svc); err != nil {
				return err
			}
		}
		fmt.Println()
		if svc.Status != "ready" {
			return fmt.Errorf("%s failed: %s", svc.Name, svc.Error)
		}
		fmt.Printf("✓ %s is ready; services in %s reach it at %s\n", svc.Name, t.Environment, svc.PrivateHost)
		if *linkTo == "" {
			fmt.Printf("Link it to a service with: neo db link %s --to <service>\n", svc.Name)
			return nil
		}
		fmt.Printf("Linked to %s.\n", *linkTo)
		return followLatest(target{t.Project, t.Environment, *linkTo})

	case "info":
		if len(pos) != 1 {
			return errors.New("usage: neo db info <name>")
		}
		var svc service
		if err := getJSON(target{t.Project, t.Environment, pos[0]}.servicePath(), &svc); err != nil {
			return err
		}
		tw := table()
		fmt.Fprintf(tw, "Name:\t%s/%s/%s\n", t.Project, t.Environment, svc.Name)
		fmt.Fprintf(tw, "Engine:\t%s %s (%s)\n", svc.Engine, svc.Version, svc.Type)
		fmt.Fprintf(tw, "Status:\t%s\n", svc.Status)
		if svc.Error != "" {
			fmt.Fprintf(tw, "Error:\t%s\n", svc.Error)
		}
		fmt.Fprintf(tw, "From services:\t%s\n", svc.PrivateHost)
		if svc.ConnURL != "" {
			fmt.Fprintf(tw, "From this machine:\t%s\n", svc.ConnURL)
		}
		fmt.Fprintf(tw, "Linked to:\t%s\n", orDash(strings.Join(svc.LinkedBy, ", ")))
		return tw.Flush()

	case "link", "unlink":
		if len(pos) != 1 {
			return fmt.Errorf("usage: neo db %s <name> [--%s service]", sub, map[string]string{"link": "to", "unlink": "from"}[sub])
		}
		user := t
		if *to != "" {
			user.Service = *to
		}
		if *from != "" {
			user.Service = *from
		}
		var resp struct{ Deployment *deployment }
		var err error
		if sub == "link" {
			err = sendJSON(http.MethodPost, user.servicePath()+"/links", map[string]string{"target": pos[0], "prefix": *prefix}, &resp)
		} else {
			err = sendJSON(http.MethodDelete, user.servicePath()+"/links/"+url.PathEscape(pos[0]), nil, &resp)
		}
		if err != nil {
			return err
		}
		fmt.Printf("%sed %s and %s.\n", map[string]string{"link": "Link", "unlink": "Unlink"}[sub], pos[0], user)
		if resp.Deployment == nil {
			return followAll(nil, user.Service)
		}
		return follow(*resp.Deployment)
	}
	return fmt.Errorf("unknown command: neo db %s (see neo help)", sub)
}

// followLatest follows a service's newest deployment if it's still in progress.
func followLatest(t target) error {
	var svc service
	if err := getJSON(t.servicePath(), &svc); err != nil {
		return err
	}
	if svc.Latest == nil || !inProgress(svc.Latest.Status) {
		return followAll(nil, t.Service)
	}
	return follow(*svc.Latest)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
