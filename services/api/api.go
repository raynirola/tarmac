// Shared pieces of the resource API: names and IDs, resolving the project,
// environment and service a request's path names, creating them on a first deploy,
// and the Docker names of what services run. The handlers are in api_projects.go,
// api_environments.go and api_services.go; describing a service in api_describe.go.

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

// namePattern is what project, environment and service names look like.
var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// checkName fails with a 400 error unless name is a valid name for a kind of resource.
func checkName(kind, name string) error {
	if !namePattern.MatchString(name) {
		return badRequestf("%s names are lowercase letters, digits and dashes, up to 40 characters (got %q)", kind, name)
	}
	return nil
}

// newID is a random 10-character hex ID.
func newID() string {
	b := make([]byte, 5)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// appURL is the public URL of an app's generated domain label.
func (s *server) appURL(domain string) string {
	return strings.Replace(s.appURLFormat, "%s", domain, 1)
}

// pathProject is the project the request's {project} names; a 404 error if there's none.
func (s *server) pathProject(r *http.Request) (Project, error) {
	name := r.PathValue("project")
	p, err := s.getProject(r.Context(), name)
	if errors.Is(err, errNotFound) {
		err = notFoundf("no project named %s", name)
	}
	return p, err
}

// pathEnv is the environment the request's {project} and {env} name; a 404 error if
// either doesn't exist.
func (s *server) pathEnv(r *http.Request) (Environment, error) {
	p, err := s.pathProject(r)
	if err != nil {
		return Environment{}, err
	}
	name := r.PathValue("env")
	e, err := s.getEnvironment(r.Context(), p, name)
	if errors.Is(err, errNotFound) {
		err = notFoundf("project %s has no environment named %s", p.Name, name)
	}
	return e, err
}

// pathService is the service the request's {project}, {env} and {service} name; a 404
// error if any of them doesn't exist.
func (s *server) pathService(r *http.Request) (Service, error) {
	e, err := s.pathEnv(r)
	if err != nil {
		return Service{}, err
	}
	name := r.PathValue("service")
	svc, err := s.getService(r.Context(), e, name)
	if errors.Is(err, errNotFound) {
		err = notFoundf("%s/%s has no service named %s", e.project.Name, e.Name, name)
	}
	return svc, err
}

// ensureService finds a service, creating its project, environment and the service
// itself (as typ) if they don't exist yet. Deploys use it so a first deploy just works.
func (s *server) ensureService(ctx context.Context, project, env, service, typ string) (Service, error) {
	for kind, name := range map[string]string{"project": project, "environment": env, "service": service} {
		if err := checkName(kind, name); err != nil {
			return Service{}, err
		}
	}
	p, err := s.getProject(ctx, project)
	if errors.Is(err, errNotFound) {
		// A new project's first environment is the one being deployed to.
		if p, err = s.createProject(ctx, project, env); errors.Is(err, errExists) {
			p, err = s.getProject(ctx, project)
		}
	}
	if err != nil {
		return Service{}, err
	}
	e, err := s.getEnvironment(ctx, p, env)
	if errors.Is(err, errNotFound) {
		if e, err = s.createEnvironment(ctx, p, env); errors.Is(err, errExists) {
			e, err = s.getEnvironment(ctx, p, env)
		}
	}
	if err != nil {
		return Service{}, err
	}
	svc, err := s.getService(ctx, e, service)
	if errors.Is(err, errNotFound) {
		if svc, err = s.createService(ctx, e, Service{Name: service, Type: typ}); errors.Is(err, errExists) {
			svc, err = s.getService(ctx, e, service)
		}
	}
	return svc, err
}

// Docker names use IDs, which never change, so environments can be renamed under
// running containers. Containers carry readable labels for people.

// envNetwork is the name of an environment's private network.
func envNetwork(e Environment) string { return "tarmac-" + e.ID }

// engineContainer is the name of an engine-backed service's container.
func engineContainer(svc Service) string { return "tarmac-" + svc.ID }

// engineVolume holds a database's data: tarmac-<id>-data, unless a major version upgrade
// or a failover moved it (Service.DataVolume).
func engineVolume(svc Service) string {
	if svc.DataVolume != "" {
		return svc.DataVolume
	}
	return "tarmac-" + svc.ID + "-data"
}

// appContainer is the base name of a deployment's containers; its replicas and its
// pre-deploy command are named after it.
func appContainer(svc Service, deployment string) string {
	return "tarmac-" + svc.ID + "-" + deployment
}

// imageName is the image a deployment of svc builds.
func imageName(svc Service, deployment string) string { return "tarmac/" + svc.ID + ":" + deployment }
