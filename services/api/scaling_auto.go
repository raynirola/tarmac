// Autoscaling: every 30 seconds, each service with autoscaling on is sized to its load
// (CPU, and requests for apps, from ClickHouse) within its bounds: up at once, down one
// replica at a time once load has stayed low for a while. The resizing itself is
// resize (scaling.go).

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"time"
)

// When and how far the autoscaler moves.
const (
	autoscaleEvery   = 30 * time.Second // how often load is checked
	scaleDownAfter   = 5 * time.Minute  // load must stay low this long before a replica goes
	scaleCooldown    = time.Minute      // after any change, before the next
	defaultTargetCPU = 70               // % of each replica's CPU limit, unless the service sets one
)

// loadSample is a service's recent load.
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

// scaleState is what the autoscaler remembers of a service between checks: since when
// its load has been low, and when it was last resized.
type scaleState struct {
	lowSince, changed time.Time
}

// runAutoscaler checks every autoscaled app and worker outside suspended workspaces
// every autoscaleEvery, for as long as the API runs.
func (s *server) runAutoscaler() {
	states := map[string]*scaleState{}
	for range time.Tick(autoscaleEvery) {
		ctx, cancel := context.WithTimeout(context.Background(), autoscaleEvery)
		rows, err := s.db.Query(ctx, `SELECT s.id FROM services s WHERE s.max_replicas > 0 AND NOT s.sleeping AND s.type IN ('app', 'worker') AND `+activeServiceSQL)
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

// autoscaleOne resizes one service to its load: up at once (unless it changed within
// scaleCooldown and is within its bounds), down one replica once load has stayed low
// for scaleDownAfter, and down to its maximum at once if its bounds were lowered.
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
