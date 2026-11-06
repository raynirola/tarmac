// Starting a deployment's containers: the instance spec for a service's code, host
// ports for apps, and the health checks a new replica must pass (an app answers HTTP,
// a worker stays up) before it takes traffic. The stages around this are in
// deploy_stages.go.

package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"time"
)

// Host ports for apps, and how long and how patiently a new replica is checked.
const (
	hostPortMin   = 20000
	hostPortMax   = 29999
	healthTimeout = 90 * time.Second
	inspectMisses = 5               // container inspections in a row that may fail to reach its node
	workerSettle  = 5 * time.Second // a worker that stays up this long counts as healthy
)

// startReplicas starts a deployment's containers on their nodes and waits until each is
// healthy: an app answers HTTP, a worker stays up.
// An app replacing a live deployment of several replicas rolls: as each new replica turns
// healthy it takes one old replica's place in the route, so traffic moves over gradually.
func (s *server) startReplicas(ctx context.Context, d Deployment, ro *deployRollout, log deployLog) (instances []Instance, err error) {
	svc, previous := ro.svc, ro.previous
	replicas := len(ro.placement)
	rolling := svc.Type == typeApp && previous.ID != "" && len(previous.Instances) > 1 && replicas > 1 && !svc.Sleeping
	rolled := false
	defer func() {
		if err != nil && rolled { // back to the previous deployment alone
			s.putRoutes(context.WithoutCancel(ctx), svc, previous)
		}
	}()
	if instances, err = s.startReplicaContainers(ctx, d, ro, log); err != nil {
		return nil, err
	}
	for i, in := range instances {
		if err = waitReplicaHealthy(ctx, svc, in, log); err != nil {
			return nil, err
		}
		if rolling && i < replicas-1 {
			mixed := previous
			mixed.Instances = append(slices.Clone(instances[:i+1]), previous.Instances[min(i+1, len(previous.Instances)):]...)
			if err := s.putRoutes(context.WithoutCancel(ctx), svc, mixed); err == nil {
				rolled = true
				log.step("rolling: %d of %d new replicas serving", i+1, replicas)
			}
		}
	}
	return instances, nil
}

// startReplicaContainers starts a container per replica, each on its node, recording the
// deployment's instances as it goes. It doesn't wait for them to be healthy.
func (s *server) startReplicaContainers(ctx context.Context, d Deployment, ro *deployRollout, log deployLog) ([]Instance, error) {
	svc, replicas := ro.svc, len(ro.placement)
	var instances []Instance
	for i := range replicas {
		name := ro.container
		if i > 0 {
			name = fmt.Sprintf("%s-%d", ro.container, i)
		}
		n := ro.placement[i]
		where := ""
		if n.remote() || svc.env.Cluster != localNode {
			where = " on " + n.ID
		}
		log.step("starting %s %s (replica %d of %d)%s with %d variables", svc.Type, name, i+1, replicas, where, len(ro.cfg.Variables))
		port, err := s.start(withNode(ctx, n), d, svc, ro.image, name, ro.envFile, ro.vols, ro.cfg.StartCommand, log)
		if err != nil {
			return nil, err
		}
		instances = append(instances, Instance{Container: name, HostPort: port, Node: n.ID})
		if err := s.setInstances(ctx, d.ID, instances); err != nil {
			return nil, err
		}
	}
	return instances, nil
}

// waitReplicaHealthy waits until a new replica is healthy: an app answers HTTP (on its
// healthcheck path, if set), a worker stays up for workerSettle.
func waitReplicaHealthy(ctx context.Context, svc Service, in Instance, log deployLog) error {
	n := fleet.node(in.Node)
	if svc.Type == typeApp {
		check := "any HTTP response on /"
		if svc.HealthcheckPath != "" {
			check = "a 2xx or 3xx from " + svc.HealthcheckPath
		}
		log.step("waiting for %s to answer HTTP on port %d: %s", in.Container, svc.listenPort(), check)
		return waitHealthy(withNode(ctx, n), in.Container, hostPortAddr(n, in.HostPort), svc.HealthcheckPath)
	}
	log.step("checking %s stays up for %s", in.Container, workerSettle)
	return waitRunning(withNode(ctx, n), in.Container)
}

// codeSpec is the instance spec for running a service's code: on its environment's
// network under its name, with its variables, volumes, labels and limits. startCmd
// (via /bin/sh -c) replaces the image's command when set.
func codeSpec(svc Service, name, image, envFile string, vols []Volume, startCmd string, labels ...string) InstanceSpec {
	cpu, mem := svc.limits()
	spec := InstanceSpec{Name: name, Image: image, EnvFile: envFile, Network: envNetwork(svc.env), Aliases: []string{svc.Name},
		Labels: labelsOf(svc, labels...), CPU: cpu, MemoryMB: mem}
	for _, v := range vols {
		spec.Mounts = append(spec.Mounts, Mount{Volume: volumeName(v), Path: v.Path})
	}
	if startCmd != "" {
		spec.Entrypoint, spec.Command = "/bin/sh", []string{"-c", startCmd}
	}
	return spec
}

// start runs a deployment's container. Apps also get a free host port for the edge
// router, which it returns.
func (s *server) start(ctx context.Context, d Deployment, svc Service, image, container, envFile string, vols []Volume, startCmd string, log deployLog) (int, error) {
	spec := codeSpec(svc, container, image, envFile, vols, startCmd, "tarmac.deployment="+d.ID)
	if svc.Type != typeApp {
		if err := runner.Start(ctx, spec, log); err != nil {
			return 0, infra(fmt.Errorf("starting container: %w", err))
		}
		return 0, nil
	}

	used, err := s.usedAppPorts(ctx)
	if err != nil {
		return 0, err
	}
	for range 5 {
		port := hostPortMin + rand.IntN(hostPortMax-hostPortMin+1)
		if used[port] {
			continue
		}
		// Loopback here (the edge router reaches it, other containers can't); on a remote
		// node, its VM-network address, which the edge reaches through the SSH tunnel.
		spec.Publish = &Publish{HostIP: publishIP(nodeOrLocal(ctx)), HostPort: port, Port: svc.listenPort()}
		if err = runner.Start(ctx, spec, log); err == nil {
			return port, nil
		}
	}
	return 0, infra(fmt.Errorf("starting container: %w", err))
}

// crashed reports whether a container has exited or restarted, and its exit code if so.
// A container that's gone, or can't be inspected, is an infra error.
func crashed(ctx context.Context, container string) (bool, string, error) {
	st, err := runner.State(ctx, container)
	if goneContainer(err) {
		return false, "", infra(fmt.Errorf("%w: %s", errContainerGone, container))
	}
	if err != nil {
		return false, "", infra(fmt.Errorf("inspecting container: %w", err))
	}
	if st.Status == "exited" || st.Status == "dead" || st.Restarts != 0 {
		return true, strconv.Itoa(st.ExitCode), nil
	}
	return false, "", nil
}

// waitHealthy polls until the app answers: any HTTP response on /, or a 2xx/3xx from path
// if one is set. It fails if the app crashes or healthTimeout passes.
func waitHealthy(ctx context.Context, container, addr, path string) error {
	client := nodeHTTP // reaches remote nodes through the tunnel
	deadline := time.Now().Add(healthTimeout)
	last := "no response"
	misses := 0 // inspections in a row that didn't reach the node
	for time.Now().Before(deadline) {
		if dead, code, err := crashed(ctx, container); err != nil {
			if misses++; errors.Is(err, errContainerGone) || misses >= inspectMisses || ctx.Err() != nil {
				return err
			}
		} else if dead {
			return fmt.Errorf("app crashed (exit code %s) before answering HTTP", code)
		} else {
			misses = 0
		}
		url := fmt.Sprintf("http://%s%s", addr, path)
		if path == "" {
			url += "/"
		}
		if resp, err := client.Get(url); err == nil {
			resp.Body.Close()
			if path == "" || resp.StatusCode < 400 {
				return nil
			}
			last = resp.Status
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if path != "" {
		return fmt.Errorf("%s didn't return 2xx/3xx within %s (last: %s)", path, healthTimeout, last)
	}
	return fmt.Errorf("app didn't answer HTTP within %s; is it listening on $PORT?", healthTimeout)
}

// waitRunning checks a worker stays up for workerSettle.
func waitRunning(ctx context.Context, container string) error {
	deadline := time.Now().Add(workerSettle)
	misses := 0
	for {
		if dead, code, err := crashed(ctx, container); err != nil {
			if misses++; errors.Is(err, errContainerGone) || misses >= inspectMisses || ctx.Err() != nil {
				return err
			}
			deadline = deadline.Add(time.Second) // an unanswered check doesn't count towards settling
		} else if dead {
			return fmt.Errorf("worker exited (code %s); workers must keep running", code)
		} else {
			misses = 0
		}
		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
