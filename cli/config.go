// tarmac config: showing a service's settings (start command, pre-deploy,
// schedule, healthcheck, port, sleep, autoscaling, volumes) and changing one.

package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// configCmd shows the service's settings, or with set <field> <value> changes
// one first and then shows them.
func configCmd(args []string) error {
	flags := flag.NewFlagSet("config", flag.ExitOnError)
	tf := addTargetFlags(flags)
	pos := parseFlags(flags, args)
	t := tf.resolve(".")
	var svc service
	if len(pos) == 0 {
		if err := getJSON(t.servicePath(), &svc); err != nil {
			return err
		}
	} else if err := configSet(t, pos, &svc); err != nil {
		return err
	}
	printConfig(svc)
	return nil
}

// configSet runs tarmac config set <field> <value...>: it saves the field on
// t, reads the updated service into svc, and says when the change applies.
func configSet(t target, pos []string, svc *service) error {
	usage := errors.New(`usage: tarmac config set start|pre-deploy|schedule|healthcheck|port|sleep "<value>" (empty to clear)`)
	if len(pos) < 2 || pos[0] != "set" {
		return usage
	}
	body, err := configBody(pos[1], strings.Join(pos[2:], " "), usage)
	if err != nil {
		return err
	}
	if err := sendJSON(http.MethodPatch, t.servicePath(), body, svc); err != nil {
		return err
	}
	if pos[1] == "sleep" {
		fmt.Println("Saved; it applies now.")
	} else if pos[1] == "schedule" {
		fmt.Println("Saved; it applies from the next minute.")
	} else {
		fmt.Println("Saved; it applies from the next deploy (`tarmac redeploy` to apply it now).")
	}
	return nil
}

// configBody is the API request that sets field to value. It returns usage for
// an unknown field, and its own usage error for a value the field can't take.
func configBody(field, value string, usage error) (map[string]any, error) {
	switch field {
	case "port": // the port the app listens on, for images that ignore $PORT
		n := 0
		if value != "" {
			var err error
			if n, err = strconv.Atoi(value); err != nil {
				return nil, errors.New("usage: tarmac config set port <1-65535> (empty: $PORT, 8080)")
			}
		}
		return map[string]any{"port": n}, nil
	case "sleep": // scale to zero after this long without requests
		secs := 0
		if value != "" && value != "off" && value != "never" {
			d, err := time.ParseDuration(value)
			if err != nil {
				return nil, errors.New("usage: tarmac config set sleep <10m | 1h | off>")
			}
			secs = int(d.Seconds())
		}
		return map[string]any{"sleep_after_s": secs}, nil
	}
	key, ok := map[string]string{"start": "start_command", "pre-deploy": "pre_deploy",
		"schedule": "schedule", "healthcheck": "healthcheck_path"}[field]
	if !ok {
		return nil, usage
	}
	return map[string]any{key: value}, nil
}

// printConfig prints a service's settings, those that apply to its type.
func printConfig(svc service) {
	fmt.Printf("type:        %s\nstart:       %s\npre-deploy:  %s\n", svc.Type, orDefault(svc.StartCommand), orDefault(svc.PreDeploy))
	if svc.Type == "cron" {
		fmt.Printf("schedule:    %s (UTC)\nnext run:    %s\n", svc.Schedule, orDefault(svc.NextRun))
	}
	if svc.Type == "app" {
		fmt.Printf("healthcheck: %s\n", orDefault(svc.Healthcheck))
		port := "$PORT (8080)"
		if svc.Port > 0 {
			port = strconv.Itoa(svc.Port)
		}
		sleep := "never"
		if svc.SleepAfter > 0 {
			sleep = "after " + (time.Duration(svc.SleepAfter) * time.Second).String() + " without requests"
			if svc.Sleeping {
				sleep += " (asleep now; the next request wakes it)"
			}
		}
		fmt.Printf("port:        %s\nsleep:       %s\n", port, sleep)
	}
	if svc.MaxReplicas > 0 {
		fmt.Printf("autoscale:   %s\n", autoscaleText(svc))
	}
	for _, v := range svc.Volumes {
		fmt.Printf("volume:      %s\n", v.Path)
	}
}

// orDefault is s, or "(default)" when it's empty.
func orDefault(s string) string {
	if s == "" {
		return "(default)"
	}
	return s
}
