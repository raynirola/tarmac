package main

// Volumes: persistent directories for apps, workers and jobs. Each is a Docker volume
// labelled with its service; deployments mount the service's current volumes, and a
// volume removed from the list is deleted once nothing live mounts it.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/jackc/pgx/v5"
)

func (s *server) listVolumes(ctx context.Context, serviceID string) ([]Volume, error) {
	rows, err := s.db.Query(ctx, `SELECT id, mount_path, created_at FROM volumes WHERE service_id = $1 ORDER BY mount_path`, serviceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Volume, error) {
		var v Volume
		return v, row.Scan(&v.ID, &v.Path, &v.CreatedAt)
	})
}

func (s *server) insertVolume(ctx context.Context, serviceID, mountPath string) error {
	tag, err := s.db.Exec(ctx, `INSERT INTO volumes (id, service_id, mount_path) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		"vol_"+newID(), serviceID, mountPath)
	if err == nil && tag.RowsAffected() == 0 {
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

// prepareVolumes creates a service's volumes if needed and returns them.
func (s *server) prepareVolumes(ctx context.Context, svc Service) ([]Volume, error) {
	vols, err := s.listVolumes(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	for _, v := range vols {
		if _, err := dockerOutput(ctx, "volume", "create", "--label", "tarmac.service="+svc.ID, "--label", "tarmac.volume="+v.ID, volumeName(v)); err != nil {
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
	out, err := dockerOutput(ctx, "volume", "ls", "-q", "--filter", "label=tarmac.service="+svc.ID)
	if err != nil || out == "" {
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
	for _, name := range strings.Fields(out) {
		if !keep[name] {
			docker(ctx, io.Discard, "volume", "rm", name)
		}
	}
}

// handleAddVolume adds {"path"}; it's mounted from the next deploy.
func (s *server) handleAddVolume(w http.ResponseWriter, r *http.Request) {
	var req struct{ Path string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil && !runsCode(svc.Type) {
		err = badRequestf("%s is a %s; its storage is managed by its engine", svc.Name, svc.Type)
	}
	if err == nil && svc.Replicas > 1 {
		err = conflictf("%s runs %d replicas, and only one can write a volume; scale it to 1 first", svc.Name, svc.Replicas)
	}
	var mount string
	if err == nil {
		mount, err = checkMountPath(req.Path)
	}
	if err == nil {
		if err = s.insertVolume(r.Context(), svc.ID, mount); errors.Is(err, errExists) {
			err = conflictf("%s already has a volume at %s", svc.Name, mount)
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
	writeJSON(w, http.StatusCreated, vols)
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
