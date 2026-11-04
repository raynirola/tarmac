// Command neo is the neocloud CLI.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const usageText = `neo: deploy apps to neocloud

apps
  neo deploy [--name app] [dir]           build and deploy a folder (default: the current one)
  neo apps                                list apps
  neo logs [-f] <app>                     show an app's output (-f to follow)
  neo destroy <app>                       stop an app and delete it
  neo config [--app app]                  show app settings
  neo config set [--app app] pre-deploy "<command>"
                                          run a command before each deploy goes live,
                                          e.g. "php artisan migrate --force"

environment variables
  neo env [--app app]                     list an app's variables and where they come from
  neo env set [--app app] KEY=value ...   set variables and redeploy
  neo env unset [--app app] KEY ...       remove variables and redeploy

databases
  neo db types                            database types and versions
  neo db create <type> [name] [--version v] [--attach app] [--prefix PREFIX]
  neo db list                             list databases
  neo db info <name>                      connection details
  neo db attach <name> [--app app] [--prefix PREFIX]
                                          give an app the database's variables, and redeploy it
  neo db detach <name> [--app app]
  neo db destroy <name> [--yes]           delete a database and all its data

  neo status                              platform health

--app defaults to the current folder's name, the same name 'neo deploy' uses.
`

var apiURL = func() string {
	if v := os.Getenv("NEO_API_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:8080"
}()

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "deploy":
		err = deploy(args)
	case "apps":
		err = apps()
	case "logs":
		err = logs(args)
	case "destroy":
		err = destroy(args)
	case "env":
		err = envCmd(args)
	case "config":
		err = configCmd(args)
	case "db":
		err = dbCmd(args)
	case "status":
		err = status()
	case "help", "-h", "--help":
		fmt.Print(usageText)
	default:
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type deployment struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Status  string `json:"status"`
	URL     string `json:"url"`
	Error   string `json:"error"`
}

func inProgress(status string) bool {
	return status == "queued" || status == "building" || status == "deploying"
}

// parseFlags parses flags that may come before, between or after positional
// arguments, and returns the positional ones.
func parseFlags(flags *flag.FlagSet, args []string) []string {
	var positional []string
	for {
		flags.Parse(args)
		args = flags.Args()
		if len(args) == 0 {
			return positional
		}
		positional, args = append(positional, args[0]), args[1:]
	}
}

// appFlag adds --app, defaulting to the current folder's name.
func appFlag(flags *flag.FlagSet) *string {
	def := ""
	if wd, err := os.Getwd(); err == nil {
		def = slugify(filepath.Base(wd))
	}
	return flags.String("app", def, "app name (default: the current folder's name)")
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	return s
}

func getJSON(path string, v any) error {
	resp, err := http.Get(apiURL + path)
	if err != nil {
		return unreachable(err)
	}
	return decode(resp, v)
}

// sendJSON sends body (if non-nil) as JSON and decodes the response into out (if non-nil).
func sendJSON(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, apiURL+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return unreachable(err)
	}
	return decode(resp, out)
}

// decode reads a JSON response into v (if non-nil), turning API errors into Go errors.
func decode(resp *http.Response, v any) error {
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.NewDecoder(resp.Body).Decode(&e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("API returned %s", resp.Status)
	}
	if v == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func unreachable(err error) error {
	return fmt.Errorf("can't reach the neocloud API at %s (is `just dev` running?): %w", apiURL, err)
}
