package main

// Volumes: persistent directories for apps, workers and jobs. Each is a Docker volume
// labelled with its service, with a name people recognize and a size limit; deployments
// mount the service's current volumes, and a volume removed from the list is deleted
// once nothing live mounts it. Usage is measured in the background on every node
// (measureVolumes) and compared with the limit, which is soft: tarmac warns as a
// volume fills, it doesn't stop writes.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"tarmac/api/engines"
)

const (
	defaultVolumeMB = 5000
	maxVolumeMB     = 1_000_000 // 1 TB
)

var volumeNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (s *server) listVolumes(ctx context.Context, serviceID string) ([]Volume, error) {
	rows, err := s.db.Query(ctx, `SELECT id, name, mount_path, size_mb, created_at FROM volumes WHERE service_id = $1 ORDER BY mount_path`, serviceID)
	if err != nil {
		return nil, err
	}
	vols, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Volume, error) {
		var v Volume
		return v, row.Scan(&v.ID, &v.Name, &v.Path, &v.SizeMB, &v.CreatedAt)
	})
	usage := s.volumeUsage(ctx)
	for i := range vols {
		vols[i].UsedBytes = usageOf(usage, volumeName(vols[i]))
	}
	return vols, err
}

// envVolumes lists every volume in an environment: its services' own, then its engines'
// data volumes (no limit; their engine manages them), with usage.
func (s *server) envVolumes(ctx context.Context, envID string, svcs []Service) ([]Volume, error) {
	rows, err := s.db.Query(ctx, `SELECT v.id, v.name, v.mount_path, v.size_mb, v.created_at, s.slug FROM volumes v
		JOIN services s ON s.id = v.service_id WHERE s.environment_id = $1 ORDER BY s.slug, v.mount_path`, envID)
	if err != nil {
		return nil, err
	}
	vols, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Volume, error) {
		var v Volume
		return v, row.Scan(&v.ID, &v.Name, &v.Path, &v.SizeMB, &v.CreatedAt, &v.Service)
	})
	if err != nil {
		return nil, err
	}
	usage := s.volumeUsage(ctx)
	for i := range vols {
		vols[i].UsedBytes = usageOf(usage, volumeName(vols[i]))
	}
	for _, svc := range svcs {
		if !svc.engineBacked() {
			continue
		}
		v := Volume{Name: svc.Name + "-data", Service: svc.Name, CreatedAt: svc.CreatedAt, UsedBytes: usageOf(usage, engineVolume(svc))}
		if e, ok := engines.Get(svc.Engine); ok {
			v.Path = e.Container(svc.Version, svc.Credentials).DataDir
		}
		vols = append(vols, v)
	}
	return vols, nil
}

func usageOf(usage map[string]int64, name string) int64 {
	if n, ok := usage[name]; ok {
		return n
	}
	return -1
}

// defaultVolumeName is the service's name and the path's, e.g. web-data for /data.
func defaultVolumeName(service, mountPath string) string {
	return service + "-" + strings.ReplaceAll(strings.Trim(mountPath, "/"), "/", "-")
}

func (s *server) insertVolume(ctx context.Context, serviceID, mountPath, name string, sizeMB int) error {
	_, err := s.db.Exec(ctx, `INSERT INTO volumes (id, service_id, mount_path, name, size_mb) VALUES ($1, $2, $3, $4, $5)`,
		"vol_"+newID(), serviceID, mountPath, name, sizeMB)
	if uniqueViolation(err, "volumes_service_id_mount_path_key") || uniqueViolation(err, "volumes_service_name_idx") {
		err = errExists
	}
	return err
}

func (s *server) deleteVolumeRow(ctx context.Context, serviceID, mountPath string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM volumes WHERE service_id = $1 AND mount_path = $2`, serviceID, mountPath)
	if err == nil && tag.RowsAffected() == 0 {
		err = errNotFound
	}
	return err
}

func checkMountPath(p string) (string, error) {
	clean := path.Clean(p)
	if !path.IsAbs(clean) || clean == "/" || strings.ContainsAny(clean, ":,") {
		return "", badRequestf("volume paths are absolute directories inside the container, like /data (got %q)", p)
	}
	return clean, nil
}

func checkVolumeSize(mb int) (int, error) {
	if mb == 0 {
		return defaultVolumeMB, nil
	}
	if mb < 100 || mb > maxVolumeMB {
		return 0, badRequestf("volume sizes are from 100 MB to 1 TB (got %d MB)", mb)
	}
	return mb, nil
}

// --- usage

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
			for name, r := range prev { // keep what an unreachable node's volumes last read
				if r.node == n.ID {
					readings[name] = r
				}
			}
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

func (s *server) measureNode(ctx context.Context, n *node, prev map[string]volumeReading, limits map[string]int64) map[string]volumeReading {
	readings := map[string]volumeReading{}
	keep := func() map[string]volumeReading { // a failed listing changes nothing
		for name, r := range prev {
			if r.node == n.ID {
				readings[name] = r
			}
		}
		return readings
	}
	names, err := runner.ListVolumes(ctx, "")
	if err != nil {
		slog.Warn("measuring volumes", "node", n.ID, "err", err)
		return keep()
	}
	mounts, err := runner.VolumeMounts(ctx)
	if err != nil {
		slog.Warn("measuring volumes", "node", n.ID, "err", err)
		return keep()
	}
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
		switch {
		case seen && (!mounted || !r.due(limits[name])):
			readings[name] = r // unchanged: nothing writes it, or it isn't due
			continue
		case !mounted:
			unmeasured = append(unmeasured, name)
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			start := time.Now()
			out, err := runner.ExecOutput(ctx, m.Instance, []string{"du", "-sk", m.Path})
			var kb int64
			if err == nil {
				f := strings.Fields(out)
				if len(f) == 0 {
					err = fmt.Errorf("no output from du")
				} else {
					kb, err = strconv.ParseInt(f[0], 10, 64)
				}
			}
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
	if len(unmeasured) > 0 {
		start := time.Now()
		usage, err := runner.VolumeUsage(ctx)
		took := time.Since(start)
		for _, name := range unmeasured {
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
	return readings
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

// prepareVolumes creates a service's volumes if needed and returns them.
func (s *server) prepareVolumes(ctx context.Context, svc Service) ([]Volume, error) {
	vols, err := s.listVolumes(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	for _, v := range vols {
		if err := runner.CreateVolume(ctx, volumeName(v), "tarmac.service="+svc.ID, "tarmac.volume="+v.ID); err != nil {
			return nil, err
		}
	}
	return vols, nil
}

// pruneVolumes deletes the service's Docker volumes that are no longer in its list.
// Ones still mounted by a container stay until a later prune.
func (s *server) pruneVolumes(ctx context.Context, svc Service) {
	onEachNode(ctx, func(ctx context.Context) { s.pruneVolumesOn(ctx, svc) })
}

func (s *server) pruneVolumesOn(ctx context.Context, svc Service) {
	names, err := runner.ListVolumes(ctx, "tarmac.service="+svc.ID)
	if err != nil || len(names) == 0 {
		return
	}
	vols, err := s.listVolumes(ctx, svc.ID)
	if err != nil {
		return
	}
	keep := map[string]bool{}
	for _, v := range vols {
		keep[volumeName(v)] = true
	}
	for _, name := range names {
		if !keep[name] {
			runner.RemoveVolumes(ctx, name) // one still mounted stays, for a later prune
		}
	}
}

// handleAddVolume adds {"path", "name", "size_mb"} (name and size optional); it's mounted
// from the next deploy.
func (s *server) handleAddVolume(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path   string `json:"path"`
		Name   string `json:"name"`
		SizeMB int    `json:"size_mb"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil {
		err = s.addVolume(r.Context(), svc, req.Path, req.Name, req.SizeMB)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	vols, err := s.listVolumes(r.Context(), svc.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, vols)
}

func (s *server) addVolume(ctx context.Context, svc Service, mountPath, name string, sizeMB int) error {
	if !runsCode(svc.Type) {
		return badRequestf("%s is a %s; its storage is managed by its engine", svc.Name, svc.Type)
	}
	if svc.Replicas > 1 {
		return conflictf("%s runs %d replicas, and only one can write a volume; scale it to 1 first", svc.Name, svc.Replicas)
	}
	mount, err := checkMountPath(mountPath)
	if err != nil {
		return err
	}
	if name = strings.TrimSpace(name); name == "" {
		name = defaultVolumeName(svc.Name, mount)
	}
	if !volumeNameRe.MatchString(name) {
		return badRequestf("volume names are lowercase letters, digits and dashes (got %q)", name)
	}
	if sizeMB, err = checkVolumeSize(sizeMB); err != nil {
		return err
	}
	if err = s.insertVolume(ctx, svc.ID, mount, name, sizeMB); errors.Is(err, errExists) {
		err = conflictf("%s already has a volume at %s or called %s", svc.Name, mount, name)
	}
	return err
}

// handleUpdateVolume renames or resizes the volume at ?path=: {"name", "size_mb"}, either.
// Neither touches the data or needs a deploy.
func (s *server) handleUpdateVolume(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   *string `json:"name"`
		SizeMB *int    `json:"size_mb"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	var mount string
	if err == nil {
		mount, err = checkMountPath(r.URL.Query().Get("path"))
	}
	if err == nil && req.Name != nil && !volumeNameRe.MatchString(*req.Name) {
		err = badRequestf("volume names are lowercase letters, digits and dashes (got %q)", *req.Name)
	}
	if err == nil && req.SizeMB != nil {
		if *req.SizeMB == 0 {
			err = badRequestf("a size is from 100 MB to 1 TB")
		} else {
			_, err = checkVolumeSize(*req.SizeMB)
		}
	}
	if err == nil {
		var tag pgconn.CommandTag
		tag, err = s.db.Exec(r.Context(), `UPDATE volumes SET name = coalesce($3, name), size_mb = coalesce($4, size_mb)
			WHERE service_id = $1 AND mount_path = $2`, svc.ID, mount, req.Name, req.SizeMB)
		switch {
		case uniqueViolation(err, "volumes_service_name_idx"):
			err = conflictf("%s already has a volume called %s", svc.Name, *req.Name)
		case err == nil && tag.RowsAffected() == 0:
			err = notFoundf("%s has no volume at %s", svc.Name, mount)
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	vols, err := s.listVolumes(r.Context(), svc.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vols)
}

// handleRemoveVolume removes ?path= from the service. If it's live, it redeploys without
// the volume, and the data is deleted once the old deployment is gone.
func (s *server) handleRemoveVolume(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	svc, err := s.pathService(r)
	var mount string
	if err == nil {
		mount, err = checkMountPath(r.URL.Query().Get("path"))
	}
	if err == nil {
		if err = s.deleteVolumeRow(ctx, svc.ID, mount); errors.Is(err, errNotFound) {
			err = notFoundf("%s has no volume at %s", svc.Name, mount)
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	d, err := s.release(ctx, svc, "removed volume "+mount)
	if err != nil {
		writeErr(w, err)
		return
	}
	if d == nil {
		s.pruneVolumes(ctx, svc)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": d})
}

func (s *server) handleListVolumes(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var vols []Volume
	if err == nil {
		vols, err = s.listVolumes(r.Context(), svc.ID)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, vols)
}
