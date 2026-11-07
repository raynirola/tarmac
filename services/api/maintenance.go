// Maintenance: bring containers made by an older version of the platform in line with
// how it makes them now. Today that's published ports: they used to be bound on every
// interface of the host, where other containers could reach them through the Docker
// gateway; now they're bound to loopback. On start, any app or database container still
// on every interface is replaced: a database is recreated on its data (a few seconds'
// outage), an app is redeployed with its live image and config.

package main

import (
	"context"
	"log/slog"
	"strings"
)

// triggerMaintenance redeploys what's live without a change, e.g. to rebind its ports.
const triggerMaintenance = "maintenance"

// rebindPorts replaces the local host's app and database containers whose ports are
// still published on every interface: databases are restarted on their data, apps
// redeployed with their live config. It runs once, at start-up.
func (s *server) rebindPorts() {
	ctx := context.Background()
	// This only ever applied to the local host, the one that had them.
	list, err := runner.List(withNode(ctx, fleet.node(localNode)), "tarmac.service", false)
	if err != nil || len(list) == 0 {
		return
	}
	engines, apps := map[string]bool{}, map[string]bool{}
	for _, in := range list {
		f := []string{in.Labels["tarmac.service"], in.Labels["tarmac.engine"], in.Labels["tarmac.replica-of"], in.Ports}
		if !strings.Contains(f[3], "0.0.0.0:") || f[2] != "" {
			continue // already loopback-only, or a read replica (no published port of its own)
		}
		if f[1] != "" {
			engines[f[0]] = true
		} else {
			apps[f[0]] = true
		}
	}
	if len(engines)+len(apps) == 0 {
		return
	}
	slog.Info("rebinding published ports to loopback", "databases", len(engines), "apps", len(apps))
	for id := range engines {
		svc, err := s.serviceByID(ctx, id)
		if err != nil || svc.Status != svcReady {
			continue
		}
		claimed, err := s.claimProvisioning(ctx, id, svcReady)
		if err == nil && !claimed {
			continue // an operation started on it meanwhile recreates it anyway
		}
		if err == nil {
			err = s.restartEngine(ctx, id, "maintenance: a platform update")
		}
		if err != nil {
			slog.Error("rebinding a database's port", "service", svc.Name, "err", err)
			continue
		}
		s.auditSystem(svc.env.project.WorkspaceID, "maintenance.rebind", svc.env.project.Name+"/"+svc.env.Name+"/"+svc.Name, nil)
	}
	for id := range apps {
		svc, err := s.serviceByID(ctx, id)
		if err != nil {
			continue
		}
		if _, err := s.liveDeployment(ctx, svc.ID); err != nil {
			continue
		}
		d, err := s.startDeployment(ctx, svc, triggerMaintenance, "", deployPlan{Live: true, Reason: "maintenance: a platform update"})
		if err != nil {
			slog.Error("rebinding an app's port", "service", svc.Name, "err", err)
			continue
		}
		s.auditSystem(svc.env.project.WorkspaceID, "maintenance.rebind", svc.env.project.Name+"/"+svc.env.Name+"/"+svc.Name, map[string]any{"deployment": d.ID})
	}
}

// recreateArgvPasswords recreates Redis and Valkey servers started before their
// password moved out of the server's arguments (--requirepass on the command line, where
// any process on the node can read it): the current spec has the server read it from a
// file. Each restarts for a few seconds, keeping its data.
func (s *server) recreateArgvPasswords() {
	ctx := context.Background()
	seen := map[string]bool{}
	for _, n := range fleet.all() {
		if !n.up.Load() {
			continue
		}
		list, err := runner.List(withNode(ctx, n), "tarmac.engine", false)
		if err != nil {
			continue
		}
		for _, in := range list {
			id := in.Labels["tarmac.service"]
			engine := in.Labels["tarmac.engine"]
			if (engine != "redis" && engine != "valkey") || !strings.Contains(in.Command, "--requirepass") || seen[id] {
				continue
			}
			seen[id] = true
			svc, err := s.serviceByID(ctx, id)
			if err != nil || svc.Status != svcReady || in.Name != engineContainer(svc) {
				continue
			}
			slog.Info("recreating a server whose password was in its arguments", "service", svc.Name, "node", n.ID)
			claimed, err := s.claimProvisioning(ctx, id, svcReady)
			if err == nil && !claimed {
				continue // an operation started on it meanwhile recreates it anyway
			}
			if err == nil {
				err = s.restartEngine(ctx, id, "maintenance: a security update")
			}
			if err != nil {
				slog.Error("recreating a server whose password was in its arguments", "service", svc.Name, "err", err)
				continue
			}
			s.auditSystem(svc.env.project.WorkspaceID, "maintenance.secure", svc.env.project.Name+"/"+svc.env.Name+"/"+svc.Name, nil)
		}
	}
}
