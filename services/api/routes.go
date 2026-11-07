// Routes in the NATS "routes" bucket, which the edge router watches. Keys are hostnames:
// an app's generated domain label (served as <label>.<APPS_DOMAIN>) and its custom
// domains. Values say which deployment serves them and where its replicas listen.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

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

// liveRoutes is what the routes bucket should hold: every hostname of every live app.
func (s *server) liveRoutes(ctx context.Context) (map[string][]byte, error) {
	rows, err := s.db.Query(ctx,
		`SELECT s.id, s.domain, s.sleeping, d.id, d.instances,
			ARRAY(SELECT hostname FROM domains WHERE service_id = s.id)
		 FROM deployments d JOIN services s ON s.id = d.service_id
		 WHERE d.status = 'live' AND s.type = 'app'`)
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

// customDomains lists a service's custom hostnames, sorted.
func (s *server) customDomains(ctx context.Context, serviceID string) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT hostname FROM domains WHERE service_id = $1 ORDER BY hostname`, serviceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// hostnamePattern is what a custom domain looks like: dot-separated DNS labels.
var hostnamePattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// checkHostname validates a custom domain. Names under the apps domain (e.g. shop.localhost
// locally) can't shadow a generated domain. In production, adding a domain would also
// require proving ownership via DNS; locally *.localhost resolves without any setup.
func (s *server) checkHostname(ctx context.Context, host string) (string, error) {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if len(host) > 253 || !hostnamePattern.MatchString(host) || !strings.Contains(host, ".") {
		return "", badRequestf("%q isn't a hostname like www.example.com", host)
	}
	if label, ok := strings.CutSuffix(host, "."+s.appsDomain); ok && !strings.Contains(label, ".") {
		var taken bool
		if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM services WHERE domain = $1)`, label).Scan(&taken); err != nil {
			return "", err
		}
		if taken {
			return "", conflictf("%s is already an app's generated domain", host)
		}
	}
	return host, nil
}

// handleAddDomain adds {"hostname"} to an app and routes it to the live deployment.
func (s *server) handleAddDomain(w http.ResponseWriter, r *http.Request) {
	var req struct{ Hostname string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	ctx := r.Context()
	svc, err := s.pathService(r)
	if err == nil && svc.Type != typeApp {
		err = badRequestf("%s is a %s; only apps serve HTTP on domains", svc.Name, svc.Type)
	}
	var host string
	if err == nil {
		host, err = s.checkHostname(ctx, req.Hostname)
	}
	if err == nil {
		tag, ierr := s.db.Exec(ctx, `INSERT INTO domains (hostname, service_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, host, svc.ID)
		if err = ierr; err == nil && tag.RowsAffected() == 0 {
			err = conflictf("%s is already attached to an app", host)
		}
	}
	if err == nil {
		if live, lerr := s.liveDeployment(ctx, svc.ID); lerr == nil {
			if _, perr := s.routes.Put(ctx, host, routeValue(svc, live)); perr != nil {
				slog.Error("adding a route", "host", host, "err", perr)
				err = fmt.Errorf("%s was added but couldn't be pointed at the live deployment yet; redeploy %s to retry", host, svc.Name)
			}
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"hostname": host, "url": "http://" + host, "https_url": "https://" + host})
}

// handleRemoveDomain removes a custom hostname from an app and its route.
func (s *server) handleRemoveDomain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.pathService(r)
	host := strings.ToLower(r.PathValue("hostname"))
	if err == nil {
		tag, derr := s.db.Exec(ctx, `DELETE FROM domains WHERE hostname = $1 AND service_id = $2`, host, svc.ID)
		if err = derr; err == nil && tag.RowsAffected() == 0 {
			err = notFoundf("%s isn't a domain of %s", host, svc.Name)
		}
	}
	if err == nil {
		if derr := s.routes.Delete(ctx, host); derr != nil {
			slog.Error("removing a route", "host", host, "err", derr)
			err = fmt.Errorf("%s was removed, but may keep being served for a while", host)
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
