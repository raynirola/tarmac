package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/term"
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
	file := flags.String("file", "", "set: read KEY=value lines from this env file (- for stdin)")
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
		set := map[string]string{}
		if *file != "" {
			parsed, err := readEnvFile(*file)
			if err != nil {
				return err
			}
			maps.Copy(set, parsed)
		}
		if len(pos) == 0 && len(set) == 0 {
			return errors.New("usage: tarmac vars set [--shared | --env-wide] KEY=value ... | KEY (value from a prompt or stdin) | --file .env")
		}
		var inline []string
		for _, kv := range pos {
			k, v, ok := strings.Cut(kv, "=")
			if !ok { // just KEY: its value from a hidden prompt, or stdin, never the arguments
				if len(pos) > 1 {
					return fmt.Errorf("%q: give one KEY alone to read its value from a prompt or stdin", kv)
				}
				value, err := readValue(k)
				if err != nil {
					return err
				}
				set[k] = value
				continue
			}
			set[k] = v
			if sensitiveName.MatchString(k) {
				inline = append(inline, k)
			}
		}
		if len(inline) > 0 {
			fmt.Fprintf(os.Stderr, "note: %s's value is in this command's arguments, which other processes here can read (and your shell history keeps). "+
				"tarmac vars set %s reads it from a hidden prompt or stdin instead.\n", strings.Join(inline, ", "), inline[0])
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

// sensitiveName is a variable whose value is likely a secret, worth a note when it's
// given in the command's arguments.
var sensitiveName = regexp.MustCompile(`(?i)(SECRET|TOKEN|PASSWORD|PASSWD|PASS$|PRIVATE|CREDENTIAL|API_?KEY|ACCESS_?KEY|AUTH|DSN|_KEY$)`)

// readValue is KEY's value: typed at a hidden prompt on a terminal, or all of stdin
// (less one trailing newline) when it's piped, as in tarmac vars set KEY < key.pem.
func readValue(key string) (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintf(os.Stderr, "Value for %s: ", key)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		if len(b) == 0 {
			return "", fmt.Errorf("no value for %s", key)
		}
		return string(b), nil
	}
	b, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", err
	}
	v := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	return v, nil
}

// readEnvFile reads KEY=value lines from a .env file (or stdin, for "-"): blank lines
// and # comments skipped, an "export " prefix allowed, values optionally quoted
// ("..." with escapes such as \n, or '...' as is).
func readEnvFile(path string) (map[string]string, error) {
	var r io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	vars := map[string]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("%s:%d: expected KEY=value", path, n)
		}
		v = strings.TrimSpace(v)
		switch {
		case len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"':
			u, err := strconv.Unquote(v)
			if err != nil {
				return nil, fmt.Errorf("%s:%d: %v", path, n, err)
			}
			v = u
		case len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'':
			v = v[1 : len(v)-1]
		default:
			if i := strings.Index(v, " #"); i >= 0 { // a trailing comment
				v = strings.TrimSpace(v[:i])
			}
		}
		vars[k] = v
	}
	return vars, sc.Err()
}
