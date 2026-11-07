// tarmac db (and tarmac add): its shared flags, the verb table, and the verbs
// that create and describe databases. Backups and point-in-time restore
// are in db_backup.go, engine settings and upkeep in db_manage.go, and
// tarmac db connect in db_connect.go.

package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// dbArgs is one tarmac db invocation: the verb, its positional arguments, the
// resolved target and every db flag (all verbs accept all of them).
type dbArgs struct {
	sub string
	pos []string
	t   target

	version, to, into, toTime, toEnv string
	keep, localPort                  int
	yes, tunnelOnly, noEnv           bool
}

// db is the database called name in the invocation's project and environment.
func (a dbArgs) db(name string) target { return target{a.t.Project, a.t.Environment, name} }

// dbVerbs maps each tarmac db verb to the function that runs it.
var dbVerbs = map[string]func(dbArgs) error{
	"types": dbTypes, "create": dbCreate, "connect": dbConnectCmd, "info": dbInfo,
	"backup": dbBackup, "backups": dbBackups, "restore": dbRestore, "backup-schedule": dbBackupSchedule,
	"pitr": dbPITR, "settings": dbSettings, "set": dbSettings, "replicas": dbReplicas,
	"restart": dbRestart, "failover": dbFailover, "upgrade": dbUpgrade, "password": dbPassword,
}

// dbCmd runs tarmac db <verb>. Flags are parsed (exiting on a bad one) and the
// target resolved before the verb is looked up, whatever the verb.
func dbCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tarmac db <types|create|info|connect|...> (see tarmac help)")
	}
	a := parseDBArgs(args[0], args[1:])
	run, ok := dbVerbs[a.sub]
	if !ok {
		return fmt.Errorf("unknown command: tarmac db %s (see tarmac help)", a.sub)
	}
	return run(a)
}

// parseDBArgs parses the flags of tarmac db sub and resolves its target.
func parseDBArgs(sub string, args []string) dbArgs {
	flags := flag.NewFlagSet("db "+sub, flag.ExitOnError)
	tf := addTargetFlags(flags)
	version := flags.String("version", "", "version (default: the newest supported)")
	to := flags.String("to", "", "upgrade: the version to upgrade to")
	noVars := flags.Bool("no-env", false, "create: don't add its variables to the environment")
	into := flags.String("into", "", "restore into this database instead (same engine; -e for another environment)")
	keep := flags.Int("keep", 0, "scheduled backups to keep")
	yes := flags.Bool("yes", false, "don't ask for confirmation")
	toTime := flags.String("to-time", "", `point-in-time restore: the moment, e.g. "2026-11-04 08:39:09" (UTC)`)
	toEnv := flags.String("to-env", "", "point-in-time restore: the environment for the restored database (default: the same)")
	tunnelOnly := flags.Bool("tunnel", false, "connect: keep a local port open for GUI clients instead of opening the client")
	localPort := flags.Int("port", 0, "connect: the local port (default: any free one)")
	pos := parseFlags(flags, args)
	return dbArgs{
		sub: sub, pos: pos, t: tf.resolve("."),
		version: *version, to: *to, noEnv: *noVars, into: *into,
		toTime: *toTime, toEnv: *toEnv, keep: *keep, localPort: *localPort, yes: *yes, tunnelOnly: *tunnelOnly,
	}
}

// dbTypes lists the engines the platform offers, with their versions and abilities.
func dbTypes(dbArgs) error {
	var types []struct {
		Type, Category, Name string
		Versions, Injects    []string
		Settings             []struct{ Key string }
		Backups              bool
		ReadReplicas         bool `json:"read_replicas"`
	}
	if err := getJSON("/v1/engines", &types); err != nil {
		return err
	}
	tw := table()
	fmt.Fprintln(tw, "ENGINE\tCATEGORY\tNAME\tVERSIONS (default first)\tCAN")
	for _, e := range types {
		var can []string
		if e.Backups {
			can = append(can, "backups")
		}
		if e.ReadReplicas {
			can = append(can, "read replicas")
		}
		for _, st := range e.Settings {
			can = append(can, st.Key)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Type, e.Category, e.Name, strings.Join(e.Versions, ", "), strings.Join(can, ", "))
	}
	return tw.Flush()
}

// dbCreate creates a database and waits for it to be ready. Its variables are added
// to the environment as references (unless --no-env), so every service there gets
// them; live ones redeploy with them once it's ready.
func dbCreate(a dbArgs) error {
	t, pos := a.t, a.pos
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New("usage: tarmac db create <engine> [name] [--version v] [--no-env] (see tarmac db types)")
	}
	req := map[string]any{"engine": pos[0], "version": a.version}
	if a.noEnv {
		req["env_variables"] = []string{}
	}
	if len(pos) == 2 {
		req["name"] = pos[1]
	}
	var svc service
	if err := sendJSON(http.MethodPost, t.envPath()+"/services", req, &svc); err != nil {
		return err
	}
	if len(svc.AddedVars) > 0 {
		fmt.Printf("Added to %s's variables: %s (as ${{%s.KEY}} references)\n", t.Environment, strings.Join(svc.AddedVars, ", "), svc.Name)
	}
	if len(svc.KeptVars) > 0 {
		fmt.Printf("Already set in %s, so left as they were: %s\n", t.Environment, strings.Join(svc.KeptVars, ", "))
	}
	fmt.Printf("Creating %s (%s %s) in %s/%s", svc.Name, svc.Engine, svc.Version, t.Project, t.Environment)
	db := a.db(svc.Name)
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
	if len(svc.UsedBy) > 0 {
		fmt.Printf("Redeploying with its variables: %s\n", strings.Join(svc.UsedBy, ", "))
	}
	return nil
}

// dbConnectCmd runs tarmac db connect <name>.
func dbConnectCmd(a dbArgs) error {
	if len(a.pos) != 1 {
		return errors.New("usage: tarmac db connect <name> [--tunnel] [--port N]")
	}
	return dbConnect(a.db(a.pos[0]), a.tunnelOnly, a.localPort)
}

// dbInfo prints a database's connection details, who uses it, and its settings.
func dbInfo(a dbArgs) error {
	t, pos := a.t, a.pos
	if len(pos) != 1 {
		return errors.New("usage: tarmac db info <name>")
	}
	var svc service
	if err := getJSON(a.db(pos[0]).servicePath(), &svc); err != nil {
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
	fmt.Fprintf(tw, "Used by:\t%s\n", orDash(strings.Join(svc.UsedBy, ", ")))
	if svc.ReadReplicas > 0 {
		fmt.Fprintf(tw, "Read replicas:\t%d, at %s-replica\n", svc.ReadReplicas, svc.Name)
	}
	if svc.Engine == "postgres" {
		fmt.Fprintf(tw, "Point-in-time restore:\t%s\n", map[bool]string{true: "on (tarmac db pitr " + svc.Name + ")", false: "off"}[svc.PITR])
	}
	for _, d := range svc.SettingDefs {
		fmt.Fprintf(tw, "%s:\t%s\n", d.Key, orQuote(svc.Settings[d.Key]))
	}
	return tw.Flush()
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

// orQuote is s, or a pair of single quotes when it's empty, so an empty setting
// reads as one.
func orQuote(s string) string {
	if s == "" {
		return "''"
	}
	return s
}

// orDash is s, or "-" when it's empty.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
