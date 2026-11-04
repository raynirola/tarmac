package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"golang.org/x/term"
)

// passwordCmd asks for a reset link, or uses one.
func passwordCmd(args []string) error {
	flags := flag.NewFlagSet("password", flag.ExitOnError)
	email := flags.String("email", "", "your email")
	pos := parseFlags(flags, args)
	switch {
	case len(pos) == 1 && pos[0] == "forgot":
		if *email == "" {
			*email = loadCredentials().Email
		}
		if *email == "" {
			fmt.Fprint(os.Stderr, "Email: ")
			line, _ := readLine()
			*email = strings.TrimSpace(line)
		}
		if err := sendJSON(http.MethodPost, "/v1/auth/password/forgot", map[string]string{"email": *email}, nil); err != nil {
			return err
		}
		fmt.Printf("If %s has an account, a reset link is on its way (it works for an hour).\nThen: tarmac password reset <link>\n", *email)
		return nil
	case len(pos) == 2 && pos[0] == "reset":
		password, err := readPassword("New password: ")
		if err != nil {
			return err
		}
		if term.IsTerminal(int(os.Stdin.Fd())) {
			again, err := readPassword("Again: ")
			if err != nil {
				return err
			}
			if again != password {
				return errors.New("the passwords don't match")
			}
		}
		if err := sendJSON(http.MethodPost, "/v1/auth/password/reset", map[string]string{"token": pos[1], "password": password}, nil); err != nil {
			return err
		}
		fmt.Println("Password changed. Dashboard sessions were signed out; sign in again with tarmac login or at the dashboard.")
		return nil
	}
	return errors.New("usage: tarmac password forgot [--email e] | tarmac password reset <link>")
}

type channel struct {
	ID, Name, Kind, URL, Project, Secret string
	Events                               []string
	Deliveries                           []delivery
}

type delivery struct {
	Event, Summary, Error, At string
	Status, Attempts          int
}

func (d delivery) result() string {
	switch {
	case d.Status >= 200 && d.Status < 300:
		return fmt.Sprintf("delivered (%d)", d.Status)
	case d.Status != 0:
		return strings.TrimSpace(fmt.Sprintf("HTTP %d %s", d.Status, d.Error))
	case d.Attempts == 0:
		return "sending"
	}
	return "failed: " + d.Error
}

func notifyCmd(args []string) error {
	flags := flag.NewFlagSet("notify", flag.ExitOnError)
	name := flags.String("name", "", "channel name (default: its kind)")
	events := flags.String("events", "", "comma-separated events (default: all)")
	project := flags.String("p", "", "only this project's events (default: all projects)")
	kind := flags.String("kind", "", "webhook or slack (default: from the URL)")
	pos := parseFlags(flags, args)
	switch {
	case len(pos) == 0 || pos[0] == "list":
		var resp struct {
			Channels []channel
			Events   []string
		}
		if err := getJSON("/v1/workspace/notifications", &resp); err != nil {
			return err
		}
		if len(resp.Channels) == 0 {
			fmt.Printf("No notification channels. Add one:\n  tarmac notify add <slack-or-webhook-url> [--events deploy.failed,alert.firing] [-p project]\nEvents: %s\n",
				strings.Join(resp.Events, ", "))
			return nil
		}
		tw := table()
		fmt.Fprintln(tw, "CHANNEL\tKIND\tURL\tEVENTS\tPROJECT\tLAST DELIVERY")
		for _, c := range resp.Channels {
			last := "-"
			if len(c.Deliveries) > 0 {
				d := c.Deliveries[0]
				last = fmt.Sprintf("%s %s, %s", d.Event, d.result(), ago(d.At))
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", c.Name, c.Kind, c.URL, orAll(strings.Join(c.Events, ",")), orAll(c.Project), last)
		}
		return tw.Flush()
	case pos[0] == "add" && len(pos) == 2:
		var evs []string
		if *events != "" {
			evs = strings.Split(*events, ",")
		}
		var c channel
		if err := sendJSON(http.MethodPost, "/v1/workspace/notifications",
			map[string]any{"name": *name, "url": pos[1], "kind": *kind, "events": evs, "project": *project}, &c); err != nil {
			return err
		}
		fmt.Printf("Added %s channel %q for %s events from %s projects.\n", c.Kind, c.Name, orAll(strings.Join(c.Events, ", ")), orAll(c.Project))
		if c.Secret != "" {
			fmt.Printf("\nIts signing secret, shown once. Each request has X-Tarmac-Signature: sha256=<HMAC-SHA256 of the body with it>:\n\n  %s\n", c.Secret)
		}
		fmt.Printf("\nTry it: tarmac notify test %s\n", c.Name)
		return nil
	case pos[0] == "test" && len(pos) == 2:
		var d delivery
		if err := sendJSON(http.MethodPost, "/v1/workspace/notifications/"+url.PathEscape(pos[1])+"/test", nil, &d); err != nil {
			return err
		}
		fmt.Println("Test notification:", d.result())
		if d.Status < 200 || d.Status >= 300 {
			os.Exit(1)
		}
		return nil
	case (pos[0] == "remove" || pos[0] == "rm") && len(pos) == 2:
		if err := sendJSON(http.MethodDelete, "/v1/workspace/notifications/"+url.PathEscape(pos[1]), nil, nil); err != nil {
			return err
		}
		fmt.Println("Removed", pos[1])
		return nil
	}
	return errors.New("usage: tarmac notify [list | add <url> [--name n] [--events a,b] [-p project] | test <name> | rm <name>]")
}

func orAll(s string) string {
	if s == "" {
		return "all"
	}
	return s
}
