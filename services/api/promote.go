// Promotion and rebuilds: a deployment's uploaded source is kept in object storage, so
// it can be built again, in its own environment (rebuild) or another (promote). Images
// aren't copied between environments, because builds can bake in their environment's
// config (Laravel caches it at build time); rebuilding the same source with the target
// environment's variables is what makes a promotion safe.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
)

// extractArchive unpacks the source tarball at path into dst (extractTarGz).
func extractArchive(path, dst string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return extractTarGz(f, dst)
}

// rebuildFrom builds deployment d's source for svc.
func (s *server) rebuildFrom(ctx context.Context, d Deployment, svc Service, trigger, reason string) (*Deployment, error) {
	if d.SourceKey == "" {
		return nil, conflictf("deployment %s has no saved source (it wasn't an upload, or predates source archives)", d.ID)
	}
	rc, err := s.getOpened(ctx, d.WorkspaceID, sourcesBucket, d.SourceKey)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	src := filepath.Join(s.dataDir, "builds", newID())
	if err := extractTarGz(rc, src); err != nil {
		os.RemoveAll(src)
		slog.Error("unpacking a saved source archive", "deployment", d.ID, "err", err)
		return nil, fmt.Errorf("couldn't unpack the saved source of deployment %s; try again in a few minutes", d.ID)
	}
	nd, err := s.startDeployment(ctx, svc, trigger, "", deployPlan{Src: src, SourceKey: d.SourceKey, PromotedFrom: d.ID, Reason: reason})
	if err != nil {
		os.RemoveAll(src)
	}
	return nd, err
}

// promote rebuilds a deployment's source for the same-named service in another environment.
func (s *server) promote(ctx context.Context, id, envName string) (*Deployment, error) {
	d, err := s.getDeployment(ctx, id)
	if errors.Is(err, errNotFound) {
		return nil, notFoundf("no deployment %s", id)
	}
	if err != nil {
		return nil, err
	}
	from, err := s.serviceByID(ctx, d.ServiceID)
	if err != nil {
		return nil, err
	}
	if envName == from.env.Name {
		return nil, badRequestf("%s is already in %s; use tarmac rebuild or tarmac redeploy", id, envName)
	}
	to, err := s.getEnvironment(ctx, from.env.project, envName)
	if errors.Is(err, errNotFound) {
		return nil, notFoundf("%s has no environment named %s", from.env.project.Name, envName)
	}
	if err != nil {
		return nil, err
	}
	target, err := s.getService(ctx, to, from.Name)
	if errors.Is(err, errNotFound) {
		return nil, notFoundf("%s has no service named %s; clone the environment or create the service first", envName, from.Name)
	}
	if err != nil {
		return nil, err
	}
	if target.Type != from.Type {
		return nil, conflictf("%s is a %s in %s but a %s in %s", from.Name, from.Type, from.env.Name, target.Type, envName)
	}
	return s.rebuildFrom(ctx, d, target, "promote",
		fmt.Sprintf("promoting deployment %s from %s: same source, rebuilt with %s's configuration", d.ID, from.env.Name, envName))
}

// handlePromote promotes the deployment in the path to {"environment"}.
func (s *server) handlePromote(w http.ResponseWriter, r *http.Request) {
	var req struct{ Environment string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	d, err := s.promote(context.WithoutCancel(r.Context()), r.PathValue("id"), req.Environment)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// handleRebuild builds the live deployment's source again with the current config.
func (s *server) handleRebuild(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	svc, err := s.pathService(r)
	var live Deployment
	if err == nil {
		if live, err = s.liveDeployment(ctx, svc.ID); errors.Is(err, errNotFound) {
			err = conflictf("%s has nothing live to rebuild; deploy it first", svc.Name)
		}
	}
	var d *Deployment
	if err == nil {
		d, err = s.rebuildFrom(ctx, live, svc, "rebuild", "rebuilding the source of deployment "+live.ID+" with the current configuration")
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}
