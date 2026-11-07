// The projects API: listing, creating, renaming and deleting projects. Their
// environments are in api_environments.go.

package main

import (
	"context"
	"errors"
	"net/http"
)

// handleListProjects lists the workspace's projects with their environments.
func (s *server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.listProjects(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	ps := make([]*Project, len(projects))
	for i := range projects {
		ps[i] = &projects[i]
	}
	s.hideProjectClusters(r.Context(), ps...)
	writeJSON(w, http.StatusOK, projects)
}

// handleCreateProject creates {"name", "environment"?}: a project with its first,
// default environment (production unless named).
func (s *server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name, Environment string } // environment: the first one's name
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := checkName("project", req.Name); err != nil {
		writeErr(w, err)
		return
	}
	if req.Environment == "" {
		req.Environment = defaultEnvName
	}
	if err := checkName("environment", req.Environment); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.createProject(r.Context(), req.Name, req.Environment)
	if errors.Is(err, errExists) {
		err = conflictf("a project named %s already exists", req.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.hideProjectClusters(r.Context(), &p)
	writeJSON(w, http.StatusCreated, p)
}

// handleGetProject returns a project with its environments and their services.
func (s *server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.pathProject(r)
	if err == nil {
		for i := range p.Environments {
			if p.Environments[i].Services, err = s.describeAll(r.Context(), p.Environments[i]); err != nil {
				break
			}
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.hideProjectClusters(r.Context(), &p)
	writeJSON(w, http.StatusOK, p)
}

// handleUpdateProject takes {"name"}. Its apps' domains follow (web-shop.localhost becomes
// web-store.localhost); TARMAC_PROJECT changes on each service's next deploy.
func (s *server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.pathProject(r)
	if err == nil && req.Name != p.Name {
		p, err = s.renameProjectTo(context.WithoutCancel(r.Context()), p, req.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.hideProjectClusters(r.Context(), &p)
	writeJSON(w, http.StatusOK, p)
}

// renameProjectTo renames p and moves its apps' domains to the new name. It returns the
// renamed project; a name that's taken is a 409 error.
func (s *server) renameProjectTo(ctx context.Context, p Project, name string) (Project, error) {
	if err := checkName("project", name); err != nil {
		return p, err
	}
	if err := s.renameProject(ctx, p.ID, name); errors.Is(err, errExists) {
		return p, conflictf("there's already a project named %s", name)
	} else if err != nil {
		return p, err
	}
	p, err := s.getProject(ctx, name)
	if err != nil {
		return p, err
	}
	for _, e := range p.Environments {
		if err := s.refreshDomains(ctx, e); err != nil {
			return p, err
		}
	}
	return p, nil
}

// handleDeleteProject deletes a project and everything in it. It needs an admin, and
// is refused if any of its environments is protected.
func (s *server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleAdmin); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.pathProject(r)
	if err == nil {
		err = s.deleteProject(context.WithoutCancel(r.Context()), p)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteProject tears down every environment of p, then deletes it. Nothing is torn
// down if any environment is protected.
func (s *server) deleteProject(ctx context.Context, p Project) error {
	for _, e := range p.Environments {
		if err := refuseIfProtected(e, "delete the project"); err != nil {
			return err
		}
	}
	for _, e := range p.Environments {
		if err := s.teardownEnvironment(ctx, e); err != nil {
			return err
		}
	}
	return s.deleteProjectRow(ctx, p.ID)
}
