package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// configCmd shows or changes app settings. Today that's the pre-deploy command,
// which runs before each deploy goes live (e.g. database migrations).
func configCmd(args []string) error {
	sub := "show"
	if len(args) > 0 && args[0] == "set" {
		sub, args = "set", args[1:]
	}
	flags := flag.NewFlagSet("config "+sub, flag.ExitOnError)
	app := appFlag(flags)
	pos := parseFlags(flags, args)
	path := "/v1/projects/" + url.PathEscape(*app)

	var p struct {
		PreDeploy string `json:"pre_deploy"`
	}
	if sub == "show" {
		if err := getJSON(path, &p); err != nil {
			return err
		}
	} else {
		if len(pos) < 1 || pos[0] != "pre-deploy" {
			return errors.New(`usage: neo config set [--app app] pre-deploy "<command>" (empty to clear)`)
		}
		command := strings.Join(pos[1:], " ")
		if err := sendJSON(http.MethodPatch, path, map[string]string{"pre_deploy": command}, &p); err != nil {
			return err
		}
		fmt.Println("Saved; it applies from the next deploy.")
	}
	if p.PreDeploy == "" {
		p.PreDeploy = "(none)"
	}
	fmt.Printf("pre-deploy: %s\n", p.PreDeploy)
	return nil
}
