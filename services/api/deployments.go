// The deployments API: uploading source to build and deploy, redeploying, rolling back
// and cancelling, and reading a deployment's build log and its containers' output. The
// pipeline a deployment runs through starts in deploy_pipeline.go.

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// maxUpload caps an uploaded source archive, and a commit's tarball from GitHub.
const maxUpload = 512 << 20

// handleUpload builds and deploys an uploaded source tarball. With ?create=1 it creates
// the project, environment and service (as ?type=, default app) if they don't exist.
func (s *server) handleUpload(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	svc, err := s.pathOrNewService(r, "deploys can create apps and workers; create scheduled jobs first with `tarmac service create <name> --cron \"<schedule>\"`")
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
		writeErr(w, badRequestf("reading upload: %s", strings.ReplaceAll(err.Error(), archive.Name(), "the upload")))
		return
	}
	d, err := s.deployArchive(ctx, svc, archive.Name(), "")
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// pathOrNewService is the service in the request's path. With ?create=1 it first
// creates the project, environment and service (as ?type=, default app) if they don't
// exist; only apps and workers are created this way, and asking for another type fails
// with a bad request saying refusal.
func (s *server) pathOrNewService(r *http.Request, refusal string) (Service, error) {
	if r.URL.Query().Get("create") != "1" {
		return s.pathService(r)
	}
	typ := r.URL.Query().Get("type")
	if typ == "" {
		typ = typeApp
	}
	if typ != typeApp && typ != typeWorker {
		return Service{}, badRequestf("%s", refusal)
	}
	return s.ensureService(context.WithoutCancel(r.Context()), r.PathValue("project"), r.PathValue("env"), r.PathValue("service"), typ)
}

// deployArchive builds and deploys a source tarball. It keeps the archive, so the
// deployment can be rebuilt or promoted later, then unpacks it to build.
func (s *server) deployArchive(ctx context.Context, svc Service, archive, reason string) (*Deployment, error) {
	src := filepath.Join(s.dataDir, "builds", newID())
	if err := extractArchive(archive, src); err != nil {
		os.RemoveAll(src)
		msg := strings.ReplaceAll(strings.ReplaceAll(err.Error(), src+"/", ""), archive, "the upload")
		return nil, badRequestf("reading upload: %s", strings.ReplaceAll(msg, src, "the upload"))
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

// handleListDeployments lists the service's latest 50 deployments.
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

// handleRedeploy runs the service's live image again with its current configuration.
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
	if err := checkServiceImage(svc, d.Image); err != nil {
		return nil, conflictf("%s's image can't be deployed again: %v", id, err)
	}
	cfg := d.Config
	return s.startDeployment(ctx, svc, "rollback", d.ID,
		deployPlan{Image: d.Image, SourceKey: d.SourceKey, Config: &cfg, Reason: "rolling back to deployment " + d.ID})
}

// cancelDeployment cancels a deployment running in this process. Its pipeline records
// it as cancelled once it stops; this doesn't wait for that.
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

// handleRollback rolls back to the deployment in the path.
func (s *server) handleRollback(w http.ResponseWriter, r *http.Request) {
	d, err := s.rollback(context.WithoutCancel(r.Context()), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// handleCancel cancels the deployment in the path; 202 once it's asked to stop.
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

// handleDeploymentLogs returns a page of the build and deploy log (requestedLogPage),
// with internal detail hidden as everywhere else. The status is read before the log, so
// once it's final, the pages up to the last (without X-More-Log) hold the whole log.
func (s *server) handleDeploymentLogs(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no deployment %s", r.PathValue("id"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	page, err := requestedLogPage(r, s.deployLogPath(d.ID))
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("X-Deployment-Status", d.Status)
	writeLogPage(w, page, redactLog)
}

// handleRuntimeLogs streams a deployment's container output, while the container exists.
func (s *server) handleRuntimeLogs(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if err == nil && d.Container == "" {
		err = conflictf("%s never started, so it has no output", d.ID)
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

// streamLogs writes a container's last ?tail= lines (default 200, at most
// maxRuntimeTail), up to logPageBytes, ending with a note when that cut them short;
// ?follow=1 keeps the stream open instead, and each user may keep only a few open at
// once.
func streamLogs(w http.ResponseWriter, r *http.Request, container string) {
	tail, follow := runtimeTail(r), r.URL.Query().Get("follow") == "1"
	var out io.Writer = flushWriter{w, http.NewResponseController(w)}
	var capped *cappedWriter
	if follow {
		p, _ := principalFrom(r.Context())
		release, ok := logFollowers.take(p.User.ID)
		if !ok {
			writeErr(w, errTooManyFollows)
			return
		}
		defer release()
	} else {
		capped = &cappedWriter{w: out, left: logPageBytes}
		out = capped
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	runner.Logs(r.Context(), container, tail, follow, out)
	if capped != nil && capped.cut {
		io.WriteString(w, cutNote)
	}
}

// flushWriter flushes an HTTP response after every write, for streaming logs.
type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

// Write writes p to the response and flushes it.
func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	f.rc.Flush()
	return n, err
}

// readFrom reads the file at path from offset to its end. A file that doesn't exist
// (yet) reads as empty.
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
