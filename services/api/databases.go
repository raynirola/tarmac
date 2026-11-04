package main

// Database provisioning and attachments. Nothing here knows about a specific
// database type: everything type-specific comes from the engines package.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"neocloud/api/engines"
)

const (
	dbHostPortMin  = 30000
	dbHostPortMax  = 39999
	dbReadyTimeout = 2 * time.Minute
)

var envPrefixPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,30}$`)

func dbContainer(name string) string { return "neo-db-" + name }
func dbVolume(name string) string    { return "neo-db-" + name + "-data" }

// describeDatabase fills in the fields derived from the engine.
func describeDatabase(d Database, withURL bool) Database {
	e, ok := engines.Get(d.Engine)
	if !ok {
		return d
	}
	d.InternalHost = d.Name
	d.InternalPort = e.Container(d.Version, d.Credentials).Port
	d.EnvKeys = slices.Sorted(maps.Keys(e.AppEnv(d.Credentials, d.InternalHost, d.InternalPort)))
	if withURL && d.HostPort > 0 {
		d.URL = e.URL(d.Credentials, "127.0.0.1", d.HostPort)
	}
	return d
}

func (s *server) handleDatabaseTypes(w http.ResponseWriter, r *http.Request) {
	type engineInfo struct {
		Type     string   `json:"type"`
		Name     string   `json:"name"`
		Versions []string `json:"versions"`
	}
	var types []engineInfo
	for _, e := range engines.All() {
		types = append(types, engineInfo{e.Type(), e.Name(), e.Versions()})
	}
	writeJSON(w, http.StatusOK, types)
}

func (s *server) handleListDatabases(w http.ResponseWriter, r *http.Request) {
	dbs, err := s.listDatabases(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	for i := range dbs {
		dbs[i] = describeDatabase(dbs[i], false)
	}
	writeJSON(w, http.StatusOK, dbs)
}

func (s *server) handleGetDatabase(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDatabase(r.Context(), r.PathValue("name"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no database named %s", r.PathValue("name"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, describeDatabase(d, true))
}

// handleCreateDatabase provisions {"type", "name"?, "version"?, "attach"?, "prefix"?}.
func (s *server) handleCreateDatabase(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		Version string `json:"version"`
		Attach  string `json:"attach"`
		Prefix  string `json:"prefix"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, badRequestf("invalid JSON: %v", err))
		return
	}
	e, ok := engines.Get(req.Type)
	if !ok {
		writeErr(w, badRequestf("unknown database type %q; available: %s", req.Type, strings.Join(engines.Types(), ", ")))
		return
	}
	if req.Version == "" {
		req.Version = e.Versions()[0]
	} else if !slices.Contains(e.Versions(), req.Version) {
		writeErr(w, badRequestf("%s versions: %s", e.Type(), strings.Join(e.Versions(), ", ")))
		return
	}
	if req.Name == "" {
		if req.Attach != "" {
			req.Name = req.Attach + "-" + e.Type()
		} else {
			req.Name = e.Type() + "-" + newID()[:4]
		}
	}
	if !namePattern.MatchString(req.Name) {
		writeErr(w, badRequestf("database names are lowercase letters, digits and dashes, up to 40 characters"))
		return
	}

	ctx := context.WithoutCancel(r.Context())
	d := Database{Name: req.Name, Engine: e.Type(), Version: req.Version, Status: dbProvisioning, Credentials: e.NewCredentials(req.Name)}
	if err := s.createDatabase(ctx, d); errors.Is(err, errExists) {
		writeErr(w, conflictf("a database named %s already exists", d.Name))
		return
	} else if err != nil {
		writeErr(w, err)
		return
	}
	if req.Attach != "" {
		// The database isn't ready yet, so this only records the attachment;
		// provisionDatabase connects and redeploys the app once it is.
		if _, err := s.attachDatabase(ctx, req.Attach, d.Name, req.Prefix); err != nil {
			s.deleteDatabase(ctx, d.Name)
			writeErr(w, err)
			return
		}
	}
	go s.provisionDatabase(d.Name)

	d, err := s.getDatabase(ctx, d.Name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, describeDatabase(d, false))
}

func (s *server) handleDeleteDatabase(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	d, err := s.getDatabase(ctx, r.PathValue("name"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no database named %s", r.PathValue("name"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if len(d.AttachedTo) > 0 {
		writeErr(w, conflictf("%s is attached to %s; detach it first", d.Name, strings.Join(d.AttachedTo, ", ")))
		return
	}
	if d.Status == dbProvisioning {
		writeErr(w, conflictf("%s is still provisioning; try again once it's ready", d.Name))
		return
	}
	docker(ctx, io.Discard, "rm", "-f", dbContainer(d.Name))
	docker(ctx, io.Discard, "volume", "rm", dbVolume(d.Name))
	if err := s.deleteDatabase(ctx, d.Name); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAttach attaches {"database", "prefix"?} to an app and redeploys it.
func (s *server) handleAttach(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Database string `json:"database"`
		Prefix   string `json:"prefix"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, badRequestf("invalid JSON: %v", err))
		return
	}
	d, err := s.attachDatabase(context.WithoutCancel(r.Context()), r.PathValue("name"), req.Database, req.Prefix)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"deployment": d})
}

func (s *server) handleDetach(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	project, dbName := r.PathValue("name"), r.PathValue("database")
	d, err := s.getDatabase(ctx, dbName)
	if errors.Is(err, errNotFound) {
		err = notFoundf("no database named %s", dbName)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := s.deleteAttachment(ctx, project, dbName); errors.Is(err, errNotFound) {
		writeErr(w, notFoundf("%s isn't attached to %s", dbName, project))
		return
	} else if err != nil {
		writeErr(w, err)
		return
	}
	dep, err := s.release(ctx, project, "detached database "+dbName)
	if err != nil {
		writeErr(w, err)
		return
	}
	// The redeploy starts containers without the variables; cut network access too.
	// Already-running containers lose it now, which is the point of detaching.
	if d.Container != "" {
		docker(ctx, io.Discard, "network", "disconnect", appNetwork(project), d.Container)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": dep})
}

// attachDatabase records the attachment, connects the database to the app's network
// and redeploys the app if the database is ready. It refuses attachments whose
// variables would collide with another attached database's; a prefix avoids that.
func (s *server) attachDatabase(ctx context.Context, project, dbName, prefix string) (*Deployment, error) {
	if !namePattern.MatchString(project) {
		return nil, badRequestf("invalid app name %q", project)
	}
	if prefix != "" && !envPrefixPattern.MatchString(prefix) {
		return nil, badRequestf("prefixes are uppercase letters, digits and _, e.g. CACHE")
	}
	d, err := s.getDatabase(ctx, dbName)
	if errors.Is(err, errNotFound) {
		return nil, notFoundf("no database named %s", dbName)
	}
	if err != nil {
		return nil, err
	}

	existing, err := s.attachments(ctx, project)
	if err != nil {
		return nil, err
	}
	newKeys := attachmentEnv(d, prefix)
	for _, a := range existing {
		for k := range attachmentEnv(a.db, a.Prefix) {
			if _, clash := newKeys[k]; clash && a.Database != dbName {
				return nil, conflictf("%s already gets %s from %s; attach with a prefix (e.g. --prefix %s) to keep both",
					project, k, a.Database, strings.ToUpper(strings.ReplaceAll(d.Engine, "-", "_")))
			}
		}
	}

	if err := s.ensureProject(ctx, project); err != nil {
		return nil, err
	}
	if err := s.insertAttachment(ctx, project, dbName, prefix); errors.Is(err, errExists) {
		return nil, conflictf("%s is already attached to %s", dbName, project)
	} else if err != nil {
		return nil, err
	}
	if d.Status != dbReady {
		return nil, nil
	}
	if err := s.connectDatabase(ctx, project, d); err != nil {
		return nil, err
	}
	return s.release(ctx, project, "attached database "+dbName)
}

// connectDatabase puts the database on the app's private network under its own name.
func (s *server) connectDatabase(ctx context.Context, project string, d Database) error {
	if err := ensureNetwork(ctx, appNetwork(project)); err != nil {
		return err
	}
	_, err := dockerOutput(ctx, "network", "connect", "--alias", d.Name, appNetwork(project), d.Container)
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("connecting %s to %s: %w", d.Name, project, err)
	}
	return nil
}

// provisionDatabase starts a new database, then connects and redeploys the apps
// it was attached to while it was starting. It runs in the background.
func (s *server) provisionDatabase(name string) {
	ctx := context.Background()
	d, err := s.getDatabase(ctx, name)
	if err == nil {
		err = s.startDatabase(ctx, d)
	}
	if err != nil {
		slog.Error("provisioning database", "name", name, "err", err)
		docker(ctx, io.Discard, "rm", "-f", dbContainer(name))
		s.setDatabaseStatus(ctx, name, dbFailed, err.Error())
		return
	}
	// Redeploy attached apps before reporting ready, so a client that sees "ready" also
	// sees their redeploys. Check again afterwards for apps attached in between; any
	// attached after that see "ready" and redeploy themselves.
	handled := map[string]bool{}
	connectAttached := func() {
		d, err := s.getDatabase(ctx, name)
		if err != nil {
			slog.Error("reloading database", "name", name, "err", err)
			return
		}
		for _, project := range d.AttachedTo {
			if handled[project] {
				continue
			}
			handled[project] = true
			if err := s.connectDatabase(ctx, project, d); err != nil {
				slog.Error("connecting database", "name", name, "app", project, "err", err)
				continue
			}
			if _, err := s.release(ctx, project, "database "+name+" is ready"); err != nil {
				slog.Error("redeploying after attach", "app", project, "err", err)
			}
		}
	}
	connectAttached()
	if err := s.setDatabaseStatus(ctx, name, dbReady, ""); err != nil {
		slog.Error("marking database ready", "name", name, "err", err)
		return
	}
	slog.Info("database ready", "name", name, "type", d.Engine)
	connectAttached()
}

func (s *server) startDatabase(ctx context.Context, d Database) error {
	e, ok := engines.Get(d.Engine)
	if !ok {
		return fmt.Errorf("unknown database type %q", d.Engine)
	}
	spec := e.Container(d.Version, d.Credentials)
	used, err := s.usedDatabasePorts(ctx)
	if err != nil {
		return err
	}
	envFile, cleanup, err := writeEnvFile(spec.Env)
	if err != nil {
		return err
	}
	defer cleanup()

	container := dbContainer(d.Name)
	runErr := errors.New("no free host port")
	for range 5 {
		port := dbHostPortMin + rand.IntN(dbHostPortMax-dbHostPortMin+1)
		if used[port] {
			continue
		}
		args := []string{"run", "-d", "--name", container, "--restart", "unless-stopped",
			"--label", "neo.database=" + d.Name, "--label", "neo.engine=" + d.Engine,
			"--env-file", envFile, "-v", dbVolume(d.Name) + ":" + spec.DataDir,
			"-p", fmt.Sprintf("%d:%d", port, spec.Port), spec.Image}
		var out bytes.Buffer
		if runErr = docker(ctx, &out, append(args, spec.Args...)...); runErr == nil {
			if err := s.setDatabaseContainer(ctx, d.Name, container, port); err != nil {
				return err
			}
			return waitDatabaseReady(ctx, container, e.ReadyCheck(d.Credentials))
		}
		runErr = fmt.Errorf("%w: %s", runErr, bytes.TrimSpace(out.Bytes()))
		docker(ctx, io.Discard, "rm", "-f", container)
	}
	return fmt.Errorf("starting container: %w", runErr)
}

func waitDatabaseReady(ctx context.Context, container string, check []string) error {
	deadline := time.Now().Add(dbReadyTimeout)
	for time.Now().Before(deadline) {
		if docker(ctx, io.Discard, append([]string{"exec", container}, check...)...) == nil {
			return nil
		}
		state, err := dockerOutput(ctx, "inspect", "-f", "{{.State.Status}}", container)
		if err != nil {
			return err
		}
		if state == "exited" || state == "dead" {
			logs, _ := dockerOutput(ctx, "logs", "--tail", "20", container)
			return fmt.Errorf("database exited during startup: %s", logs)
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("database not ready after %s", dbReadyTimeout)
}
