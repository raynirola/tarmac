package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strings"
)

// varsCmd lists or changes variables at the service level (default), the whole
// environment (--env-wide) or the whole project (--shared).
func varsCmd(args []string) error {
	sub := "list"
	if len(args) > 0 && (args[0] == "set" || args[0] == "unset") {
		sub, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet("vars "+sub, flag.ExitOnError)
	tf := addTargetFlags(flags)
	shared := flags.Bool("shared", false, "project-wide variables, shared by every environment")
	envWide := flags.Bool("env-wide", false, "variables for every service in the environment")
	pos := parseFlags(flags, args)
	t := tf.resolve(".")

	path, scope := t.servicePath()+"/variables", t.String()
	switch {
	case *shared && *envWide:
		return errors.New("pick one of --shared and --env-wide")
	case *shared:
		path, scope = t.projectPath()+"/variables", t.Project+" (shared)"
	case *envWide:
		path, scope = t.envPath()+"/variables", t.Project+"/"+t.Environment
	}

	switch sub {
	case "list":
		var vars []struct{ Key, Value, Source, Raw, Problem string }
		if err := getJSON(path, &vars); err != nil {
			return err
		}
		tw := table()
		fmt.Fprintln(tw, "VARIABLE\tVALUE\tSOURCE")
		for _, v := range vars {
			source := v.Source
			if v.Raw != "" {
				source += " (" + v.Raw + ")"
			}
			if v.Problem != "" {
				source += "  ✗ " + v.Problem
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", v.Key, v.Value, source)
		}
		return tw.Flush()

	case "set":
		if len(pos) == 0 {
			return errors.New("usage: tarmac vars set [--shared | --env-wide] KEY=value ...")
		}
		set := map[string]string{}
		for _, kv := range pos {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("%q: expected KEY=value", kv)
			}
			set[k] = v
		}
		return updateVars(path, map[string]any{"set": set}, "Set", scope)

	default:
		if len(pos) == 0 {
			return errors.New("usage: tarmac vars unset [--shared | --env-wide] KEY ...")
		}
		return updateVars(path, map[string]any{"unset": pos}, "Removed", scope)
	}
}

func updateVars(path string, body map[string]any, verb, scope string) error {
	var resp struct{ Deployments []deployment }
	if err := sendJSON(http.MethodPatch, path, body, &resp); err != nil {
		return err
	}
	fmt.Printf("%s variables on %s.\n", verb, scope)
	return followAll(resp.Deployments, scope)
}
