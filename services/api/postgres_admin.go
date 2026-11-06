// The API and dashboard actions for managing a Postgres database: listing, installing
// and uninstalling extensions, and vacuuming. The work is in postgres_stats.go.

package main

import (
	"context"
	"net/http"
)

// handleListExtensions lists the extensions the database's image ships.
func (s *server) handleListExtensions(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathPostgres(r)
	var exts []PGExtension
	if err == nil {
		exts, err = s.postgresExtensions(r.Context(), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, exts)
}

// handleSetExtension installs (PUT) or uninstalls (DELETE) /extensions/{name}.
func (s *server) handleSetExtension(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathPostgres(r)
	if err == nil {
		auditNote(r.Context(), "extension", r.PathValue("name"))
		err = s.setExtension(r.Context(), svc, r.PathValue("name"), r.Method == http.MethodPut)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleVacuum takes {"table"?}; without one, it vacuums the whole database.
func (s *server) handleVacuum(w http.ResponseWriter, r *http.Request) {
	var req struct{ Table string }
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
	}
	svc, err := s.pathPostgres(r)
	if err == nil {
		err = s.vacuum(context.WithoutCancel(r.Context()), svc, req.Table)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// actionVacuum is the dashboard's vacuum button, for the form's table or the whole
// database.
func (s *server) actionVacuum(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathPostgres(r)
	table := r.FormValue("table")
	if err == nil {
		err = s.vacuum(context.WithoutCancel(r.Context()), svc, table)
	}
	what := "the database"
	if table != "" {
		what = table
	}
	done(w, r, pathURL(r)+"#stats", err, "Vacuumed "+what+".")
}

// actionExtension is the dashboard's install button, or its uninstall one when the form
// says remove.
func (s *server) actionExtension(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathPostgres(r)
	name, install := r.FormValue("name"), r.FormValue("remove") == ""
	if err == nil {
		err = s.setExtension(r.Context(), svc, name, install)
	}
	msg := "Installed " + name + "."
	if !install {
		msg = "Uninstalled " + name + "."
	}
	done(w, r, pathURL(r)+"#extensions", err, msg)
}
