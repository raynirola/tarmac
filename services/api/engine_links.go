// Links between apps or workers and the databases they use: making and removing them
// (each redeploys the app with the database's variables, or without them), and
// redeploying a database's linked services when what they're given changes.

package main

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

// envPrefixPattern is what a link's variable prefix may be, e.g. CACHE.
var envPrefixPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,30}$`)

// handleLink links {"target", "prefix"?} to the service and redeploys it.
func (s *server) handleLink(w http.ResponseWriter, r *http.Request) {
	var req struct{ Target, Prefix string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	target, err := s.getService(ctx, svc.env, req.Target)
	if errors.Is(err, errNotFound) {
		err = notFoundf("%s/%s has no service named %s", svc.env.project.Name, svc.env.Name, req.Target)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	d, err := s.linkServices(ctx, svc, target, req.Prefix)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"deployment": d})
}

// linkServices records the link and redeploys svc if target is ready. It refuses links
// whose variables would collide with another link's; a prefix avoids that.
func (s *server) linkServices(ctx context.Context, svc, target Service, prefix string) (*Deployment, error) {
	switch {
	case svc.engineBacked():
		return nil, badRequestf("%s is a %s; only apps and workers can be linked to other services", svc.Name, svc.Type)
	case !target.engineBacked():
		return nil, badRequestf("%s is an %s; link databases and caches. Apps reach each other at <name>:%d on the private network", target.Name, target.Type, appPort)
	case prefix != "" && !envPrefixPattern.MatchString(prefix):
		return nil, badRequestf("prefixes are uppercase letters, digits and _, e.g. CACHE")
	}
	existing, err := s.links(ctx, svc)
	if err != nil {
		return nil, err
	}
	newKeys := linkEnv(target, prefix)
	for _, l := range existing {
		for k := range linkEnv(l.target, l.Prefix) {
			if _, clash := newKeys[k]; clash && l.Target != target.Name {
				return nil, conflictf("%s already gets %s from %s; link with a prefix (e.g. --prefix %s) to keep both",
					svc.Name, k, l.Target, strings.ToUpper(strings.ReplaceAll(target.Name, "-", "_")))
			}
		}
	}
	if err := s.insertLink(ctx, svc.ID, target.ID, prefix); errors.Is(err, errExists) {
		return nil, conflictf("%s is already linked to %s", svc.Name, target.Name)
	} else if err != nil {
		return nil, err
	}
	if target.Status != svcReady {
		return nil, nil
	}
	return s.release(ctx, svc, "linked "+target.Name)
}

// handleUnlink removes the link from the service to {target} and redeploys it without
// the target's variables.
func (s *server) handleUnlink(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	name := r.PathValue("target")
	target, err := s.getService(ctx, svc.env, name)
	if err == nil {
		err = s.deleteLink(ctx, svc.ID, target.ID)
	}
	if errors.Is(err, errNotFound) {
		err = notFoundf("%s isn't linked to %s", svc.Name, name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	d, err := s.release(ctx, svc, "unlinked "+name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": d})
}

// releaseLinkedToEngine redeploys every service linked to the database svc, saying
// reason, so they get its changed variables. It stops at the first failure.
func (s *server) releaseLinkedToEngine(ctx context.Context, svc Service, reason string) error {
	users, err := s.linkedBy(ctx, svc.ID)
	if err != nil {
		return err
	}
	for _, u := range users {
		u.env = svc.env
		if _, err := s.release(ctx, u, reason); err != nil {
			return err
		}
	}
	return nil
}
