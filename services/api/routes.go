// Routes in the NATS "routes" bucket, which the edge router watches. Keys are hostnames:
// an app's generated domain label (served as <label>.<APPS_DOMAIN>) and its verified
// custom domains (domains.go). Values say which deployment serves them and where its
// replicas listen.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
)

// route is a routes bucket value: the service and deployment that serve a hostname,
// and where its replicas listen.
type route struct {
	Service    string   `json:"service"`
	Deployment string   `json:"deployment"`
	Targets    []string `json:"targets"`
	Sleeping   bool     `json:"sleeping,omitempty"` // the edge asks for a wake-up first (sleep.go)
}

// routeValue is the route of deployment d of svc: the addresses of its replicas that
// listen on a host port.
func routeValue(svc Service, d Deployment) []byte {
	r := route{Service: svc.ID, Deployment: d.ID, Sleeping: svc.Sleeping}
	for _, in := range d.Instances {
		if in.HostPort > 0 {
			r.Targets = append(r.Targets, hostPortAddr(fleet.node(in.Node), in.HostPort)) // remote ones via the edge's SOCKS proxy
		}
	}
	b, _ := json.Marshal(r)
	return b
}

// hostnames are the route keys of an app: its generated domain and its custom domains.
func (s *server) hostnames(ctx context.Context, svc Service) ([]string, error) {
	var hosts []string
	if svc.Domain != "" {
		hosts = append(hosts, svc.Domain)
	}
	custom, err := s.customDomains(ctx, svc.ID)
	return append(hosts, custom...), err
}

// putRoutes points every hostname of svc at deployment d.
func (s *server) putRoutes(ctx context.Context, svc Service, d Deployment) error {
	hosts, err := s.hostnames(ctx, svc)
	if err != nil {
		return err
	}
	value := routeValue(svc, d)
	for _, h := range hosts {
		if _, err := s.routes.Put(ctx, h, value); err != nil {
			slog.Error("updating a route", "host", h, "err", err)
			return fmt.Errorf("couldn't point %s at the new deployment; try again in a few minutes", h)
		}
	}
	return nil
}

// deleteRoutes removes every hostname of svc from the routes bucket.
func (s *server) deleteRoutes(ctx context.Context, svc Service) error {
	hosts, err := s.hostnames(ctx, svc)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		if err := s.routes.Delete(ctx, h); err != nil {
			return err
		}
	}
	return nil
}

// liveRoutes is what the routes bucket should hold: every hostname of every live app
// outside suspended workspaces.
func (s *server) liveRoutes(ctx context.Context) (map[string][]byte, error) {
	rows, err := s.db.Query(ctx,
		`SELECT s.id, s.domain, s.sleeping, d.id, d.instances,
			ARRAY(SELECT hostname FROM domains WHERE service_id = s.id AND verified_at IS NOT NULL)
		 FROM deployments d JOIN services s ON s.id = d.service_id
		 WHERE d.status = 'live' AND s.type = 'app' AND `+activeServiceSQL)
	if err != nil {
		return nil, err
	}
	routes := map[string][]byte{}
	var svc Service
	var d Deployment
	var domain *string
	var custom []string
	_, err = pgx.ForEachRow(rows, []any{&svc.ID, &domain, &svc.Sleeping, &d.ID, &d.Instances, &custom}, func() error {
		value := routeValue(svc, d)
		if domain != nil {
			routes[*domain] = value
		}
		for _, h := range custom {
			routes[h] = value
		}
		return nil
	})
	return routes, err
}
