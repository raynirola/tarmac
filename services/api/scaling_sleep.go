// Scale to zero: an app idle for its sleep_after is put to sleep (its route marked
// sleeping, then its containers stopped); the edge holds the next request and asks over
// NATS for a wake-up, which starts the containers again and answers with the route.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// How apps sleep and wake.
const (
	sleepCheckEvery = 30 * time.Second // how often apps are checked for idleness
	wakeTimeout     = 90 * time.Second // how long a wake-up may take
	wakeSubject     = "tarmac.wake"    // where the edge asks for wake-ups
)

// runSleeper puts apps to sleep once they've had no requests for their sleep_after.
func (s *server) runSleeper() {
	for range time.Tick(sleepCheckEvery) {
		ctx, cancel := context.WithTimeout(context.Background(), sleepCheckEvery)
		rows, err := s.db.Query(ctx, `SELECT s.id, s.sleep_after_s, d.updated_at FROM services s
			JOIN deployments d ON d.service_id = s.id AND d.status = 'live'
			WHERE s.sleep_after_s > 0 AND NOT s.sleeping AND s.type = 'app' AND `+activeServiceSQL)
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
		runner.Stop(withNode(ctx, fleet.node(in.Node)), stopGrace*time.Second, in.Container)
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

// wakeCall is one wake-up of an app in progress, which concurrent wakes wait for.
type wakeCall struct {
	done  chan struct{}
	route []byte
	err   error
}

// doWake wakes an app under its service lock, if it's still asleep and its workspace
// isn't suspended, and returns its route.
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
	if err := s.refuseSuspended(ctx, svc.env.project.WorkspaceID); err != nil {
		return nil, err // its route was removed; nothing in it starts (suspend.go)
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
		if err := runner.Resume(nctx, in.Container); err != nil {
			if envFile == "" {
				f, done, err := writeEnvFile(d.Config.Variables)
				if err != nil {
					return err
				}
				envFile, cleanup = f, done
			}
			runner.Remove(nctx, in.Container)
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
				m.Respond([]byte("error: it didn't start in time; try again in a moment"))
				return
			}
			m.Respond(route)
		}()
	})
	return err
}
