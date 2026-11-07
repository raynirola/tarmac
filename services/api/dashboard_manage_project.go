// Dashboard forms for projects, environments and the workspace: create, rename,
// change settings and delete. They run the JSON API's handlers through viaAPI
// (dashboard_manage.go).

package main

import (
	"net/http"
	"strings"
)

// actionCreateProject creates a project with its first environment and shows it.
func (s *server) actionCreateProject(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	var p Project
	err := s.viaAPI(r, s.handleCreateProject, map[string]string{"name": name, "environment": strings.TrimSpace(r.FormValue("environment"))}, &p)
	if err != nil {
		done(w, r, "/", err, "")
		return
	}
	to := "/p/" + name // straight to its first environment, to add resources and deploy
	if len(p.Environments) > 0 {
		to = envURL(name, p.Environments[0].Name)
	}
	done(w, r, to, nil, name+" was created.")
}

// actionDeleteProject deletes a project and everything in it, once the form's confirm
// field repeats its name.
func (s *server) actionDeleteProject(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("project")
	var err error
	if strings.TrimSpace(r.FormValue("confirm")) != name {
		err = badRequestf("type the project's name, %s, to delete it", name)
	} else {
		err = s.viaAPI(r, s.handleDeleteProject, nil, nil)
	}
	if err != nil {
		done(w, r, backTo(r, "/p/"+name), err, "")
		return
	}
	done(w, r, "/", nil, "Deleted "+name+" and everything in it.")
}

// actionRenameProject renames a project and returns to its settings under the new name.
func (s *server) actionRenameProject(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if err := s.viaAPI(r, s.handleUpdateProject, map[string]string{"name": name}, nil); err != nil {
		done(w, r, "/p/"+r.PathValue("project")+"#config", err, "")
		return
	}
	done(w, r, "/p/"+name+"#config", nil, "Renamed. Its apps' URLs follow.")
}

// actionCreateEnvironment creates an environment, empty or cloned from the form's
// "from" environment, and shows it.
func (s *server) actionCreateEnvironment(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	body := map[string]any{"name": strings.TrimSpace(r.FormValue("name")), "from": r.FormValue("from"),
		"ttl": strings.TrimSpace(r.FormValue("ttl")), "default": r.FormValue("default") != ""}
	var e Environment
	if err := s.viaAPI(r, s.handleCreateEnvironment, body, &e); err != nil {
		done(w, r, backTo(r, "/p/"+project), err, "")
		return
	}
	msg := "Created " + e.Name + "."
	if from := r.FormValue("from"); from != "" {
		msg = "Cloned " + from + " into " + e.Name + ": services, variables and links, with fresh databases. Deploy its apps to start them."
	}
	done(w, r, envURL(project, e.Name), nil, msg)
}

// actionUpdateEnvironment changes whichever of name, default, ttl and protected the form sends.
func (s *server) actionUpdateEnvironment(w http.ResponseWriter, r *http.Request) {
	parseForm(r)
	body := map[string]any{}
	if r.PostForm.Has("name") {
		body["name"] = strings.TrimSpace(r.PostFormValue("name"))
	}
	if r.PostForm.Has("default") {
		body["default"] = true
	}
	if r.PostForm.Has("ttl") {
		body["ttl"] = strings.TrimSpace(r.PostFormValue("ttl"))
	}
	if r.PostForm.Has("protected") {
		body["protected"] = r.PostFormValue("protected") == "1"
	}
	var e Environment
	if err := s.viaAPI(r, s.handleUpdateEnvironment, body, &e); err != nil {
		done(w, r, pathURL(r), err, "")
		return
	}
	done(w, r, backTo(r, envURL(r.PathValue("project"), e.Name)), nil, "Saved.")
}

// actionDeleteEnvironment deletes an environment and everything in it. With project=1,
// the form has opted in to deleting the whole project, for its only environment.
func (s *server) actionDeleteEnvironment(w http.ResponseWriter, r *http.Request) {
	project, env := r.PathValue("project"), r.PathValue("env")
	if r.FormValue("project") == "1" { // opted in, deleting the project's only environment
		if err := s.viaAPI(r, s.handleDeleteProject, nil, nil); err != nil {
			done(w, r, envURL(project, env), err, "")
			return
		}
		done(w, r, "/", nil, "Deleted "+project+" and everything in it.")
		return
	}
	if err := s.viaAPI(r, s.handleDeleteEnvironment, nil, nil); err != nil {
		done(w, r, envURL(project, env), err, "")
		return
	}
	done(w, r, "/p/"+project, nil, "Deleted "+env+" and everything in it.")
}

// actionRenameWorkspace renames the workspace.
func (s *server) actionRenameWorkspace(w http.ResponseWriter, r *http.Request) {
	err := s.viaAPI(r, s.handleUpdateWorkspace, map[string]string{"name": r.FormValue("name")}, nil)
	done(w, r, "/workspace", err, "Renamed.")
}
