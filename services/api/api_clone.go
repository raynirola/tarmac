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
// Secret variables of a protected src are copied only for an admin (mayCopyFrom); data
// always takes one (cloneSource).
func (s *server) cloneEnvironment(ctx context.Context, src, dst Environment, data bool) error {
	secrets, err := s.mayCopyFrom(ctx, src)
	if err != nil {
		return err
	}
	return s.cloneEnvironmentWith(ctx, src, dst, cloneOptions{data: data, secrets: secrets})
}

// cloneOptions says what cloning an environment copies besides its settings.
type cloneOptions struct {
	data    bool // each database starts with a copy of its source's data
	secrets bool // variables marked secret are copied; otherwise they're left out
}

// cloneEnvironmentWith is cloneEnvironment with the choice of leaving secret variables
// out, as pull request previews of protected environments do.
func (s *server) cloneEnvironmentWith(ctx context.Context, src, dst Environment, opts cloneOptions) error {
	data := opts.data
	if err := s.copyVariables(ctx, scopeEnvironment, src.ID, dst.ID, opts.secrets); err != nil {
		return err
	}
	svcs, err := s.listServices(ctx, src)
	if err != nil {
		return err
	}
	clones := map[string]Service{} // source service ID → its clone
	for _, svc := range svcs {
		c, ok, err := s.cloneService(ctx, dst, svc, opts.secrets)
		if err != nil {
			return err
		}
		if ok {
			clones[svc.ID] = c
		}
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
		reason := "copied from " + src.Name
		if data {
			reason += ", with its data"
		}
		go s.provisionEngine(c.ID, opCreate, reason)
	}
	return nil
}

// copyVariables copies the variables of one environment or service (scope) to another,
// keeping which are secret, or leaving the secret ones out unless secrets is set.
func (s *server) copyVariables(ctx context.Context, scope, srcID, dstID string, secrets bool) error {
	vars, err := s.variables(ctx, scope, srcID)
	if err != nil {
		return err
	}
	secret, err := s.secretVariables(ctx, scope, srcID)
	if err != nil {
		return err
	}
	if !secrets {
		vars = withoutSecrets(vars, secret)
	}
	return s.updateVariablesSecret(ctx, scope, dstID, vars, secret, nil)
}

// withoutSecrets is vars less the ones marked secret.
func withoutSecrets(vars map[string]string, secret map[string]bool) map[string]string {
	out := make(map[string]string, len(vars))
	for k, v := range vars {
		if !secret[k] {
			out[k] = v
		}
	}
	return out
}

// cloneService creates a copy of svc in dst, with svc's settings and variables (less
// the secret ones, unless secrets is set) and new, empty volumes like its own. An
// engine-backed copy gets new credentials and starts out provisioning. ok is false,
// with nothing created, if svc's engine no longer exists.
func (s *server) cloneService(ctx context.Context, dst Environment, svc Service, secrets bool) (c Service, ok bool, err error) {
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
	if err := s.copyVariables(ctx, scopeService, svc.ID, c.ID, secrets); err != nil {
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
