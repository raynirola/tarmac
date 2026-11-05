package main

// Scaling a live deployment in place, without a redeploy:
//
//   - resize adds replicas (started and health-checked before they get traffic) or removes
//     them (taken out of the route, then stopped gracefully). `tarmac scale` and the
//     autoscaler use it.
//   - drain removes containers gracefully: out of the route first, a moment for the edge
//     to notice, then SIGTERM with a grace period before they're removed. Deploys drain
//     the previous deployment this way instead of killing it.
//   - Autoscaling (runAutoscaler) follows CPU, and requests for apps, between a service's
//     bounds: up at once, down one replica at a time after load has stayed low a while.
//   - Scale-to-zero (runSleeper, wake): an idle app's containers are stopped and its route
//     marked sleeping; the edge asks for a wake-up on the next request and holds it until
//     the app answers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

const (
	routeSettle       = 2 * time.Second  // for the edge to pick up a route change before targets go away
	stopGrace         = 30               // seconds a container gets to finish after SIGTERM
	autoscaleEvery    = 30 * time.Second // how often load is checked
	scaleDownAfter    = 5 * time.Minute  // load must stay low this long before a replica goes
	scaleCooldown     = time.Minute      // after any change, before the next
	defaultTargetCPU  = 70
	sleepCheckEvery   = 30 * time.Second
	wakeTimeout       = 90 * time.Second
	wakeSubject       = "tarmac.wake"
	resizeLockTimeout = 2 * time.Minute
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
			docker(nctx, io.Discard, append([]string{"stop", "-t", strconv.Itoa(stopGrace)}, group...)...)
			docker(nctx, io.Discard, append([]string{"rm", "-f"}, group...)...)
		})
	}
	wg.Wait()
}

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
		s.appendLog(d.ID, fmt.Sprintf("==> scaling from %d to %d replicas failed: %v\n", from, n, err))
		return err
	}
	s.appendLog(d.ID, fmt.Sprintf("==> scaled from %d to %d replicas (%s)\n", from, n, reason))
	s.auditSystem(svc.env.project.WorkspaceID, "service.scale", svc.env.project.Name+"/"+svc.env.Name+"/"+svc.Name,
		map[string]any{"from": from, "to": n, "reason": reason})
	return nil
}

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
	used := map[string]bool{}
	for _, in := range d.Instances {
		used[in.Container] = true
	}
	base := appContainer(svc, d.ID)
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
	for i := 0; len(added) < count; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		if used[name] {
			continue
		}
		used[name] = true
		n := placement[len(added)]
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

// POST .../services/{service}/scale {"replicas": 3}: in place for a live service.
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

// --- autoscaling

type loadSample struct {
	cpuPct float64 // average per replica, % of one core
	rps    float64 // requests per second, all replicas
	ok     bool    // there was data
}

// load is a service's recent load: the last two minutes of CPU, the last minute of requests.
func (s *server) load(ctx context.Context, svc Service, d Deployment) loadSample {
	var l loadSample
	params := map[string]string{"svc": svc.ID, "dep": d.ID}
	err := s.chQuery(ctx, `SELECT avg(c) cpu, count() n FROM (
			SELECT container, avg(cpu_pct) c FROM metrics
			WHERE service_id = {svc:String} AND deployment_id = {dep:String} AND ts >= now() - INTERVAL 2 MINUTE GROUP BY container)`,
		params, func(line []byte) error {
			var r struct {
				CPU *float64 `json:"cpu"`
				N   int      `json:"n"`
			}
			err := json.Unmarshal(line, &r)
			if r.CPU != nil && r.N > 0 {
				l.cpuPct, l.ok = *r.CPU, true
			}
			return err
		})
	if err != nil {
		return loadSample{}
	}
	if svc.Type == typeApp {
		s.chQuery(ctx, `SELECT count() / 60 rps FROM access_logs WHERE service_id = {svc:String} AND ts >= now() - INTERVAL 1 MINUTE`,
			params, func(line []byte) error {
				var r struct {
					RPS float64 `json:"rps"`
				}
				err := json.Unmarshal(line, &r)
				l.rps = r.RPS
				return err
			})
	}
	return l
}

// desiredReplicas is how many replicas the load calls for, within the service's bounds.
func desiredReplicas(svc Service, current int, l loadSample) int {
	lo, hi := max(svc.MinReplicas, 1), svc.MaxReplicas
	want := current
	if l.ok {
		cpuLimit, _ := svc.limits()
		util := l.cpuPct / math.Max(cpuLimit, 0.01) // % of each replica's limit
		target := float64(cmpOr(svc.TargetCPU, defaultTargetCPU))
		want = int(math.Ceil(float64(current) * util / target))
		if svc.TargetRPS > 0 {
			want = max(want, int(math.Ceil(l.rps/float64(svc.TargetRPS))))
		}
	}
	return min(max(want, lo), hi)
}

type scaleState struct {
	lowSince, changed time.Time
}

func (s *server) runAutoscaler() {
	states := map[string]*scaleState{}
	for range time.Tick(autoscaleEvery) {
		ctx, cancel := context.WithTimeout(context.Background(), autoscaleEvery)
		rows, err := s.db.Query(ctx, `SELECT id FROM services WHERE max_replicas > 0 AND NOT sleeping AND type IN ('app', 'worker')`)
		var ids []string
		if err == nil {
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil {
					ids = append(ids, id)
				}
			}
			rows.Close()
		}
		for _, id := range ids {
			if states[id] == nil {
				states[id] = &scaleState{}
			}
			s.autoscaleOne(ctx, id, states[id])
		}
		cancel()
	}
}

func (s *server) autoscaleOne(ctx context.Context, id string, st *scaleState) {
	svc, err := s.serviceByID(ctx, id)
	if err != nil {
		return
	}
	d, err := s.liveDeployment(ctx, id)
	if err != nil {
		return
	}
	current := len(d.Instances)
	if current == 0 {
		return
	}
	want := desiredReplicas(svc, current, s.load(ctx, svc, d))
	now := time.Now()
	switch {
	case want > current:
		st.lowSince = time.Time{}
		if now.Sub(st.changed) < scaleCooldown && current >= max(svc.MinReplicas, 1) {
			return
		}
	case want < current:
		if current > svc.MaxReplicas { // bounds lowered: follow them now
			want = svc.MaxReplicas
			break
		}
		if st.lowSince.IsZero() {
			st.lowSince = now
		}
		if now.Sub(st.lowSince) < scaleDownAfter || now.Sub(st.changed) < scaleCooldown {
			return
		}
		want = current - 1 // gently
	default:
		st.lowSince = time.Time{}
		return
	}
	reason := fmt.Sprintf("autoscaled: %d → %d", current, want)
	if err := s.resize(context.Background(), svc, want, reason, false); err != nil {
		slog.Warn("autoscaling", "service", svc.Name, "to", want, "err", err)
		return
	}
	st.changed, st.lowSince = now, time.Time{}
	slog.Info("autoscaled", "service", svc.Name, "from", current, "to", want)
}

// --- scale to zero

// runSleeper puts apps to sleep once they've had no requests for their sleep_after.
func (s *server) runSleeper() {
	for range time.Tick(sleepCheckEvery) {
		ctx, cancel := context.WithTimeout(context.Background(), sleepCheckEvery)
		rows, err := s.db.Query(ctx, `SELECT s.id, s.sleep_after_s, d.updated_at FROM services s
			JOIN deployments d ON d.service_id = s.id AND d.status = 'live'
			WHERE s.sleep_after_s > 0 AND NOT s.sleeping AND s.type = 'app'`)
		type idle struct {
			id    string
			after int
			since time.Time
		}
		var list []idle
		if err == nil {
			for rows.Next() {
				var x idle
				if rows.Scan(&x.id, &x.after, &x.since) == nil {
					list = append(list, x)
				}
			}
			rows.Close()
		}
		for _, x := range list {
			if v, ok := s.wokeAt.Load(x.id); ok && v.(time.Time).After(x.since) {
				x.since = v.(time.Time)
			}
			last, ok := s.lastRequest(ctx, x.id)
			if !ok {
				continue // no request data (ClickHouse down?): don't guess
			}
			if last.After(x.since) {
				x.since = last
			}
			if time.Since(x.since) < time.Duration(x.after)*time.Second {
				continue
			}
			svc, err := s.serviceByID(ctx, x.id)
			if err == nil {
				err = s.sleep(context.Background(), svc)
			}
			if err != nil {
				slog.Warn("putting an idle app to sleep", "service", x.id, "err", err)
			}
		}
		cancel()
	}
}

// lastRequest is when an app last got a request (zero if never); ok is false if unknown.
func (s *server) lastRequest(ctx context.Context, serviceID string) (time.Time, bool) {
	var last time.Time
	ok := false
	err := s.chQuery(ctx, `SELECT toUnixTimestamp(max(ts)) t, count() n FROM access_logs WHERE service_id = {svc:String} AND ts >= now() - INTERVAL 7 DAY`,
		map[string]string{"svc": serviceID}, func(line []byte) error {
			var r struct {
				T int64 `json:"t"`
				N int   `json:"n"`
			}
			err := json.Unmarshal(line, &r)
			ok = err == nil
			if r.N > 0 {
				last = time.Unix(r.T, 0)
			}
			return err
		})
	return last, ok && err == nil
}

// sleep stops an idle app: its route is marked sleeping first, so the edge holds new
// requests for a wake-up instead of sending them to stopped containers.
func (s *server) sleep(ctx context.Context, svc Service) error {
	lockCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	unlock, err := s.lockService(lockCtx, svc.ID)
	cancel()
	if err != nil {
		return nil // deploying; it isn't idle
	}
	defer unlock()
	d, err := s.liveDeployment(ctx, svc.ID)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET sleeping = true WHERE id = $1`, svc.ID); err != nil {
		return err
	}
	svc.Sleeping = true
	if err := s.putRoutes(ctx, svc, d); err != nil {
		s.db.Exec(ctx, `UPDATE services SET sleeping = false WHERE id = $1`, svc.ID)
		return err
	}
	time.Sleep(routeSettle)
	for _, in := range d.Instances {
		docker(withNode(ctx, fleet.node(in.Node)), io.Discard, "stop", "-t", strconv.Itoa(stopGrace), in.Container)
	}
	s.appendLog(d.ID, fmt.Sprintf("==> asleep after %s without requests; the next request wakes it\n", time.Duration(svc.SleepAfter)*time.Second))
	slog.Info("app asleep", "service", svc.Name)
	return nil
}

// wake starts a sleeping app again and returns its route. Concurrent wakes of one app
// share the work.
func (s *server) wake(ctx context.Context, serviceID string) ([]byte, error) {
	call, loaded := s.wakes.LoadOrStore(serviceID, &wakeCall{done: make(chan struct{})})
	c := call.(*wakeCall)
	if loaded {
		select {
		case <-c.done:
			return c.route, c.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.route, c.err = s.doWake(ctx, serviceID)
	s.wakes.Delete(serviceID)
	close(c.done)
	return c.route, c.err
}

type wakeCall struct {
	done  chan struct{}
	route []byte
	err   error
}

func (s *server) doWake(ctx context.Context, serviceID string) ([]byte, error) {
	unlock, err := s.lockService(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	svc, err := s.serviceByID(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	d, err := s.liveDeployment(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if svc.Sleeping {
		start := time.Now()
		if err := s.startStopped(ctx, svc, &d); err != nil {
			return nil, err
		}
		if _, err := s.db.Exec(ctx, `UPDATE services SET sleeping = false WHERE id = $1`, svc.ID); err != nil {
			return nil, err
		}
		svc.Sleeping = false
		if err := s.putRoutes(ctx, svc, d); err != nil {
			return nil, err
		}
		s.wokeAt.Store(svc.ID, time.Now())
		s.appendLog(d.ID, fmt.Sprintf("==> woken by a request in %s\n", time.Since(start).Round(10*time.Millisecond)))
		slog.Info("app woken", "service", svc.Name, "in", time.Since(start).Round(10*time.Millisecond))
	}
	return routeValue(svc, d), nil
}

// startStopped starts a deployment's stopped containers and waits until they're healthy.
// A container that can't be started (gone with its node's restart, say) is recreated.
func (s *server) startStopped(ctx context.Context, svc Service, d *Deployment) error {
	var envFile string
	cleanup := func() {}
	defer func() { cleanup() }()
	for i, in := range d.Instances {
		n := fleet.node(in.Node)
		nctx := withNode(ctx, n)
		if err := docker(nctx, io.Discard, "start", in.Container); err != nil {
			if envFile == "" {
				f, done, err := writeEnvFile(d.Config.Variables)
				if err != nil {
					return err
				}
				envFile, cleanup = f, done
			}
			docker(nctx, io.Discard, "rm", "-f", in.Container)
			if err := ensureImage(ctx, n, d.Image, io.Discard); err != nil {
				return err
			}
			port, err := s.start(nctx, *d, svc, d.Image, in.Container, envFile, nil, d.Config.StartCommand, deployLog{io.Discard})
			if err != nil {
				return err
			}
			d.Instances[i].HostPort = port
		}
	}
	if err := s.setInstances(ctx, d.ID, d.Instances); err != nil {
		return err
	}
	var wg sync.WaitGroup
	errs := make([]error, len(d.Instances))
	for i, in := range d.Instances {
		wg.Go(func() { errs[i] = s.waitInstance(ctx, svc, in) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// serveWakes answers the edge's wake-up requests: the reply is the app's route, or an
// error message starting with "error:".
func (s *server) serveWakes() error {
	_, err := s.nc.Subscribe(wakeSubject, func(m *nats.Msg) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), wakeTimeout)
			defer cancel()
			route, err := s.wake(ctx, string(m.Data))
			if err != nil {
				slog.Warn("waking an app", "service", string(m.Data), "err", err)
				m.Respond([]byte("error: " + err.Error()))
				return
			}
			m.Respond(route)
		}()
	})
	return err
}
