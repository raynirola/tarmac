package main

// Connection pooling: `tarmac db set db pooling=on` runs PgBouncer next to a Postgres
// database, at <name>-pooler on the environment's network, and gives linked services
// DATABASE_POOL_URL (DATABASE_URL stays direct, for migrations and session features).
// The pooler follows the database: started when it's ready or its settings change,
// recreated on a failover or restart (it finds the primary by name), removed with it.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"tarmac/api/engines"
)

func poolerContainer(svc Service) string { return "tarmac-" + svc.ID + "-pooler" }
func poolerHost(svc Service) string      { return svc.Name + "-pooler" }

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
// changed mode or size applies) or gone. It reports whether linked services' variables
// changed (pooling turned on or off).
func (s *server) syncPooler(ctx context.Context, svc Service) (changed bool, err error) {
	e, ok := engines.Get(svc.Engine)
	pool, poolable := e.(engines.Poolable)
	if !ok || !poolable {
		return false, nil
	}
	name := poolerContainer(svc)
	label := "tarmac.pooler-of=" + svc.ID
	had := len(labelledNames(ctx, label)) > 0
	removeLabelled(ctx, label) // on the nodes that answer (one may be left from before a failover)
	if svc.NodeID != "" {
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
					return false, fmt.Errorf("removing the old pooler: %w", err)
				}
			}
		}
	}
	if !poolingOn(svc) {
		return had, nil
	}
	settings := engines.Effective(e, svc.SettingOverrides)
	port := e.Container(svc.Version, svc.Credentials).Port
	spec := pool.PoolerContainer(svc.Credentials, svc.Name, port, settings)
	envFile, cleanup, err := writeEnvFile(spec.Env)
	if err != nil {
		return false, err
	}
	defer cleanup()
	n, err := s.pinnedNode(ctx, svc) // next to the database
	if err != nil {
		return false, err
	}
	nctx := withNode(ctx, n)
	if err := pullImage(nctx, n, spec.Image, io.Discard); err != nil {
		return false, err
	}
	var started bytes.Buffer
	if err := runner.Start(nctx, InstanceSpec{Name: name, Image: spec.Image, EnvFile: envFile, Network: envNetwork(svc.env),
		Aliases: []string{poolerHost(svc)}, MemoryMB: 128, Labels: []string{"tarmac.service=" + svc.ID, "tarmac.pooler-of=" + svc.ID}}, &started); err != nil {
		return false, fmt.Errorf("starting the pooler: %w: %s", err, lastLine(started.String()))
	}
	// It's up once it accepts connections and reaches the database through itself.
	deadline := time.Now().Add(30 * time.Second)
	for {
		check := []string{engines.ExecEnv("PGPASSWORD", svc.Credentials["password"]), "psql", "-h", poolerHost(svc), "-U", svc.Credentials["user"], "-d", svc.Credentials["database"], "-XAtc", "select 1"}
		cctx, cancel := context.WithTimeout(withNode(ctx, fleet.nodeOf(svc.Container)), 15*time.Second)
		out, err := runner.ExecOutput(cctx, svc.Container, check)
		cancel()
		if err == nil && strings.TrimSpace(out) == "1" {
			break
		}
		if err != nil {
			out = err.Error()
		}
		if time.Now().After(deadline) {
			var logs bytes.Buffer
			runner.Logs(nctx, name, 10, false, &logs)
			return false, fmt.Errorf("the pooler isn't answering: %s %s", strings.TrimSpace(out), strings.TrimSpace(logs.String()))
		}
		time.Sleep(time.Second)
	}
	slog.Info("connection pooler running", "service", svc.Name, "mode", settings["pool_mode"], "size", settings["pool_size"])
	return !had, nil
}

// labelledNames lists containers with a label on every reachable node.
func labelledNames(ctx context.Context, label string) []string {
	names, _ := labelled(ctx, "label="+label)
	return names
}

// syncPoolerAndUsers syncs the pooler and, if linked services' variables changed,
// redeploys them.
func (s *server) syncPoolerAndUsers(ctx context.Context, svc Service) error {
	changed, err := s.syncPooler(ctx, svc)
	if err != nil || !changed {
		return err
	}
	users, err := s.linkedBy(ctx, svc.ID)
	if err != nil {
		return err
	}
	for _, u := range users {
		u.env = svc.env
		if _, err := s.release(ctx, u, "connection pooling of "+svc.Name+" changed"); err != nil {
			return err
		}
	}
	return nil
}
