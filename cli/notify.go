// tarmac notify: the workspace's notification channels (Slack incoming
// webhooks and JSON webhooks), which events they get, and their deliveries.

package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// channel is a notification channel, with its newest deliveries first. Secret
// is set only in the response that creates a webhook channel.
type channel struct {
	ID, Name, Kind, URL, Project, Secret string
	Events                               []string
	Deliveries                           []delivery
}

// delivery is one attempt to send an event to a channel.
type delivery struct {
	Event, Summary, Error, At string
	Status, Attempts          int
}

// result says how a delivery went: delivered, an HTTP error, still sending, or failed.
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

// notifyArgs is one tarmac notify invocation: its positional arguments (the
// verb first) and the flags.
type notifyArgs struct {
	pos                         []string
	name, events, project, kind string
}

// notifyVerbs are tarmac notify's verbs, tried in order; no arguments means list.
var notifyVerbs = []verb[notifyArgs]{
	{noneOr("list"), notifyList},
	{argsN(2, "add"), notifyAdd},
	{argsN(2, "test"), notifyTest},
	{argsN(2, "remove", "rm"), notifyRemove},
}

// notifyCmd runs tarmac notify <verb>, or returns its usage for arguments no verb takes.
func notifyCmd(args []string) error {
	flags := flag.NewFlagSet("notify", flag.ExitOnError)
	name := flags.String("name", "", "channel name (default: its kind)")
	events := flags.String("events", "", "comma-separated events (default: all)")
	project := flags.String("p", "", "only this project's events (default: all projects)")
	kind := flags.String("kind", "", "webhook or slack (default: from the URL)")
	pos := parseFlags(flags, args)
	a := notifyArgs{pos: pos, name: *name, events: *events, project: *project, kind: *kind}
	return runVerb(notifyVerbs, pos, a,
		errors.New("usage: tarmac notify [list | add <url> [--name n] [--events a,b] [-p project] | test <name> | rm <name>]"))
}

// notifyList prints the workspace's channels and each one's last delivery, or
// how to add one and the events there are.
func notifyList(notifyArgs) error {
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
}

// notifyAdd adds a channel for a URL and prints its signing secret, if it has one.
func notifyAdd(a notifyArgs) error {
	var evs []string
	if a.events != "" {
		evs = strings.Split(a.events, ",")
	}
	var c channel
	if err := sendJSON(http.MethodPost, "/v1/workspace/notifications",
		map[string]any{"name": a.name, "url": a.pos[1], "kind": a.kind, "events": evs, "project": a.project}, &c); err != nil {
		return err
	}
	fmt.Printf("Added %s channel %q for %s events from %s projects.\n", c.Kind, c.Name, orAll(strings.Join(c.Events, ", ")), orAll(c.Project))
	if c.Secret != "" {
		fmt.Printf("\nIts signing secret, shown once. Each request has X-Tarmac-Signature: sha256=<HMAC-SHA256 of the body with it>:\n\n  %s\n", c.Secret)
	}
	fmt.Printf("\nTry it: tarmac notify test %s\n", c.Name)
	return nil
}

// notifyTest sends a test notification to a channel. When it isn't delivered,
// the process exits 1 after printing the result.
func notifyTest(a notifyArgs) error {
	var d delivery
	if err := sendJSON(http.MethodPost, "/v1/workspace/notifications/"+url.PathEscape(a.pos[1])+"/test", nil, &d); err != nil {
		return err
	}
	fmt.Println("Test notification:", d.result())
	if d.Status < 200 || d.Status >= 300 {
		os.Exit(1)
	}
	return nil
}

// notifyRemove removes a channel.
func notifyRemove(a notifyArgs) error {
	if err := sendJSON(http.MethodDelete, "/v1/workspace/notifications/"+url.PathEscape(a.pos[1]), nil, nil); err != nil {
		return err
	}
	fmt.Println("Removed", a.pos[1])
	return nil
}

// orAll is s, or "all" when it's empty.
func orAll(s string) string {
	if s == "" {
		return "all"
	}
	return s
}
