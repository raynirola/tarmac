package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func dbCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tarmac db <types|create|info|link|unlink> (see tarmac help)")
	}
	sub, args := args[0], args[1:]
	flags := flag.NewFlagSet("db "+sub, flag.ExitOnError)
	tf := addTargetFlags(flags)
	version := flags.String("version", "", "version (default: the newest supported)")
	linkTo := flags.String("link", "", "service to link the new database to")
	to := flags.String("to", "", "service to link to (default: this folder's service)")
	from := flags.String("from", "", "service to unlink from (default: this folder's service)")
	prefix := flags.String("prefix", "", "prefix for the injected variables, e.g. CACHE")
	into := flags.String("into", "", "restore into this database instead (same engine; -e for another environment)")
	keep := flags.Int("keep", 0, "scheduled backups to keep")
	yes := flags.Bool("yes", false, "don't ask for confirmation")
	toTime := flags.String("to-time", "", `point-in-time restore: the moment, e.g. "2026-11-04 08:39:09" (UTC)`)
	toEnv := flags.String("to-env", "", "point-in-time restore: the environment for the restored database (default: the same)")
	tunnelOnly := flags.Bool("tunnel", false, "connect: keep a local port open for GUI clients instead of opening the client")
	localPort := flags.Int("port", 0, "connect: the local port (default: any free one)")
	pos := parseFlags(flags, args)
	t := tf.resolve(".")

	switch sub {
	case "types":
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

	case "create":
		if len(pos) < 1 || len(pos) > 2 {
			return errors.New("usage: tarmac db create <engine> [name] [--link service] [--prefix P] [--version v] (see tarmac db types)")
		}
		req := map[string]string{"engine": pos[0], "version": *version, "link": *linkTo, "prefix": *prefix}
		if len(pos) == 2 {
			req["name"] = pos[1]
		}
		var svc service
		if err := sendJSON(http.MethodPost, t.envPath()+"/services", req, &svc); err != nil {
			return err
		}
		fmt.Printf("Creating %s (%s %s) in %s/%s", svc.Name, svc.Engine, svc.Version, t.Project, t.Environment)
		db := target{t.Project, t.Environment, svc.Name}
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
		if *linkTo == "" {
			fmt.Printf("Link it to a service with: tarmac db link %s --to <service>\n", svc.Name)
			return nil
		}
		fmt.Printf("Linked to %s.\n", *linkTo)
		return followLatest(target{t.Project, t.Environment, *linkTo})

	case "connect":
		if len(pos) != 1 {
			return errors.New("usage: tarmac db connect <name> [--tunnel] [--port N]")
		}
		return dbConnect(target{t.Project, t.Environment, pos[0]}, *tunnelOnly, *localPort)

	case "info":
		if len(pos) != 1 {
			return errors.New("usage: tarmac db info <name>")
		}
		var svc service
		if err := getJSON(target{t.Project, t.Environment, pos[0]}.servicePath(), &svc); err != nil {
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
		fmt.Fprintf(tw, "Linked to:\t%s\n", orDash(strings.Join(svc.LinkedBy, ", ")))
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

	case "link", "unlink":
		if len(pos) != 1 {
			return fmt.Errorf("usage: tarmac db %s <name> [--%s service]", sub, map[string]string{"link": "to", "unlink": "from"}[sub])
		}
		user := t
		if *to != "" {
			user.Service = *to
		}
		if *from != "" {
			user.Service = *from
		}
		var resp struct{ Deployment *deployment }
		var err error
		if sub == "link" {
			err = sendJSON(http.MethodPost, user.servicePath()+"/links", map[string]string{"target": pos[0], "prefix": *prefix}, &resp)
		} else {
			err = sendJSON(http.MethodDelete, user.servicePath()+"/links/"+url.PathEscape(pos[0]), nil, &resp)
		}
		if err != nil {
			return err
		}
		fmt.Printf("%sed %s and %s.\n", map[string]string{"link": "Link", "unlink": "Unlink"}[sub], pos[0], user)
		if resp.Deployment == nil {
			return followAll(nil, user.Service)
		}
		return follow(*resp.Deployment)

	case "backup":
		if len(pos) != 1 {
			return errors.New("usage: tarmac db backup <name>")
		}
		db := target{t.Project, t.Environment, pos[0]}
		var b backup
		if err := sendJSON(http.MethodPost, db.servicePath()+"/backups", nil, &b); err != nil {
			return err
		}
		fmt.Printf("Backing up %s (%s)", pos[0], b.ID)
		for b.Status == "running" {
			time.Sleep(time.Second)
			fmt.Print(".")
			if err := getJSON("/v1/backups/"+b.ID, &b); err != nil {
				return err
			}
		}
		fmt.Println()
		if b.Status != "completed" {
			return fmt.Errorf("backup failed: %s", b.Error)
		}
		fmt.Printf("✓ %s: %d bytes. Restore with: tarmac db restore %s\n", b.ID, b.SizeBytes, b.ID)
		return nil

	case "backups":
		if len(pos) != 1 {
			return errors.New("usage: tarmac db backups <name>")
		}
		var bs []backup
		if err := getJSON(target{t.Project, t.Environment, pos[0]}.servicePath()+"/backups", &bs); err != nil {
			return err
		}
		if len(bs) == 0 {
			fmt.Printf("%s has no backups. Make one: tarmac db backup %s\n", pos[0], pos[0])
			return nil
		}
		tw := table()
		fmt.Fprintln(tw, "BACKUP\tSTATUS\tTRIGGER\tSIZE\tSTARTED\tERROR")
		for _, b := range bs {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", b.ID, b.Status, b.Trigger, b.SizeBytes, ago(b.StartedAt), b.Error)
		}
		return tw.Flush()

	case "restore":
		if *toTime != "" {
			if len(pos) != 1 {
				return errors.New(`usage: tarmac db restore <database> --to-time "2026-11-04 08:39:09" [--into new-name] [--to-env env]`)
			}
			return restorePointInTime(target{t.Project, t.Environment, pos[0]}, *toTime, *into, *toEnv)
		}
		if len(pos) != 1 {
			return errors.New("usage: tarmac db restore <backup> [-e env --into database] [--yes], or tarmac db restore <database> --to-time <time>")
		}
		req := map[string]string{"service": *into}
		where := "the database it came from"
		if *into != "" {
			req["environment"] = t.Environment
			where = t.Environment + "/" + *into
		}
		if err := confirm("This replaces all data in "+where+" with backup "+pos[0]+".", pos[0], *yes); err != nil {
			return err
		}
		var res struct{ Restored, Into string }
		if err := sendJSON(http.MethodPost, "/v1/backups/"+url.PathEscape(pos[0])+"/restore", req, &res); err != nil {
			return err
		}
		fmt.Printf("✓ Restored %s into %s\n", res.Restored, res.Into)
		return nil

	case "settings", "set":
		if len(pos) < 1 || (sub == "set" && len(pos) < 2) {
			return errors.New("usage: tarmac db settings <name> | tarmac db set <name> key=value ...")
		}
		db := target{t.Project, t.Environment, pos[0]}
		var svc service
		if sub == "set" {
			set := map[string]string{}
			for _, kv := range pos[1:] {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return fmt.Errorf("%q: expected key=value", kv)
				}
				set[k] = v
			}
			if err := sendJSON(http.MethodPatch, db.servicePath(), map[string]any{"settings": set}, &svc); err != nil {
				return err
			}
			fmt.Printf("Applied to %s.\n", pos[0])
		} else if err := getJSON(db.servicePath(), &svc); err != nil {
			return err
		}
		if len(svc.SettingDefs) == 0 {
			fmt.Printf("%s (%s) has no settings.\n", pos[0], svc.Engine)
			return nil
		}
		tw := table()
		fmt.Fprintln(tw, "SETTING\tVALUE\tDEFAULT\tMEANING")
		for _, d := range svc.SettingDefs {
			meaning := d.Description
			if len(d.Choices) > 0 {
				meaning += " (" + strings.Join(d.Choices, ", ") + ")"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", d.Key, orQuote(svc.Settings[d.Key]), orQuote(d.Default), meaning)
		}
		return tw.Flush()

	case "replicas":
		if len(pos) != 2 {
			return errors.New("usage: tarmac db replicas <name> <count>   (0 removes them)")
		}
		n, err := strconv.Atoi(pos[1])
		if err != nil {
			return fmt.Errorf("%q isn't a number", pos[1])
		}
		fmt.Printf("Setting %s to %d read replica(s); new ones copy the primary first...\n", pos[0], n)
		var svc service
		if err := sendJSON(http.MethodPatch, target{t.Project, t.Environment, pos[0]}.servicePath(), map[string]int{"read_replicas": n}, &svc); err != nil {
			return err
		}
		if n > 0 {
			fmt.Printf("✓ %d read replica(s) streaming; linked services read from %s-replica (DATABASE_READ_URL, DB_READ_HOST)\n", n, pos[0])
		} else {
			fmt.Println("✓ read replicas removed")
		}
		return nil

	case "restart":
		if len(pos) != 1 {
			return errors.New("usage: tarmac db restart <name>")
		}
		return restartService(target{t.Project, t.Environment, pos[0]})

	case "failover":
		if len(pos) != 2 || (pos[1] != "on" && pos[1] != "off") {
			return errors.New("usage: tarmac db failover <name> on|off")
		}
		if err := sendJSON(http.MethodPatch, target{t.Project, t.Environment, pos[0]}.servicePath(), map[string]bool{"failover": pos[1] == "on"}, nil); err != nil {
			return err
		}
		if pos[1] == "on" {
			fmt.Printf("✓ automatic failover is on: if %s's node goes down, its read replica takes over\n", pos[0])
		} else {
			fmt.Printf("✓ automatic failover is off for %s\n", pos[0])
		}
		return nil

	case "upgrade":
		if len(pos) == 2 && *to == "" {
			*to = pos[1]
		}
		if len(pos) < 1 || len(pos) > 2 {
			return errors.New("usage: tarmac db upgrade <name> [--to version]   (without --to: the newest image of its version)")
		}
		dt := target{t.Project, t.Environment, pos[0]}
		var svc service
		if err := getJSON(dt.servicePath(), &svc); err != nil {
			return err
		}
		if *to == "" || *to == svc.Version {
			fmt.Printf("Checking for a newer %s %s image...\n", svc.Engine, svc.Version)
			var res struct{ Updated bool }
			if err := sendJSON(http.MethodPost, dt.servicePath()+"/upgrade", nil, &res); err != nil {
				return err
			}
			if !res.Updated {
				fmt.Printf("✓ %s is up to date\n", pos[0])
				return nil
			}
			fmt.Printf("✓ %s restarted on the newest %s %s image\n", pos[0], svc.Engine, svc.Version)
			return nil
		}
		if err := confirm(fmt.Sprintf("Upgrade %s from %s %s to %s? It's down while it restarts (a Postgres major copies its data first).", pos[0], svc.Engine, svc.Version, *to), pos[0], *yes); err != nil {
			return err
		}
		if err := sendJSON(http.MethodPost, dt.servicePath()+"/upgrade", map[string]string{"to": *to}, nil); err != nil {
			return err
		}
		fmt.Printf("Upgrading %s to %s", pos[0], *to)
		return awaitService(dt)

	case "password":
		if len(pos) != 1 {
			return errors.New("usage: tarmac db password <name>   (a new password; linked services redeploy with it)")
		}
		if err := confirm("Give "+pos[0]+" a new password? Linked services redeploy with it; anything else using the old one stops connecting.", pos[0], *yes); err != nil {
			return err
		}
		if err := sendJSON(http.MethodPost, target{t.Project, t.Environment, pos[0]}.servicePath()+"/password/rotate", nil, nil); err != nil {
			return err
		}
		fmt.Printf("✓ %s has a new password; linked services are redeploying with it\n", pos[0])
		return nil

	case "pitr":
		if len(pos) == 2 && (pos[1] == "on" || pos[1] == "off") {
			if pos[1] == "off" {
				if err := confirm("This turns off point-in-time restore for "+pos[0]+" and deletes its archive.", pos[0], *yes); err != nil {
					return err
				}
			}
			if err := sendJSON(http.MethodPut, target{t.Project, t.Environment, pos[0]}.servicePath()+"/pitr", map[string]bool{"enabled": pos[1] == "on"}, nil); err != nil {
				return err
			}
			if pos[1] == "on" {
				fmt.Printf("Turning on point-in-time restore for %s: it restarts (a few seconds) to archive its log continuously,\nthen takes its first base backup. Check with: tarmac db pitr %s\n", pos[0], pos[0])
			} else {
				fmt.Printf("Point-in-time restore is off for %s, and its archive is being deleted.\n", pos[0])
			}
			return nil
		}
		if len(pos) != 1 {
			return errors.New("usage: tarmac db pitr <name> [on | off]")
		}
		return pitrStatus(target{t.Project, t.Environment, pos[0]})

	case "backup-schedule":
		if len(pos) != 2 {
			return errors.New(`usage: tarmac db backup-schedule <name> "<cron, UTC>" [--keep 7]   ("" turns it off)`)
		}
		set := map[string]any{"backup_schedule": pos[1]}
		if *keep > 0 {
			set["backup_retention"] = *keep
		}
		var svc service
		if err := sendJSON(http.MethodPatch, target{t.Project, t.Environment, pos[0]}.servicePath(), set, &svc); err != nil {
			return err
		}
		if svc.BackupSchedule == "" {
			fmt.Printf("Scheduled backups of %s are off.\n", pos[0])
		} else {
			fmt.Printf("%s is backed up on %q (UTC), keeping the newest %d.\n", pos[0], svc.BackupSchedule, svc.BackupRetention)
		}
		return nil
	}
	return fmt.Errorf("unknown command: tarmac db %s (see tarmac help)", sub)
}

func orQuote(s string) string {
	if s == "" {
		return "''"
	}
	return s
}

type backup struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Trigger   string `json:"trigger"`
	SizeBytes int64  `json:"size_bytes"`
	Error     string `json:"error"`
	StartedAt string `json:"started_at"`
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

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

type pitrState struct {
	Enabled, Provisioning bool
	Since, Earliest       *time.Time
	Latest                *time.Time
	LastBaseAt            *time.Time `json:"last_base_backup_at"`
	Archived, Failed      int
	BaseBackups           []struct {
		Name     string
		Finished time.Time
	} `json:"base_backups"`
}

func pitrStatus(t target) error {
	var st pitrState
	if err := getJSON(t.servicePath()+"/pitr", &st); err != nil {
		return err
	}
	if !st.Enabled {
		fmt.Printf("Point-in-time restore is off for %s. Turn it on: tarmac db pitr %s on\n", t.Service, t.Service)
		return nil
	}
	tw := table()
	fmt.Fprintf(tw, "Point-in-time restore:\ton since %s\n", local(st.Since))
	switch {
	case st.Earliest == nil && st.Provisioning:
		fmt.Fprintf(tw, "Restorable:\tnot yet: restarting to archive, then the first base backup\n")
	case st.Earliest == nil:
		fmt.Fprintf(tw, "Restorable:\tnot yet: waiting for the first base backup\n")
	default:
		fmt.Fprintf(tw, "Restorable:\tany moment from %s to now\n", local(st.Earliest))
	}
	fmt.Fprintf(tw, "Log archived:\t%d segments, last %s\n", st.Archived, local(st.Latest))
	if st.Failed > 0 {
		fmt.Fprintf(tw, "Archive failures:\t%d (check the database's logs)\n", st.Failed)
	}
	fmt.Fprintf(tw, "Base backups:\t%d (daily; a week is kept)\n", len(st.BaseBackups))
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Printf("\nRestore into a new database: tarmac db restore %s --to-time \"%s\"\n", t.Service, time.Now().UTC().Add(-10*time.Minute).Format("2006-01-02 15:04:05"))
	return nil
}

func local(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format("Jan 02 15:04:05 MST")
}

// restorePointInTime makes a new database from t as it was at when, and waits for it.
func restorePointInTime(t target, when, name, toEnv string) error {
	var svc service
	if err := sendJSON(http.MethodPost, t.servicePath()+"/pitr/restore", map[string]string{"time": when, "name": name, "environment": toEnv}, &svc); err != nil {
		return err
	}
	env := t.Environment
	if toEnv != "" {
		env = toEnv
	}
	fmt.Printf("Restoring %s as it was at %s into a new database, %s/%s.\nFetching a base backup and replaying the log", t.Service, when, env, svc.Name)
	dst := target{t.Project, env, svc.Name}
	if status, errMsg, err := waitService(dst); err == nil {
		if status == "failed" {
			fmt.Println()
			return fmt.Errorf("restoring failed: %s", errMsg)
		}
		fmt.Printf("\n✓ %s is ready, with %s's data as of %s. %s keeps running unchanged.\n", svc.Name, t.Service, when, t.Service)
		fmt.Printf("  Point a service at it: tarmac db unlink %s --from <service> && tarmac db link %s --to <service>\n", t.Service, svc.Name)
		return nil
	}
	for { // the stream isn't available: poll
		time.Sleep(2 * time.Second)
		if err := getJSON(dst.servicePath(), &svc); err != nil {
			return err
		}
		switch svc.Status {
		case "ready":
			fmt.Printf("\n✓ %s is ready, with %s's data as of %s. %s keeps running unchanged.\n", svc.Name, t.Service, when, t.Service)
			fmt.Printf("  Point a service at it: tarmac db unlink %s --from <service> && tarmac db link %s --to <service>\n", t.Service, svc.Name)
			return nil
		case "failed":
			fmt.Println()
			return fmt.Errorf("restoring failed: %s", svc.Error)
		}
		fmt.Print(".")
	}
}
