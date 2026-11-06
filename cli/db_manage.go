// tarmac db upkeep: engine settings, read replicas, restarts, failover,
// version upgrades and password rotation. The tarmac db verb table is in db.go.

package main

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// dbSettings runs tarmac db settings, which shows a database's engine settings,
// and tarmac db set, which changes some (key=value) and then shows them.
func dbSettings(a dbArgs) error {
	sub, pos := a.sub, a.pos
	if len(pos) < 1 || (sub == "set" && len(pos) < 2) {
		return errors.New("usage: tarmac db settings <name> | tarmac db set <name> key=value ...")
	}
	db := a.db(pos[0])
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
}

// dbReplicas sets how many read replicas a Postgres database has (0 removes them).
func dbReplicas(a dbArgs) error {
	pos := a.pos
	if len(pos) != 2 {
		return errors.New("usage: tarmac db replicas <name> <count>   (0 removes them)")
	}
	n, err := strconv.Atoi(pos[1])
	if err != nil {
		return fmt.Errorf("%q isn't a number", pos[1])
	}
	fmt.Printf("Setting %s to %d read replica(s); new ones copy the primary first...\n", pos[0], n)
	var svc service
	if err := sendJSON(http.MethodPatch, a.db(pos[0]).servicePath(), map[string]int{"read_replicas": n}, &svc); err != nil {
		return err
	}
	if n > 0 {
		fmt.Printf("✓ %d read replica(s) streaming; linked services read from %s-replica (DATABASE_READ_URL, DB_READ_HOST)\n", n, pos[0])
	} else {
		fmt.Println("✓ read replicas removed")
	}
	return nil
}

// dbRestart starts a database again on its data and waits for it.
func dbRestart(a dbArgs) error {
	if len(a.pos) != 1 {
		return errors.New("usage: tarmac db restart <name>")
	}
	return restartService(a.db(a.pos[0]))
}

// dbFailover turns automatic failover to the read replica on or off.
func dbFailover(a dbArgs) error {
	pos := a.pos
	if len(pos) != 2 || (pos[1] != "on" && pos[1] != "off") {
		return errors.New("usage: tarmac db failover <name> on|off")
	}
	if err := sendJSON(http.MethodPatch, a.db(pos[0]).servicePath(), map[string]bool{"failover": pos[1] == "on"}, nil); err != nil {
		return err
	}
	if pos[1] == "on" {
		fmt.Printf("✓ automatic failover is on: if %s's node goes down, its read replica takes over\n", pos[0])
	} else {
		fmt.Printf("✓ automatic failover is off for %s\n", pos[0])
	}
	return nil
}

// dbUpgrade moves a database to the newest image of its version or, with --to
// (or a second argument) and after confirmation, to another version, and waits
// for it to come back.
func dbUpgrade(a dbArgs) error {
	pos := a.pos
	if len(pos) == 2 && a.to == "" {
		a.to = pos[1]
	}
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New("usage: tarmac db upgrade <name> [--to version]   (without --to: the newest image of its version)")
	}
	dt := a.db(pos[0])
	var svc service
	if err := getJSON(dt.servicePath(), &svc); err != nil {
		return err
	}
	if a.to == "" || a.to == svc.Version {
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
	if err := confirm(fmt.Sprintf("Upgrade %s from %s %s to %s? It's down while it restarts (a Postgres major copies its data first).", pos[0], svc.Engine, svc.Version, a.to), pos[0], a.yes); err != nil {
		return err
	}
	if err := sendJSON(http.MethodPost, dt.servicePath()+"/upgrade", map[string]string{"to": a.to}, nil); err != nil {
		return err
	}
	fmt.Printf("Upgrading %s to %s", pos[0], a.to)
	return awaitService(dt)
}

// dbPassword gives a database a new password, after confirmation; the API
// redeploys its linked services with it.
func dbPassword(a dbArgs) error {
	pos := a.pos
	if len(pos) != 1 {
		return errors.New("usage: tarmac db password <name>   (a new password; linked services redeploy with it)")
	}
	if err := confirm("Give "+pos[0]+" a new password? Linked services redeploy with it; anything else using the old one stops connecting.", pos[0], a.yes); err != nil {
		return err
	}
	if err := sendJSON(http.MethodPost, a.db(pos[0]).servicePath()+"/password/rotate", nil, nil); err != nil {
		return err
	}
	fmt.Printf("✓ %s has a new password; linked services are redeploying with it\n", pos[0])
	return nil
}
