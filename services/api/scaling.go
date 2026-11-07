// Scaling a live deployment in place, without a redeploy:
//
//   - resize adds replicas (started and health-checked before they get traffic) or removes
//     them (taken out of the route, then stopped gracefully). `tarmac scale` and the
//     autoscaler use it.
//   - drain removes containers gracefully: out of the route first, a moment for the edge
//     to notice, then SIGTERM with a grace period before they're removed. Deploys drain
//     the previous deployment this way instead of killing it.
//   - Autoscaling (runAutoscaler, scaling_auto.go) follows CPU, and requests for apps,
//     between a service's bounds: up at once, down one replica at a time after load has
//     stayed low a while.
//   - Scale-to-zero (runSleeper, wake; scaling_sleep.go): an idle app's containers are
//     stopped and its route marked sleeping; the edge asks for a wake-up on the next
//     request and holds it until the app answers.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// How replicas are taken out of service, and how long a resize waits for the service.
const (
	routeSettle       = 2 * time.Second // for the edge to pick up a route change before targets go away
	stopGrace         = 30              // seconds a container gets to finish after SIGTERM
	resizeLockTimeout = 2 * time.Minute // how long a resize waits for a deploy holding the service
)

// drain takes containers out of service gracefully: the caller has already moved the
// route off them.
func drain(ctx context.Context, names []string) {
	if len(names) == 0 {
		return
	}
	time.Sleep(routeSettle)
	byNode := map[*node][]string{}
	for _, name := range names {
		n := fleet.nodeOf(name)
		byNode[n] = append(byNode[n], name)
	}
	var wg sync.WaitGroup
	for n, group := range byNode {
		wg.Go(func() {
			nctx := withNode(ctx, n)
			runner.Stop(nctx, stopGrace*time.Second, group...)
			runner.Remove(nctx, group...)
		})
	}
	wg.Wait()
}

// drainDeployment drains a deployment's containers, if they can be listed.
func drainDeployment(ctx context.Context, deploymentID string) {
	if names, err := deploymentContainers(ctx, deploymentID); err == nil {
		drain(ctx, names)
	}
}

// --- resizing a live deployment

// resize sets a live app or worker to n replicas in place, and saves n as its replica
// count. With wait false it gives up at once if a deploy holds the service.
func (s *server) resize(ctx context.Context, svc Service, n int, reason string, wait bool) error {
	lockCtx, cancel := context.WithTimeout(ctx, resizeLockTimeout)
	if !wait {
		var c2 context.CancelFunc
		lockCtx, c2 = context.WithTimeout(ctx, 10*time.Millisecond)
		defer c2()
	}
	unlock, err := s.lockService(lockCtx, svc.ID)
	cancel()
	if err != nil {
		return conflictf("%s is deploying; try again when it's done", svc.Name)
	}
	defer unlock()
	if svc, err = s.serviceByID(ctx, svc.ID); err != nil { // fresh, under the lock
		return err
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET replicas = $2 WHERE id = $1`, svc.ID, n); err != nil {
		return err
	}
	d, err := s.liveDeployment(ctx, svc.ID)
	if errors.Is(err, errNotFound) {
		return nil // the next deploy starts n
	}
	if err != nil {
		return err
	}
	if svc.Sleeping || len(d.Instances) == n || svc.Type == typeCron {
		return nil // a sleeping app wakes with the new count from its next deploy... or below
	}
	from := len(d.Instances)
	if n > from {
		err = s.addReplicas(ctx, svc, d, n-from)
	} else {
		err = s.removeReplicas(ctx, svc, d, from-n)
	}
	if err != nil {
		if ae := (*apiError)(nil); !errors.As(err, &ae) {
			err = errors.New(publicError(err)) // the app's own failure as is; a platform one plainly, logged under a reference
		}
		s.appendLog(d.ID, fmt.Sprintf("==> scaling from %d to %d replicas failed: %v\n", from, n, err))
		return err
	}
	s.appendLog(d.ID, fmt.Sprintf("==> scaled from %d to %d replicas (%s)\n", from, n, reason))
	s.auditSystem(svc.env.project.WorkspaceID, "service.scale", svc.env.project.Name+"/"+svc.env.Name+"/"+svc.Name,
		map[string]any{"from": from, "to": n, "reason": reason})
	return nil
}

// addReplicas starts count more replicas of a live deployment, each placed, started and
// healthy before the deployment's instances (and an app's routes) include them. If one
// fails, the ones it added are removed.
func (s *server) addReplicas(ctx context.Context, svc Service, d Deployment, count int) error {
	placement, err := s.placeReplicas(ctx, svc, count)
	if err != nil {
		return err
	}
	envFile, cleanup, err := writeEnvFile(d.Config.Variables)
	if err != nil {
		return err
	}
	defer cleanup()
	log := deployLog{io.Discard}
	instances := append([]Instance(nil), d.Instances...)
	var added []Instance
	fail := func(err error) error {
		var names []string
		for _, in := range added {
			names = append(names, in.Container)
		}
		removeContainers(context.WithoutCancel(ctx), names)
		return err
	}
	for i, name := range newReplicaNames(appContainer(svc, d.ID), d.Instances, count) {
		n := placement[i]
		if err := ensureImage(ctx, n, d.Image, log); err != nil {
			return fail(err)
		}
		port, err := s.start(withNode(ctx, n), d, svc, d.Image, name, envFile, nil, d.Config.StartCommand, log)
		if err != nil {
			return fail(err)
		}
		in := Instance{Container: name, HostPort: port, Node: n.ID}
		added = append(added, in)
		if err := s.waitInstance(withNode(ctx, n), svc, in); err != nil {
			return fail(err)
		}
	}
	instances = append(instances, added...)
	if err := s.setInstances(ctx, d.ID, instances); err != nil {
		return fail(err)
	}
	d.Instances = instances
	if svc.Type == typeApp {
		return s.putRoutes(ctx, svc, d)
	}
	return nil
}

// newReplicaNames are count container names for new replicas of a deployment whose
// containers are named after base: base, base-1, base-2 and so on, skipping the names
// its instances have.
func newReplicaNames(base string, instances []Instance, count int) []string {
	used := map[string]bool{}
	for _, in := range instances {
		used[in.Container] = true
	}
	var names []string
	for i := 0; len(names) < count; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		if !used[name] {
			names = append(names, name)
		}
	}
	return names
}

// removeReplicas takes a live deployment's last count replicas out of its instances
// (and an app's routes), then drains them in the background.
func (s *server) removeReplicas(ctx context.Context, svc Service, d Deployment, count int) error {
	keep, gone := d.Instances[:len(d.Instances)-count], d.Instances[len(d.Instances)-count:]
	if err := s.setInstances(ctx, d.ID, keep); err != nil {
		return err
	}
	d.Instances = keep
	if svc.Type == typeApp {
		if err := s.putRoutes(ctx, svc, d); err != nil {
			return err
		}
	}
	var names []string
	for _, in := range gone {
		names = append(names, in.Container)
	}
	go drain(context.WithoutCancel(ctx), names)
	return nil
}

// waitInstance waits until a replica is healthy: an app answers, a worker stays up.
func (s *server) waitInstance(ctx context.Context, svc Service, in Instance) error {
	n := fleet.node(in.Node)
	if svc.Type == typeApp {
		return waitHealthy(withNode(ctx, n), in.Container, hostPortAddr(n, in.HostPort), svc.HealthcheckPath)
	}
	return waitRunning(withNode(ctx, n), in.Container)
}

// handleScale is POST .../services/{service}/scale {"replicas": 3}: in place for a live
// service, within its autoscaling bounds, and to one replica if it has volumes.
func (s *server) handleScale(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Replicas int `json:"replicas"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil {
		err = checkSettings(svc.Type, serviceSettings{Replicas: &req.Replicas})
	}
	if err == nil && req.Replicas > 1 {
		if vols, verr := s.listVolumes(r.Context(), svc.ID); verr != nil {
			err = verr
		} else if len(vols) > 0 {
			err = conflictf("%s has volumes, which only one replica can write; remove them to run replicas", svc.Name)
		}
	}
	if err == nil && svc.MaxReplicas > 0 && (req.Replicas < max(svc.MinReplicas, 1) || req.Replicas > svc.MaxReplicas) {
		err = conflictf("%s autoscales between %d and %d replicas; change the bounds with tarmac autoscale, or turn it off",
			svc.Name, max(svc.MinReplicas, 1), svc.MaxReplicas)
	}
	if err == nil {
		err = s.resize(context.WithoutCancel(r.Context()), svc, req.Replicas, "scaled by "+actor(r.Context()), true)
	}
	if err == nil {
		svc, err = s.pathService(r)
	}
	if err == nil {
		svc, err = s.describe(r.Context(), svc, true)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, svc)
}
