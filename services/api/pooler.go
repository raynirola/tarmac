// Connection pooling: `tarmac db set db pooling=on` runs PgBouncer next to a Postgres
// database, at <name>-pooler on the environment's network, and gives the services that use it
// DATABASE_POOL_URL (DATABASE_URL stays direct, for migrations and session features).
// The pooler follows the database: started when it's ready or its settings change,
// recreated on a failover or restart (it finds the primary by name), removed with it.
// What runs as the pooler comes from the engine (engines.Poolable).

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"tarmac/api/engines"
)

// poolerContainer names svc's pooler container.
func poolerContainer(svc Service) string { return "tarmac-" + svc.ID + "-pooler" }

// poolerHost is the private DNS name of svc's pooler.
func poolerHost(svc Service) string { return svc.Name + "-pooler" }

// poolingOn reports whether svc's engine can pool connections and its pooling setting
// is on.
func poolingOn(svc Service) bool {
	e, ok := engines.Get(svc.Engine)
	if !ok {
		return false
	}
	if _, ok := e.(engines.Poolable); !ok {
		return false
	}
	return engines.Effective(e, svc.SettingOverrides)["pooling"] == "on"
}

// syncPooler makes the pooler match the database's settings: running (recreated, so a
// changed mode or size applies) or gone. It reports whether the variables of the services that use it
// changed (pooling turned on or off).
func (s *server) syncPooler(ctx context.Context, svc Service) (changed bool, err error) {
	e, ok := engines.Get(svc.Engine)
	pool, poolable := e.(engines.Poolable)
	if !ok || !poolable {
		return false, nil
	}
	label := "tarmac.pooler-of=" + svc.ID
	had, err := s.removePoolers(ctx, svc, label)
	if err != nil {
		return false, err
	}
	if !poolingOn(svc) {
		return had, nil
	}
	settings := engines.Effective(e, svc.SettingOverrides)
	port := e.Container(svc.Version, svc.Credentials).Port
	spec := pool.PoolerContainer(svc.Credentials, svc.Name, port, settings)
	if err := s.startPooler(ctx, svc, pool, spec); err != nil {
		return false, err
	}
	slog.Info("connection pooler running", "service", svc.Name, "mode", settings["pool_mode"], "size", settings["pool_size"])
	return !had, nil
}

// removePoolers removes svc's pooler containers, which carry label, and reports whether
// there were any. It fails only if one left on the database's own node can't be removed.
func (s *server) removePoolers(ctx context.Context, svc Service, label string) (had bool, err error) {
	had = len(labelledNames(ctx, label)) > 0
	removeLabelled(ctx, label) // on the nodes that answer (one may be left from before a failover)
	if svc.NodeID == "" {
		return had, nil
	}
	// Its own node's above all, even if that node's link is reconnecting: a pooler
	// left there would outlive pooling, or block the next one's name.
	home, err := s.pinnedNode(ctx, svc)
	if err != nil {
		return false, err
	}
	hctx := withNode(ctx, home)
	if left, err := runner.List(hctx, label, true); err == nil && len(left) > 0 {
		had = true
		for _, in := range left {
			if err := runner.Remove(hctx, in.Name); err != nil {
				slog.Error("removing an old connection pooler", "service", svc.ID, "container", in.Name, "err", err)
				return false, fmt.Errorf("couldn't replace %s's connection pooler; try again in a few minutes", svc.Name)
			}
		}
	}
	return had, nil
}

// startPooler runs spec as svc's pooler, next to the database, and waits until it
// answers (waitForPooler).
func (s *server) startPooler(ctx context.Context, svc Service, pool engines.Poolable, spec engines.Container) error {
	name := poolerContainer(svc)
	envFile, cleanup, err := writeEnvFile(spec.Env)
	if err != nil {
		return err
	}
	defer cleanup()
	n, err := s.pinnedNode(ctx, svc) // next to the database
	if err != nil {
		return err
	}
	nctx := withNode(ctx, n)
	if err := pullImage(nctx, n, spec.Image, io.Discard); err != nil {
		return infra(err) // the pooler's image is tarmac's, not the user's
	}
	var started bytes.Buffer
	if err := runner.Start(nctx, InstanceSpec{Name: name, Image: spec.Image, EnvFile: envFile, Network: envNetwork(svc.env),
		Aliases: []string{poolerHost(svc)}, MemoryMB: 128, Labels: []string{"tarmac.service=" + svc.ID, "tarmac.pooler-of=" + svc.ID}}, &started); err != nil {
		slog.Error("starting a connection pooler", "service", svc.ID, "err", err, "output", lastLine(started.String()))
		return fmt.Errorf("couldn't start %s's connection pooler; try again in a few minutes", svc.Name)
	}
	return waitForPooler(ctx, nctx, svc, pool, name)
}

// waitForPooler waits up to 30 seconds for svc's pooler to accept connections and reach
// the database through itself, checked from the database's container. nctx reaches the
// pooler's node, for its logs when it doesn't.
func waitForPooler(ctx, nctx context.Context, svc Service, pool engines.Poolable, name string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		check := pool.PoolerReadyCheck(svc.Credentials, poolerHost(svc))
		cctx, cancel := context.WithTimeout(withNode(ctx, fleet.nodeOf(svc.Container)), 15*time.Second)
		out, err := runner.ExecOutput(cctx, svc.Container, check)
		cancel()
		if err == nil && strings.TrimSpace(out) == "1" {
			return nil
		}
		if err != nil {
			out = err.Error()
		}
		if time.Now().After(deadline) {
			var logs bytes.Buffer
			runner.Logs(nctx, name, 10, false, &logs)
			slog.Error("connection pooler isn't answering", "service", svc.ID, "check", strings.TrimSpace(out))
			msg := svc.Name + "'s connection pooler isn't answering"
			if tail := strings.TrimSpace(logs.String()); tail != "" {
				msg += ": " + tail
			}
			return infra(errors.New(msg)) // its logs name tarmac's own setup: the server log has them
		}
		time.Sleep(time.Second)
	}
}

// labelledNames lists containers with a label on every reachable node.
func labelledNames(ctx context.Context, label string) []string {
	names, _ := labelled(ctx, "label="+label)
	return names
}

// syncPoolerAndUsers syncs the pooler and, if the variables of the services that use it changed,
// redeploys them.
func (s *server) syncPoolerAndUsers(ctx context.Context, svc Service) error {
	changed, err := s.syncPooler(ctx, svc)
	if err != nil || !changed {
		return err
	}
	return s.releaseUsersOfEngine(ctx, svc, "connection pooling of "+svc.Name+" changed")
}
