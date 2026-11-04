package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
)

func envCmd(args []string) error {
	sub := "list"
	if len(args) > 0 && (args[0] == "set" || args[0] == "unset") {
		sub, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet("env "+sub, flag.ExitOnError)
	app := appFlag(flags)
	pos := parseFlags(flags, args)
	path := "/v1/projects/" + url.PathEscape(*app) + "/env"

	switch sub {
	case "list":
		var vars []struct{ Key, Value, Source string }
		if err := getJSON(path, &vars); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(tw, "VARIABLE\tVALUE\tSOURCE")
		for _, v := range vars {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", v.Key, v.Value, v.Source)
		}
		return tw.Flush()

	case "set":
		if len(pos) == 0 {
			return errors.New("usage: neo env set [--app app] KEY=value ...")
		}
		set := map[string]string{}
		for _, kv := range pos {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("%q: expected KEY=value", kv)
			}
			set[k] = v
		}
		return updateEnv(*app, path, map[string]any{"set": set}, "Set")

	default: // unset
		if len(pos) == 0 {
			return errors.New("usage: neo env unset [--app app] KEY ...")
		}
		return updateEnv(*app, path, map[string]any{"unset": pos}, "Removed")
	}
}

func updateEnv(app, path string, body map[string]any, verb string) error {
	var resp struct{ Deployment *deployment }
	if err := sendJSON(http.MethodPatch, path, body, &resp); err != nil {
		return err
	}
	fmt.Printf("%s variables on %s.\n", verb, app)
	return followIfAny(resp.Deployment, app)
}
