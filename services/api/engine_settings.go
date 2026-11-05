package main

// Engine settings and read replicas, for engines that implement engines.Configurable and
// engines.Replicable. Like everything engine-related, nothing here is engine-specific.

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
	if set.BackupSchedule != nil || set.BackupRetention != nil {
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
	}
	if len(set.Settings) > 0 {
		conf, ok := e.(engines.Configurable)
		if !ok {
			return badRequestf("%s (%s) has no settings", svc.Name, svc.Engine)
		}
		defs := map[string]engines.Setting{}
		for _, d := range conf.Settings() {
			defs[d.Key] = d
		}
		for k, v := range set.Settings {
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
	}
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
	if (len(set.Settings) > 0 || set.ReadReplicas != nil) && svc.Status != svcReady {
		return conflictf("%s is %s; change settings once it's ready", svc.Name, svc.Status)
	}
	return nil
}

// applyEngineSettings puts a service's settings into effect: live, if the engine can
// apply them to a running server, otherwise by recreating its container on the same data.
func (s *server) applyEngineSettings(ctx context.Context, svc Service) error {
	e, _ := engines.Get(svc.Engine)
	conf, ok := e.(engines.Configurable)
	if !ok {
		return nil
	}
	if cmds := conf.ApplyCommands(svc.Credentials, engines.Effective(e, svc.SettingOverrides)); cmds != nil {
		if err := runInContainer(ctx, svc.Container, cmds); err != nil {
			return err
		}
		if r, ok := e.(engines.Restarter); ok {
			if out, err := dockerOutput(ctx, append([]string{"exec", svc.Container}, r.PendingRestart(svc.Credentials)...)...); err == nil && out == "t" {
				return s.restartForSettings(ctx, svc, e)
			}
		}
		return nil
	}
	slog.Info("recreating to apply settings", "service", svc.Name)
	if err := s.setServiceState(ctx, svc.ID, svcProvisioning, ""); err != nil {
		return err
	}
	docker(ctx, io.Discard, "rm", "-f", engineContainer(svc))
	if err := s.startEngine(ctx, svc); err != nil {
		s.setServiceState(ctx, svc.ID, svcFailed, err.Error())
		return err
	}
	return s.setServiceState(ctx, svc.ID, svcReady, "")
}

// restartForSettings restarts an engine's container in place, on the same data, for
// settings it only reads at startup.
func (s *server) restartForSettings(ctx context.Context, svc Service, e engines.Engine) error {
	slog.Info("restarting to apply settings", "service", svc.Name)
	if err := s.setServiceState(ctx, svc.ID, svcProvisioning, "restarting to apply settings"); err != nil {
		return err
	}
	err := docker(ctx, io.Discard, "restart", svc.Container)
	if err == nil {
		err = waitFor(ctx, svc.Container, e.ReadyCheck(svc.Credentials), engineReadyTimeout)
	}
	if err != nil {
		s.setServiceState(ctx, svc.ID, svcFailed, "restarting to apply settings: "+err.Error())
		return err
	}
	return s.setServiceState(ctx, svc.ID, svcReady, "")
}

// runInContainer runs commands inside a container in order, stopping at the first failure.
func runInContainer(ctx context.Context, container string, cmds [][]string) error {
	for _, cmd := range cmds {
		var out bytes.Buffer
		if err := docker(ctx, &out, append([]string{"exec", container}, cmd...)...); err != nil {
			return fmt.Errorf("%s: %w: %s", strings.Join(engines.Redact(cmd), " "), err, strings.TrimSpace(out.String()))
		}
	}
	return nil
}

func replicaContainer(svc Service, i int) string { return fmt.Sprintf("tarmac-%s-r%d", svc.ID, i) }
func replicaHost(svc Service) string             { return svc.Name + "-replica" }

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
	out, _ := dockerOutput(ctx, "inspect", "-f", "{{range .Mounts}}{{if .Name}}{{.Name}} {{end}}{{end}}", container)
	return strings.TrimSpace(out)
}

func volumeExists(ctx context.Context, name string) bool {
	for _, n := range fleet.all() {
		if n.up.Load() && docker(withNode(ctx, n), io.Discard, "volume", "inspect", name) == nil {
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
// then redeploys linked services, whose read variables appear or disappear.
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
		volume := replicaVolumeOf(ctx, replicaContainer(svc, i))
		docker(ctx, io.Discard, "rm", "-f", replicaContainer(svc, i))
		if volume != "" {
			docker(ctx, io.Discard, "volume", "rm", volume)
		}
	}
	if (have == 0) != (svc.ReadReplicas == 0) {
		users, err := s.linkedBy(ctx, svc.ID)
		if err != nil {
			return err
		}
		for _, u := range users {
			u.env = svc.env
			if _, err := s.release(ctx, u, "read replicas of "+svc.Name+" changed"); err != nil {
				return err
			}
		}
	}
	return nil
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
			return err
		}
		n = nodes[0]
	}
	ctx = withNode(ctx, n)
	labels := []string{"--label", "tarmac.service=" + svc.ID, "--label", "tarmac.replica-of=" + svc.ID, "--label", "tarmac.replica=" + strconv.Itoa(i)}
	if _, err := dockerOutput(ctx, append(append([]string{"volume", "create"}, labels...), volume)...); err != nil {
		return err
	}
	args := append([]string{"run", "-d", "--name", name, "--restart", "unless-stopped",
		"--network", envNetwork(svc.env), "--network-alias", replicaHost(svc), "--env-file", envFile,
		"-v", volume + ":" + spec.DataDir}, append(labels, limitArgs(svc)...)...)
	if spec.Entrypoint != "" {
		args = append(args, "--entrypoint", spec.Entrypoint)
	}
	var out bytes.Buffer
	if err := docker(ctx, &out, append(append(args, spec.Image), spec.Args...)...); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out.String()))
	}
	deadline, cancel := context.WithTimeout(ctx, replicaReadyTimeout)
	defer cancel()
	for {
		if docker(deadline, io.Discard, append([]string{"exec", name}, rep.ReplicaReadyCheck(svc.Credentials)...)...) == nil {
			slog.Info("read replica streaming", "service", svc.Name, "replica", i+1)
			return nil
		}
		if dead, _, err := crashed(deadline, name); err != nil || dead {
			logs, _ := dockerOutput(ctx, "logs", "--tail", "20", name)
			return errors.Join(err, fmt.Errorf("replica exited: %s", logs))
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
