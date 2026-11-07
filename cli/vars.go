// tarmac vars: listing, setting and unsetting variables for a service, a whole
// environment or a whole project, with values from the arguments, a hidden
// prompt, stdin or an env file.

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
	"slices"
	"strconv"
	"strings"

	"golang.org/x/term"
)

// varsArgs is one tarmac vars invocation: its positional arguments after the
// verb, the API path and description of the variables' scope, and --file.
type varsArgs struct {
	pos         []string
	path, scope string
	file        string
	secret      bool
}

// varsVerbs maps each tarmac vars verb to the function that runs it.
var varsVerbs = map[string]func(varsArgs) error{"list": varsList, "set": varsSet, "unset": varsUnset}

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
	secret := flags.Bool("secret", false, "set: keep the values hidden once saved (dashboard, API and CLI)")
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
	return varsVerbs[sub](varsArgs{pos: pos, path: path, scope: scope, file: *file, secret: *secret})
}

// varsList prints the variables in scope, with where each value comes from and
// any reference that doesn't resolve.
func varsList(a varsArgs) error {
	var vars []struct {
		Key, Value, Source, Raw, Problem string
		Secret                           bool
	}
	if err := getJSON(a.path, &vars); err != nil {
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
		value := v.Value
		if v.Secret {
			value = "(secret)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", v.Key, value, source)
	}
	return tw.Flush()
}

// varsSet sets variables from --file and the arguments, warns about secrets
// given in the arguments, and follows the redeploys the change triggers.
func varsSet(a varsArgs) error {
	set := map[string]string{}
	if a.file != "" {
		parsed, err := readEnvFile(a.file)
		if err != nil {
			return err
		}
		maps.Copy(set, parsed)
	}
	if len(a.pos) == 0 && len(set) == 0 {
		return errors.New("usage: tarmac vars set [--shared | --env-wide] KEY=value ... | KEY (value from a prompt or stdin) | --file .env")
	}
	inline, err := varsFromArgs(a.pos, set)
	if err != nil {
		return err
	}
	if len(inline) > 0 {
		fmt.Fprintf(os.Stderr, "note: %s's value is in this command's arguments, which other processes here can read (and your shell history keeps). "+
			"tarmac vars set %s reads it from a hidden prompt or stdin instead.\n", strings.Join(inline, ", "), inline[0])
	}
	body := map[string]any{"set": set}
	if a.secret {
		body["secret"] = slices.Sorted(maps.Keys(set))
	}
	return updateVars(a.path, body, "Set", a.scope)
}

// varsFromArgs adds each KEY=value in pos to set, or for a lone KEY its value
// from a hidden prompt or stdin. It returns the keys that look secret but had
// their values in the arguments.
func varsFromArgs(pos []string, set map[string]string) ([]string, error) {
	var inline []string
	for _, kv := range pos {
		k, v, ok := strings.Cut(kv, "=")
		if !ok { // just KEY: its value from a hidden prompt, or stdin, never the arguments
			if len(pos) > 1 {
				return nil, fmt.Errorf("%q: give one KEY alone to read its value from a prompt or stdin", kv)
			}
			value, err := readValue(k)
			if err != nil {
				return nil, err
			}
			set[k] = value
			continue
		}
		set[k] = v
		if sensitiveName.MatchString(k) {
			inline = append(inline, k)
		}
	}
	return inline, nil
}

// varsUnset removes the named variables and follows the redeploys that triggers.
func varsUnset(a varsArgs) error {
	if len(a.pos) == 0 {
		return errors.New("usage: tarmac vars unset [--shared | --env-wide] KEY ...")
	}
	return updateVars(a.path, map[string]any{"unset": a.pos}, "Removed", a.scope)
}

// updateVars sends a variable change to path, says what changed on scope, and
// follows the redeploys it triggered.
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
