package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

const maxUpload = 512 << 20

func newID() string {
	b := make([]byte, 5)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *server) handleCreateDeployment(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !namePattern.MatchString(name) {
		httpError(w, http.StatusBadRequest, "app names are lowercase letters, digits and dashes, up to 40 characters")
		return
	}

	id := newID()
	src := filepath.Join(s.dataDir, "builds", id)
	if err := extractTarGz(http.MaxBytesReader(w, r.Body, maxUpload), src); err != nil {
		os.RemoveAll(src)
		httpError(w, http.StatusBadRequest, "reading upload: "+err.Error())
		return
	}
	d, err := s.createDeployment(r.Context(), name, id)
	if err != nil {
		os.RemoveAll(src)
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	go s.runDeployment(d, src, "")
	writeJSON(w, http.StatusCreated, d)
}

func (s *server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.listProjects(r.Context())
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, projects)
}

func (s *server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.getProject(r.Context(), r.PathValue("name"), 20)
	if errors.Is(err, errNotFound) {
		httpError(w, http.StatusNotFound, "no app named "+r.PathValue("name"))
		return
	}
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleUpdateProject changes app settings: {"pre_deploy": "php artisan migrate --force"}.
// They apply from the next deploy.
func (s *server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !namePattern.MatchString(name) {
		writeErr(w, badRequestf("invalid app name %q", name))
		return
	}
	var req struct {
		PreDeploy *string `json:"pre_deploy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, badRequestf("invalid JSON: %v", err))
		return
	}
	if err := s.ensureProject(r.Context(), name); err != nil {
		writeErr(w, err)
		return
	}
	if req.PreDeploy != nil {
		if err := s.setPreDeploy(r.Context(), name, *req.PreDeploy); err != nil {
			writeErr(w, err)
			return
		}
	}
	p, err := s.getProject(r.Context(), name, 20)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.getProject(r.Context(), name, 1); errors.Is(err, errNotFound) {
		httpError(w, http.StatusNotFound, "no app named "+name)
		return
	}
	if err := s.destroyProject(r.Context(), name); err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleGetDeployment(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		httpError(w, http.StatusNotFound, "no such deployment")
		return
	}
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// handleDeploymentLogs returns the deploy log from ?offset= onward. The status is read
// before the log, so once it's final the response is guaranteed to hold the whole log.
func (s *server) handleDeploymentLogs(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		httpError(w, http.StatusNotFound, "no such deployment")
		return
	}
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	chunk, err := readFrom(s.logPath(d.ID), offset)
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Deployment-Status", d.Status)
	w.Header().Set("X-Next-Offset", strconv.FormatInt(offset+int64(len(chunk)), 10))
	w.Write(chunk)
}

// handleAppLogs streams the live container's output; ?follow=1 keeps the stream open.
func (s *server) handleAppLogs(w http.ResponseWriter, r *http.Request) {
	live, err := s.liveDeployment(r.Context(), r.PathValue("name"))
	if errors.Is(err, errNotFound) {
		httpError(w, http.StatusNotFound, r.PathValue("name")+" has no live deployment")
		return
	}
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	args := []string{"logs", "--tail", "200"}
	if r.URL.Query().Get("follow") == "1" {
		args = append(args, "-f")
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	docker(r.Context(), flushWriter{w, http.NewResponseController(w)}, append(args, live.Container)...)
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
