// Volume usage: measuring how much each volume holds on every reachable node, in the
// background and paced by what measuring costs, and announcing volumes that near their
// limit (volume.full). Volumes themselves (the API, creating and pruning them) are in
// volumes.go.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// volumeSizes is the latest measurement of every node's volumes.
var volumeSizes struct {
	sync.Mutex
	at       time.Time
	bytes    map[string]int64 // Docker volume name → bytes used
	readings map[string]volumeReading
	running  bool
}

// volumeReading is one volume's last measurement and what it cost.
type volumeReading struct {
	bytes int64
	at    time.Time
	took  time.Duration
	node  string
}

// due says whether a volume should be measured again. Measuring walks its files, so
// each volume is measured as often as costs about 2% of the time: a small one every
// pass, one that takes seconds to walk every few minutes, at most 15 apart. One near
// its limit is measured every pass regardless, so volume.full isn't late.
func (r volumeReading) due(limit int64) bool {
	if limit > 0 && r.bytes*4 >= limit*3 {
		return true
	}
	every := min(max(2*time.Minute, 50*r.took), 15*time.Minute)
	return time.Since(r.at) >= every-15*time.Second // a pass every 2 minutes mustn't just miss it
}

// usageOf is a volume's bytes in a usage map; -1 if it hasn't been measured.
func usageOf(usage map[string]int64, name string) int64 {
	if n, ok := usage[name]; ok {
		return n
	}
	return -1
}

// volumeUsage is every node's volume usage, measured at most a minute ago. A stale
// measurement is refreshed in the background; the first call waits for one, briefly.
func (s *server) volumeUsage(ctx context.Context) map[string]int64 {
	volumeSizes.Lock()
	fresh, have, running := time.Since(volumeSizes.at) < time.Minute, volumeSizes.bytes != nil, volumeSizes.running
	if !fresh && !running {
		volumeSizes.running = true
	}
	volumeSizes.Unlock()
	if !fresh && !running {
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.measureVolumes(context.WithoutCancel(ctx))
		}()
		if !have {
			select {
			case <-done:
			case <-time.After(3 * time.Second):
			case <-ctx.Done():
			}
		}
	}
	volumeSizes.Lock()
	defer volumeSizes.Unlock()
	return volumeSizes.bytes
}

// measureVolumes updates the volume readings that are due on every reachable node.
// A volume only grows while a running instance mounts it, so it's measured inside that
// instance (du over just that volume); one nothing mounts keeps its last reading. The
// runtime's own measure of every volume on a node (docker system df, which walks them
// all) is the fallback: for a volume never measured, or an instance without du.
func (s *server) measureVolumes(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	limits := map[string]int64{}
	if rows, err := s.db.Query(ctx, `SELECT id, size_mb FROM volumes`); err == nil {
		for rows.Next() {
			var v Volume
			if rows.Scan(&v.ID, &v.SizeMB) == nil {
				limits[volumeName(v)] = int64(v.SizeMB) << 20
			}
		}
		rows.Close()
	}
	volumeSizes.Lock()
	prev := maps.Clone(volumeSizes.readings)
	volumeSizes.Unlock()

	var mu sync.Mutex
	readings := map[string]volumeReading{}
	var wg sync.WaitGroup
	for _, n := range fleet.all() {
		if !n.up.Load() {
			mu.Lock()                              // earlier nodes' measurements are writing too
			keepNodeReadings(readings, prev, n.ID) // what an unreachable node's volumes last read
			mu.Unlock()
			continue
		}
		wg.Go(func() {
			got := s.measureNode(withNode(ctx, n), n, prev, limits)
			mu.Lock()
			maps.Copy(readings, got)
			mu.Unlock()
		})
	}
	wg.Wait()
	all := make(map[string]int64, len(readings))
	for name, r := range readings {
		all[name] = r.bytes
	}
	volumeSizes.Lock()
	volumeSizes.readings, volumeSizes.bytes, volumeSizes.at, volumeSizes.running = readings, all, time.Now(), false
	volumeSizes.Unlock()
	s.warnFullVolumes(ctx, all)
}

// keepNodeReadings copies node nodeID's readings from prev into dst, unchanged.
func keepNodeReadings(dst, prev map[string]volumeReading, nodeID string) {
	for name, r := range prev {
		if r.node == nodeID {
			dst[name] = r
		}
	}
}

// measureNode is node n's volume readings: tarmac's volumes that are due, measured,
// and the rest as they last read. If n's volumes or mounts can't be listed, it's every
// last reading from n, unchanged.
func (s *server) measureNode(ctx context.Context, n *node, prev map[string]volumeReading, limits map[string]int64) map[string]volumeReading {
	readings := map[string]volumeReading{}
	names, err := runner.ListVolumes(ctx, "")
	if err != nil {
		slog.Warn("measuring volumes", "node", n.ID, "err", err)
		keepNodeReadings(readings, prev, n.ID) // a failed listing changes nothing
		return readings
	}
	mounts, err := runner.VolumeMounts(ctx)
	if err != nil {
		slog.Warn("measuring volumes", "node", n.ID, "err", err)
		keepNodeReadings(readings, prev, n.ID)
		return readings
	}
	unmeasured := measureMountedVolumes(ctx, n, names, mounts, prev, limits, readings)
	if len(unmeasured) > 0 {
		measureVolumesWhole(ctx, n, unmeasured, prev, readings)
	}
	return readings
}

// measureMountedVolumes measures, inside the instance that mounts it, each of names
// that's tarmac's and due, four at a time, into readings; ones not due, or nothing
// writes, keep their last reading. It returns the volumes left to measure another way:
// ones never measured that nothing mounts, and ones du failed on.
func measureMountedVolumes(ctx context.Context, n *node, names []string, mounts map[string]VolumeMount,
	prev map[string]volumeReading, limits map[string]int64, readings map[string]volumeReading) []string {
	var mu sync.Mutex
	var unmeasured []string // for the runtime's whole-node measure
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, name := range names {
		if !strings.HasPrefix(name, "tarmac-") {
			continue // not tarmac's: the platform's own, or something else on the host
		}
		r, seen := prev[name]
		m, mounted := mounts[name]
		switch { // under mu: the du goroutines below write readings and unmeasured too
		case seen && (!mounted || !r.due(limits[name])):
			mu.Lock()
			readings[name] = r // unchanged: nothing writes it, or it isn't due
			mu.Unlock()
			continue
		case !mounted:
			mu.Lock()
			unmeasured = append(unmeasured, name)
			mu.Unlock()
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			start := time.Now()
			kb, err := duVolume(ctx, m)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				unmeasured = append(unmeasured, name)
				return
			}
			readings[name] = volumeReading{bytes: kb << 10, at: time.Now(), took: time.Since(start), node: n.ID}
		})
	}
	wg.Wait()
	return unmeasured
}

// duVolume is the KB a volume holds, by du inside the instance that mounts it.
func duVolume(ctx context.Context, m VolumeMount) (int64, error) {
	out, err := runner.ExecOutput(ctx, m.Instance, []string{"du", "-sk", m.Path})
	if err != nil {
		return 0, err
	}
	f := strings.Fields(out)
	if len(f) == 0 {
		return 0, fmt.Errorf("no output from du")
	}
	return strconv.ParseInt(f[0], 10, 64)
}

// measureVolumesWhole measures names with the runtime's measure of every volume on
// node n, into readings; one it can't size keeps its last reading, if it has one.
func measureVolumesWhole(ctx context.Context, n *node, names []string, prev, readings map[string]volumeReading) {
	start := time.Now()
	usage, err := runner.VolumeUsage(ctx)
	took := time.Since(start)
	for _, name := range names {
		if b, ok := usage[name]; ok && err == nil {
			readings[name] = volumeReading{bytes: b, at: time.Now(), took: took, node: n.ID}
		} else if r, ok := prev[name]; ok {
			readings[name] = r
		}
	}
	if err != nil {
		slog.Warn("measuring volumes", "node", n.ID, "err", err)
	}
}

// watchVolumes measures usage every two minutes, so a filling volume is noticed (and
// announced) even when nobody has its page open.
func (s *server) watchVolumes() {
	for range time.Tick(2 * time.Minute) {
		volumeSizes.Lock()
		running := volumeSizes.running
		if !running {
			volumeSizes.running = true
		}
		volumeSizes.Unlock()
		if !running {
			s.measureVolumes(context.Background())
		}
	}
}

// fullVolumes are the volumes announced as full, until they drop below 85% (so one
// hovering at 90% isn't announced over and over). Kept in memory: a restart may
// announce a still-full volume once more.
var fullVolumes sync.Map

// warnFullVolumes sends volume.full for each volume that has reached 90% of its limit.
func (s *server) warnFullVolumes(ctx context.Context, usage map[string]int64) {
	rows, err := s.db.Query(ctx, `SELECT id, service_id, name, mount_path, size_mb FROM volumes`)
	if err != nil {
		return
	}
	type vol struct {
		Volume
		serviceID string
	}
	vols, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (vol, error) {
		var v vol
		return v, row.Scan(&v.ID, &v.serviceID, &v.Name, &v.Path, &v.SizeMB)
	})
	if err != nil {
		return
	}
	for _, v := range vols {
		v.UsedBytes = usageOf(usage, volumeName(v.Volume))
		pct := v.UsedPct()
		_, announced := fullVolumes.Load(v.ID)
		switch {
		case pct >= 90 && !announced:
			svc, err := s.serviceByID(ctx, v.serviceID)
			if err != nil {
				continue
			}
			fullVolumes.Store(v.ID, true)
			s.emit(s.serviceEvent(svc, "volume.full", fmt.Sprintf("volume %s (%s) is %.0f%% full: %s of its %s limit",
				v.Name, v.Path, pct, decimalBytes(v.UsedBytes), v.Size()),
				fmt.Sprintf("/p/%s/%s/%s#volumes", svc.env.project.Name, svc.env.Name, svc.Name),
				map[string]any{"volume": v.Name, "path": v.Path, "used_bytes": v.UsedBytes, "size_mb": v.SizeMB}))
		case pct >= 0 && pct < 85 && announced:
			fullVolumes.Delete(v.ID)
		}
	}
}

// parseDockerSize reads Docker's human sizes, like 29.83kB or 1.2GB (powers of 1000).
func parseDockerSize(s string) (int64, bool) {
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	if i <= 0 {
		return 0, false
	}
	n, err := strconv.ParseFloat(s[:i], 64)
	mult, ok := map[string]float64{"B": 1, "kB": 1e3, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12, "PB": 1e15}[s[i:]]
	if err != nil || !ok {
		return 0, false
	}
	return int64(n * mult), true
}
