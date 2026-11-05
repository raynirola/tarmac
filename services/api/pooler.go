package main

// Connection pooling: `tarmac db set db pooling=on` runs PgBouncer next to a Postgres
// database, at <name>-pooler on the environment's network, and gives linked services
// DATABASE_POOL_URL (DATABASE_URL stays direct, for migrations and session features).
// The pooler follows the database: started when it's ready or its settings change,
// recreated on a failover or restart (it finds the primary by name), removed with it.

import (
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
	had := len(labelledNames(ctx, "tarmac.pooler-of="+svc.ID)) > 0
	removeLabelled(ctx, "tarmac.pooler-of="+svc.ID)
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
	args := []string{"run", "-d", "--name", name, "--restart", "unless-stopped", "--network", envNetwork(svc.env),
		"--network-alias", poolerHost(svc), "--env-file", envFile, "--memory", "128m",
		"--label", "tarmac.service=" + svc.ID, "--label", "tarmac.pooler-of=" + svc.ID, spec.Image}
	if out, err := dockerOutput(nctx, args...); err != nil {
		return false, fmt.Errorf("starting the pooler: %w: %s", err, lastLine(out))
	}
	// It's up once it accepts connections and reaches the database through itself.
	deadline := time.Now().Add(30 * time.Second)
	for {
		check := []string{"exec", "-e", "PGPASSWORD", svc.Container, "psql", "-h", poolerHost(svc), "-U", svc.Credentials["user"], "-d", svc.Credentials["database"], "-XAtc", "select 1"}
		cmd := dockerCmd(withNode(ctx, fleet.nodeOf(svc.Container)), check...)
		cmd.Env = append(cmd.Environ(), "PGPASSWORD="+svc.Credentials["password"]) // passed through -e, not on the command line
		out, err := cmd.CombinedOutput()
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			break
		}
		if time.Now().After(deadline) {
			logs, _ := dockerOutput(nctx, "logs", "--tail", "10", name)
			return false, fmt.Errorf("the pooler isn't answering: %s %s", strings.TrimSpace(string(out)), logs)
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
