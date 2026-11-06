// Cloning an environment: copying its variables, services, volumes and links into a
// new one, with fresh engine-backed services. Copying their data too is in branch.go.

package main

import (
	"context"

	"tarmac/api/engines"
)

// cloneEnvironment copies src's variables, services (with their variables and empty
// volumes of the same paths and sizes) and links into dst, then starts provisioning
// dst's engine-backed services. With data, each database starts with a copy of its
// source's data (branch.go). Services of engines that no longer exist are skipped.
func (s *server) cloneEnvironment(ctx context.Context, src, dst Environment, data bool) error {
	vars, err := s.variables(ctx, scopeEnvironment, src.ID)
	if err != nil {
		return err
	}
	if err := s.updateVariables(ctx, scopeEnvironment, dst.ID, vars, nil); err != nil {
		return err
	}
	svcs, err := s.listServices(ctx, src)
	if err != nil {
		return err
	}
	clones := map[string]Service{} // source service ID → its clone
	for _, svc := range svcs {
		c, ok, err := s.cloneService(ctx, dst, svc)
		if err != nil {
			return err
		}
		if ok {
			clones[svc.ID] = c
		}
	}
	if err := s.cloneLinks(ctx, svcs, clones); err != nil {
		return err
	}
	for srcID, c := range clones {
		if !c.engineBacked() {
			continue
		}
		if data {
			if _, err := s.db.Exec(ctx, `UPDATE services SET branch_from = $2 WHERE id = $1`, c.ID, srcID); err != nil {
				return err
			}
		}
		go s.provisionEngine(c.ID)
	}
	return nil
}

// cloneService creates a copy of svc in dst, with svc's settings and variables and
// new, empty volumes like its own. An engine-backed copy gets new credentials and
// starts out provisioning. ok is false, with nothing created, if svc's engine no
// longer exists.
func (s *server) cloneService(ctx context.Context, dst Environment, svc Service) (c Service, ok bool, err error) {
	c = Service{Name: svc.Name, Type: svc.Type, Engine: svc.Engine, Version: svc.Version,
		StartCommand: svc.StartCommand, PreDeploy: svc.PreDeploy, Schedule: svc.Schedule, HealthcheckPath: svc.HealthcheckPath,
		Replicas: svc.Replicas, BackupSchedule: svc.BackupSchedule, BackupRetention: svc.BackupRetention,
		SettingOverrides: svc.SettingOverrides, ReadReplicas: svc.ReadReplicas}
	if svc.engineBacked() {
		e, ok := engines.Get(svc.Engine)
		if !ok {
			return c, false, nil
		}
		c.Status, c.Credentials = svcProvisioning, e.NewCredentials(svc.Name)
	}
	if c, err = s.createService(ctx, dst, c); err != nil {
		return c, false, err
	}
	vars, err := s.variables(ctx, scopeService, svc.ID)
	if err != nil {
		return c, true, err
	}
	if err := s.updateVariables(ctx, scopeService, c.ID, vars, nil); err != nil {
		return c, true, err
	}
	vols, err := s.listVolumes(ctx, svc.ID)
	if err != nil {
		return c, true, err
	}
	for _, v := range vols { // same paths, names and sizes; new empty volumes
		if err := s.insertVolume(ctx, c.ID, v.Path, v.Name, v.SizeMB); err != nil {
			return c, true, err
		}
	}
	return c, true, nil
}

// cloneLinks recreates the links between svcs among their clones (source service ID →
// clone). Links to services that weren't cloned are dropped.
func (s *server) cloneLinks(ctx context.Context, svcs []Service, clones map[string]Service) error {
	for _, svc := range svcs {
		links, err := s.links(ctx, svc)
		if err != nil {
			return err
		}
		for _, l := range links {
			if t, ok := clones[l.target.ID]; ok {
				if err := s.insertLink(ctx, clones[svc.ID].ID, t.ID, l.Prefix); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
