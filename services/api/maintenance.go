package main

// Maintenance: bring containers made by an older version of the platform in line with
// how it makes them now. Today that's published ports: they used to be bound on every
// interface of the host, where other containers could reach them through the Docker
// gateway; now they're bound to loopback. On start, any app or database container still
// on every interface is replaced: a database is recreated on its data (a few seconds'
// outage), an app is redeployed with its live image and config.

import (
	"context"
	"log/slog"
	"strings"
)

// triggerMaintenance redeploys what's live without a change, e.g. to rebind its ports.
const triggerMaintenance = "maintenance"

func (s *server) rebindPorts() {
	ctx := context.Background()
	var out string // this only ever applied to the local host, the one that had them
	if ps, err := dockerOutput(withNode(ctx, fleet.node(localNode)), "ps", "--filter", "label=tarmac.service",
		"--format", `{{.Label "tarmac.service"}}	{{.Label "tarmac.engine"}}	{{.Label "tarmac.replica-of"}}	{{.Ports}}`); err == nil {
		out = ps
	}
	if out == "" {
		return
	}
	engines, apps := map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := fields(line, 4)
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
		if err := s.setServiceState(ctx, id, svcProvisioning, ""); err == nil {
			err = s.restartEngine(ctx, id)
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
		d, err := s.startDeployment(ctx, svc, triggerMaintenance, "", deployPlan{Reason: "maintenance: rebinding its port to loopback"})
		if err != nil {
			slog.Error("rebinding an app's port", "service", svc.Name, "err", err)
			continue
		}
		s.auditSystem(svc.env.project.WorkspaceID, "maintenance.rebind", svc.env.project.Name+"/"+svc.env.Name+"/"+svc.Name, map[string]any{"deployment": d.ID})
	}
}
