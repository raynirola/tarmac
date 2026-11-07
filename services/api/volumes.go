// Volumes: persistent directories for apps, workers and jobs. Each is a Docker volume
// labelled with its service, with a name people recognize and a size limit; deployments
// mount the service's current volumes, and a volume removed from the list is deleted
// once nothing live mounts it. Usage is measured in the background on every node
// (measureVolumes, volumes_usage.go) and compared with the limit, which is soft: tarmac
// warns as a volume fills, it doesn't stop writes. The runtime's side of volumes is in
// runtime_volumes.go.

package main

import (
	"context"
	"errors"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"tarmac/api/engines"
)

// Volume sizes, in MB: the default, and the most a volume can be given.
const (
	defaultVolumeMB = 5000
	maxVolumeMB     = 1_000_000 // 1 TB
)

// volumeNameRe is what a volume's name may be: a DNS label.
var volumeNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// listVolumes lists a service's volumes, by mount path, with their usage.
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

// defaultVolumeName is the service's name and the path's, e.g. web-data for /data.
func defaultVolumeName(service, mountPath string) string {
	return service + "-" + strings.ReplaceAll(strings.Trim(mountPath, "/"), "/", "-")
}

// insertVolume adds a volume to a service; errExists if it has one at that path or of
// that name.
func (s *server) insertVolume(ctx context.Context, serviceID, mountPath, name string, sizeMB int) error {
	_, err := s.db.Exec(ctx, `INSERT INTO volumes (id, service_id, mount_path, name, size_mb) VALUES ($1, $2, $3, $4, $5)`,
		"vol_"+newID(), serviceID, mountPath, name, sizeMB)
	if uniqueViolation(err, "volumes_service_id_mount_path_key") || uniqueViolation(err, "volumes_service_name_idx") {
		err = errExists
	}
	return err
}

// deleteVolumeRow removes a service's volume at mountPath from its list; errNotFound if
// there's none.
func (s *server) deleteVolumeRow(ctx context.Context, serviceID, mountPath string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM volumes WHERE service_id = $1 AND mount_path = $2`, serviceID, mountPath)
	if err == nil && tag.RowsAffected() == 0 {
		err = errNotFound
	}
	return err
}

// checkMountPath cleans a volume's mount path, which must be an absolute directory other
// than / and without : or , (they'd break the mount's syntax).
func checkMountPath(p string) (string, error) {
	clean := path.Clean(p)
	if !path.IsAbs(clean) || clean == "/" || strings.ContainsAny(clean, ":,") {
		return "", badRequestf("volume paths are absolute directories inside the container, like /data (got %q)", p)
	}
	return clean, nil
}

// checkVolumeSize checks a volume's size in MB; 0 is the default size.
func checkVolumeSize(mb int) (int, error) {
	if mb == 0 {
		return defaultVolumeMB, nil
	}
	if mb < 100 || mb > maxVolumeMB {
		return 0, badRequestf("volume sizes are from 100 MB to 1 TB (got %d MB)", mb)
	}
	return mb, nil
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

// pruneVolumesOn deletes the service's volumes on the context's node that are no longer
// in its list.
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

// addVolume adds a volume to a code service (an app, worker or job) with one replica,
// with a default name and size where none is given.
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
		err = refuseIfProtected(svc.env, "remove volumes in it")
	}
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

// handleListVolumes lists a service's volumes, with their usage.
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
