// Engine settings and read replicas, for engines that implement engines.Configurable and
// engines.Replicable: checking a change, applying it, and starting or removing replicas.
// Like everything engine-related, nothing here is engine-specific.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"tarmac/api/engines"
)

// Limits on read replicas.
const (
	maxReadReplicas     = 5
	replicaReadyTimeout = 5 * time.Minute // a replica starts by copying the whole primary
)

// checkEngineSettings validates what an engine-backed service accepts: backups, engine
// settings and read replicas.
func checkEngineSettings(svc Service, set serviceSettings) error {
	if set.StartCommand != nil || set.PreDeploy != nil || set.Schedule != nil || set.HealthcheckPath != nil || set.Replicas != nil {
		return badRequestf("%s is a %s; it has engine settings (tarmac db set) instead", svc.Name, svc.Type)
	}
	e, ok := engines.Get(svc.Engine)
	if !ok {
		return fmt.Errorf("unknown engine %q", svc.Engine)
	}
	if err := checkBackupSettings(svc, set); err != nil {
		return err
	}
	if err := checkSettingValues(svc, e, set.Settings); err != nil {
		return err
	}
	if err := checkReplicaSettings(svc, e, set); err != nil {
		return err
	}
	if (len(set.Settings) > 0 || set.ReadReplicas != nil) && svc.Status != svcReady {
		return conflictf("%s is %s; change settings once it's ready", svc.Name, svc.Status)
	}
	return nil
}

// checkBackupSettings validates a change to the backup schedule or retention: only for
// engines with backups, a valid cron schedule, 1 to 100 kept.
func checkBackupSettings(svc Service, set serviceSettings) error {
	if set.BackupSchedule == nil && set.BackupRetention == nil {
		return nil
	}
	if _, err := backuper(svc); err != nil {
		return err
	}
	if set.BackupSchedule != nil && *set.BackupSchedule != "" {
		if err := checkSchedule(*set.BackupSchedule); err != nil {
			return err
		}
	}
	if n := set.BackupRetention; n != nil && (*n < 1 || *n > 100) {
		return badRequestf("backup retention: 1 to 100 scheduled backups")
	}
	return nil
}

// checkSettingValues validates engine settings: each must be one the engine has, and
// its value one of the setting's choices or a match for its pattern.
func checkSettingValues(svc Service, e engines.Engine, settings map[string]string) error {
	if len(settings) == 0 {
		return nil
	}
	conf, ok := e.(engines.Configurable)
	if !ok {
		return badRequestf("%s (%s) has no settings", svc.Name, svc.Engine)
	}
	defs := map[string]engines.Setting{}
	for _, d := range conf.Settings() {
		defs[d.Key] = d
	}
	for k, v := range settings {
		d, known := defs[k]
		switch {
		case !known:
			return badRequestf("%s settings: %s", svc.Engine, strings.Join(slices.Sorted(maps.Keys(defs)), ", "))
		case len(d.Choices) > 0 && !slices.Contains(d.Choices, v):
			return badRequestf("%s: one of %s", k, strings.Join(d.Choices, ", "))
		case d.Pattern != "" && !regexp.MustCompile(d.Pattern).MatchString(v):
			return badRequestf("%s: %q isn't valid (%s)", k, v, d.Description)
		}
	}
	return nil
}

// checkReplicaSettings validates the read replica count (for engines with replicas, up
// to maxReadReplicas) and automatic failover (Postgres only, and only with a replica to
// promote), as they'd be after the change.
func checkReplicaSettings(svc Service, e engines.Engine, set serviceSettings) error {
	if n := set.ReadReplicas; n != nil {
		if _, ok := e.(engines.Replicable); !ok {
			return badRequestf("%s (%s) doesn't support read replicas", svc.Name, svc.Engine)
		}
		if *n < 0 || *n > maxReadReplicas {
			return badRequestf("read replicas: 0 to %d", maxReadReplicas)
		}
	}
	failover, replicas := svc.Failover, svc.ReadReplicas
	if set.Failover != nil {
		failover = *set.Failover
	}
	if set.ReadReplicas != nil {
		replicas = *set.ReadReplicas
	}
	if failover && svc.Engine != "postgres" {
		return badRequestf("automatic failover is for Postgres databases")
	}
	if failover && replicas == 0 {
		return badRequestf("automatic failover promotes a read replica: keep at least one, or turn failover off")
	}
	return nil
}

// applyEngineSettings puts a service's settings into effect: live, if the engine can
// apply them to a running server, otherwise by recreating its container on the same data.
func (s *server) applyEngineSettings(ctx context.Context, svc Service) (err error) {
	e, _ := engines.Get(svc.Engine)
	conf, ok := e.(engines.Configurable)
	if !ok {
		return nil
	}
	ctx, done := s.beginOp(ctx, svc.ID, opSettings, "")
	defer func() { done(err) }()
	if cmds := conf.ApplyCommands(svc.Credentials, engines.Effective(e, svc.SettingOverrides)); cmds != nil {
		opStep(ctx, "applying the settings to the running database")
		if err := runInContainer(ctx, svc.Container, cmds); err != nil {
			return err
		}
		if r, ok := e.(engines.Restarter); ok {
			if out, err := runner.ExecOutput(ctx, svc.Container, r.PendingRestart(svc.Credentials)); err == nil && out == "t" {
				return s.restartForSettings(ctx, svc, e)
			}
		}
		opNote(ctx, "applied without a restart")
		return nil
	}
	opStep(ctx, "restarting it on the same data, to apply them")
	slog.Info("recreating to apply settings", "service", svc.Name)
	if err := s.setServiceState(ctx, svc.ID, svcProvisioning, ""); err != nil {
		return err
	}
	runner.Remove(ctx, engineContainer(svc))
	if err := s.startEngine(ctx, svc); err != nil {
		err = errors.New(publicError(err)) // one reference for the service, the log and the record
		s.setServiceState(ctx, svc.ID, svcFailed, err.Error())
		return err
	}
	return s.setServiceState(ctx, svc.ID, svcReady, "")
}

// restartForSettings restarts an engine's container in place, on the same data, for
// settings it only reads at startup.
func (s *server) restartForSettings(ctx context.Context, svc Service, e engines.Engine) error {
	slog.Info("restarting to apply settings", "service", svc.Name)
	opStep(ctx, "restarting, for settings it reads at startup")
	if err := s.setServiceState(ctx, svc.ID, svcProvisioning, "restarting to apply settings"); err != nil {
		return err
	}
	err := infra(runner.Restart(ctx, svc.Container))
	if err == nil {
		err = waitFor(ctx, svc.Container, e.ReadyCheck(svc.Credentials), engineReadyTimeout)
	}
	if err != nil {
		err = errors.New(publicError(err)) // one reference for the service, the log and the record
		s.setServiceState(ctx, svc.ID, svcFailed, "couldn't restart to apply the settings: "+err.Error())
		return err
	}
	return s.setServiceState(ctx, svc.ID, svcReady, "")
}

// runInContainer runs commands inside a container in order, stopping at the first failure.
func runInContainer(ctx context.Context, container string, cmds [][]string) error {
	for _, cmd := range cmds {
		var out bytes.Buffer
		if err := runner.Exec(ctx, container, cmd, &out); err != nil {
			// The command and its output are tarmac's own: the server log has them, the user a reference.
			return infra(fmt.Errorf("%s: %w: %s", strings.Join(engines.Redact(cmd), " "), err, strings.TrimSpace(out.String())))
		}
	}
	return nil
}

// replicaContainer names svc's read replica i's container.
func replicaContainer(svc Service, i int) string { return fmt.Sprintf("tarmac-%s-r%d", svc.ID, i) }

// replicaHost is the private DNS name of svc's read replicas, shared by all of them.
func replicaHost(svc Service) string { return svc.Name + "-replica" }

// newReplicaVolume names a fresh volume for a new replica i: never one that exists, like
// the primary's after a failover or the previous data it left, so a new replica always
// copies the primary anew rather than starting from stale data.
func newReplicaVolume(ctx context.Context, svc Service, i int) string {
	for v := replicaContainer(svc, i) + "-data"; ; v += "-b" {
		if v != svc.DataVolume && !volumeExists(ctx, v) {
			return v
		}
	}
}

// replicaVolumeOf is the data volume a replica container uses.
func replicaVolumeOf(ctx context.Context, container string) string {
	vols, _ := runner.InstanceVolumes(ctx, container)
	return strings.Join(vols, " ")
}

// volumeExists reports whether a volume called name is on any node that's up.
func volumeExists(ctx context.Context, name string) bool {
	for _, n := range fleet.all() {
		if n.up.Load() && runner.VolumeExists(withNode(ctx, n), name) {
			return true
		}
	}
	return false
}

// runningReplicas counts a service's read replica containers.
func runningReplicas(ctx context.Context, svc Service) int {
	names, _ := labelled(ctx, "label=tarmac.replica-of="+svc.ID)
	return len(names)
}

// setReadReplicas starts or removes read replicas until svc.ReadReplicas are running,
// then redeploys the services that use it, whose read variables appear or disappear.
func (s *server) setReadReplicas(ctx context.Context, svc Service) error {
	e, _ := engines.Get(svc.Engine)
	rep, ok := e.(engines.Replicable)
	if !ok {
		return nil
	}
	have := runningReplicas(ctx, svc)
	if svc.ReadReplicas > 0 && have == 0 {
		if err := runInContainer(ctx, svc.Container, rep.ReplicationSetup(svc.Credentials)); err != nil {
			return fmt.Errorf("enabling replication: %w", err)
		}
	}
	for i := have; i < svc.ReadReplicas; i++ {
		if err := s.startReplica(ctx, svc, rep, i); err != nil {
			return fmt.Errorf("replica %d: %w", i+1, err)
		}
	}
	for i := svc.ReadReplicas; i < have; i++ {
		removeReplica(ctx, svc, i)
	}
	if (have == 0) != (svc.ReadReplicas == 0) {
		return s.releaseUsersOfEngine(ctx, svc, "read replicas of "+svc.Name+" changed")
	}
	return nil
}

// removeReplica deletes svc's read replica i and its data volume.
func removeReplica(ctx context.Context, svc Service, i int) {
	volume := replicaVolumeOf(ctx, replicaContainer(svc, i))
	runner.Remove(ctx, replicaContainer(svc, i))
	if volume != "" {
		runner.RemoveVolumes(ctx, volume)
	}
}

// startReplica runs replica i on the environment's network as <name>-replica; with
// several, private DNS spreads reads across them.
func (s *server) startReplica(ctx context.Context, svc Service, rep engines.Replicable, i int) error {
	spec := rep.ReplicaContainer(svc.Version, svc.Credentials, svc.Name)
	envFile, cleanup, err := writeEnvFile(spec.Env)
	if err != nil {
		return err
	}
	defer cleanup()
	name, volume := replicaContainer(svc, i), newReplicaVolume(ctx, svc, i)
	// A replica stays where its volume is; a new one goes where there's most room.
	n, ok := fleet.find(volume)
	if !ok {
		nodes, err := fleet.placeOn(svc.env.Cluster, 1)
		if err != nil {
			return infra(err)
		}
		n = nodes[0]
	}
	ctx = withNode(ctx, n)
	labels := []string{"tarmac.service=" + svc.ID, "tarmac.replica-of=" + svc.ID, "tarmac.replica=" + strconv.Itoa(i)}
	if err := runner.CreateVolume(ctx, volume, labels...); err != nil {
		return infra(err)
	}
	cpu, mem := svc.limits()
	inst := InstanceSpec{Name: name, Image: spec.Image, Entrypoint: spec.Entrypoint, Command: spec.Args, EnvFile: envFile,
		Network: envNetwork(svc.env), Aliases: []string{replicaHost(svc)}, Labels: labels,
		Mounts: []Mount{{Volume: volume, Path: spec.DataDir}}, CPU: cpu, MemoryMB: mem}
	var out bytes.Buffer
	if err := runner.Start(ctx, inst, &out); err != nil {
		return infra(fmt.Errorf("%w: %s", err, strings.TrimSpace(out.String())))
	}
	deadline, cancel := context.WithTimeout(ctx, replicaReadyTimeout)
	defer cancel()
	for {
		if runner.Exec(deadline, name, rep.ReplicaReadyCheck(svc.Credentials), io.Discard) == nil {
			slog.Info("read replica streaming", "service", svc.Name, "replica", i+1)
			return nil
		}
		if dead, _, err := crashed(deadline, name); err != nil || dead {
			var logs bytes.Buffer
			runner.Logs(ctx, name, 20, false, &logs)
			return errors.Join(err, fmt.Errorf("replica exited: %s", strings.TrimSpace(logs.String())))
		}
		select {
		case <-deadline.Done():
			return fmt.Errorf("not streaming after %s", replicaReadyTimeout)
		case <-time.After(2 * time.Second):
		}
	}
}

// removeReplicas deletes all of a service's replicas and their data.
func removeReplicas(ctx context.Context, svc Service) {
	removeLabelled(ctx, "tarmac.replica-of="+svc.ID)
}
