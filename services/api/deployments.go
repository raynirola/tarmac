package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
)

const maxUpload = 512 << 20

// handleUpload builds and deploys an uploaded source tarball. With ?create=1 it creates
// the project, environment and service (as ?type=, default app) if they don't exist.
func (s *server) handleUpload(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	var svc Service
	var err error
	if r.URL.Query().Get("create") == "1" {
		typ := r.URL.Query().Get("type")
		if typ == "" {
			typ = typeApp
		}
		if typ != typeApp && typ != typeWorker {
			writeErr(w, badRequestf("deploys can create apps and workers; create scheduled jobs first with `tarmac service create <name> --cron \"<schedule>\"`"))
			return
		}
		svc, err = s.ensureService(ctx, r.PathValue("project"), r.PathValue("env"), r.PathValue("service"), typ)
	} else {
		svc, err = s.pathService(r)
	}
	if err == nil && svc.engineBacked() {
		err = badRequestf("%s is a %s; only apps and workers are deployed from source", svc.Name, svc.Type)
	}
	if err != nil {
		writeErr(w, err)
		return
	}

	archive, err := os.CreateTemp(filepath.Join(s.dataDir, "builds"), "upload-*.tar.gz")
	if err != nil {
		writeErr(w, err)
		return
	}
	defer os.Remove(archive.Name())
	_, err = io.Copy(archive, http.MaxBytesReader(w, r.Body, maxUpload))
	if err := errors.Join(err, archive.Close()); err != nil {
		writeErr(w, badRequestf("reading upload: %v", err))
		return
	}
	d, err := s.deployArchive(ctx, svc, archive.Name(), "")
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// deployArchive builds and deploys a source tarball. It keeps the archive, so the
// deployment can be rebuilt or promoted later, then unpacks it to build.
func (s *server) deployArchive(ctx context.Context, svc Service, archive, reason string) (*Deployment, error) {
	src := filepath.Join(s.dataDir, "builds", newID())
	if err := extractArchive(archive, src); err != nil {
		os.RemoveAll(src)
		return nil, badRequestf("reading upload: %v", err)
	}
	key := "sources/" + newID() + ".tar.gz"
	if _, err := s.putSealed(ctx, svc.env.project.WorkspaceID, sourcesBucket, key, archive); err != nil {
		slog.Warn("keeping source archive; this deployment can't be rebuilt or promoted", "err", err)
		key = ""
	}
	d, err := s.startDeployment(ctx, svc, "upload", "", deployPlan{Src: src, SourceKey: key, Reason: reason})
	if err != nil {
		os.RemoveAll(src)
	}
	return d, err
}

func (s *server) handleListDeployments(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	deps, err := s.listDeployments(r.Context(), svc.ID, 50)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deps)
}

func (s *server) handleRedeploy(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		var d *Deployment
		if d, err = s.redeploy(context.WithoutCancel(r.Context()), svc); err == nil {
			writeJSON(w, http.StatusCreated, d)
			return
		}
	}
	writeErr(w, err)
}

// redeploy runs the live image again with the service's current configuration.
func (s *server) redeploy(ctx context.Context, svc Service) (*Deployment, error) {
	if svc.engineBacked() {
		return nil, badRequestf("%s is a %s; there's nothing to redeploy", svc.Name, svc.Type)
	}
	if _, err := s.liveDeployment(ctx, svc.ID); errors.Is(err, errNotFound) {
		return nil, conflictf("%s has nothing live to redeploy; deploy it first", svc.Name)
	} else if err != nil {
		return nil, err
	}
	return s.startDeployment(ctx, svc, "redeploy", "", deployPlan{Reason: "redeploying with the current configuration"})
}

// rollback deploys an earlier deployment's image with the exact configuration it ran with.
func (s *server) rollback(ctx context.Context, id string) (*Deployment, error) {
	d, err := s.getDeployment(ctx, id)
	if errors.Is(err, errNotFound) {
		return nil, notFoundf("no deployment %s", id)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case d.Status == statusLive:
		return nil, conflictf("%s is already live", id)
	case d.Image == "" || d.Config.Variables == nil:
		return nil, conflictf("%s never got as far as building an image, so there's nothing to roll back to", id)
	case d.ImagePruned && builtHere(d.Image): // a registry image is pulled again
		hint := "redeploy that code instead"
		if d.Git != nil {
			hint = "deploy that commit again: tarmac github deploy " + d.Git.Short()
		}
		return nil, conflictf("%s's image was cleaned up (only each service's latest %d are kept); %s", id, keepImages, hint)
	}
	svc, err := s.serviceByID(ctx, d.ServiceID)
	if err != nil {
		return nil, err
	}
	cfg := d.Config
	return s.startDeployment(ctx, svc, "rollback", d.ID,
		deployPlan{Image: d.Image, SourceKey: d.SourceKey, Config: &cfg, Reason: "rolling back to deployment " + d.ID})
}

func (s *server) cancelDeployment(ctx context.Context, id string) error {
	d, err := s.getDeployment(ctx, id)
	if errors.Is(err, errNotFound) {
		return notFoundf("no deployment %s", id)
	}
	if err != nil {
		return err
	}
	f, ok := s.inFlight.Load(id)
	if !ok || !inProgress(d.Status) {
		return conflictf("%s is %s; only queued, building or deploying deployments can be cancelled", id, d.Status)
	}
	f.(inFlightDeploy).cancel()
	return nil
}

func (s *server) handleRollback(w http.ResponseWriter, r *http.Request) {
	d, err := s.rollback(context.WithoutCancel(r.Context()), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

func (s *server) handleCancel(w http.ResponseWriter, r *http.Request) {
	if err := s.cancelDeployment(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// handleGetDeployment includes the configuration snapshot's variable names, not values.
func (s *server) handleGetDeployment(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no deployment %s", r.PathValue("id"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// handleDeploymentLogs returns the build and deploy log from ?offset= onward. The status is
// read before the log, so once it's final the response is guaranteed to hold the whole log.
func (s *server) handleDeploymentLogs(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no deployment %s", r.PathValue("id"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	chunk, err := readFrom(s.logPath(d.ID), offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Deployment-Status", d.Status)
	w.Header().Set("X-Next-Offset", strconv.FormatInt(offset+int64(len(chunk)), 10))
	w.Write(chunk)
}

// handleRuntimeLogs streams a deployment's container output, while the container exists.
func (s *server) handleRuntimeLogs(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if err == nil && d.Container == "" {
		err = conflictf("%s never started a container", d.ID)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	streamLogs(w, r, d.Container)
}

// handleServiceLogs streams the live deployment's output, or an engine service's.
func (s *server) handleServiceLogs(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	container := svc.Container
	if !svc.engineBacked() {
		live, err := s.liveDeployment(r.Context(), svc.ID)
		if errors.Is(err, errNotFound) {
			err = conflictf("%s has no live deployment", svc.Name)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		container = live.Container
	}
	streamLogs(w, r, container)
}

// streamLogs writes a container's recent output; ?follow=1 keeps the stream open.
func streamLogs(w http.ResponseWriter, r *http.Request, container string) {
	args := []string{"logs", "--tail", "200"}
	if r.URL.Query().Get("follow") == "1" {
		args = append(args, "-f")
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	docker(r.Context(), flushWriter{w, http.NewResponseController(w)}, append(args, container)...)
}

type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	f.rc.Flush()
	return n, err
}

func readFrom(path string, offset int64) ([]byte, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}
