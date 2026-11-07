// The projects page: each project's health, traffic and latest deploy, and the newest
// deployments anywhere. (A project's own page has its 24-hour totals.)

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// homeProject is a project's card on the projects page.
type homeProject struct {
	Project          Project
	URL, URLLabel    string // the default environment's first live app
	State, StateMsg  string // ok, busy, bad or none, and why
	Requests, Errors int    // over the last 24 hours
	RequestsText     string
	ErrorText        string
	ErrorsBad        bool
	Trend            template.HTML
	Last             *Deployment   // the newest deployment of any of its services
	Icon             template.HTML // its main service's: the public app, else any
	Env, App         string        // where the main service runs, and its name
	Repo, Branch     string        // the GitHub repository it deploys from, if any
	series           []float64
}

// homeTally counts a project's services by state, for its card.
type homeTally struct{ total, running, bad, busy int }

// pageHome shows the workspace's projects, its newest deployments and the platform's
// health.
func (s *server) pageHome(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projects, err := s.listProjects(ctx)
	if err != nil {
		pageErr(w, err)
		return
	}
	rows := make([]homeProject, len(projects))
	owner := map[string]int{} // service ID → its project's row
	svcIcons := map[string]template.HTML{}
	for i, p := range projects {
		if rows[i], err = s.homeRow(ctx, p, i, owner, svcIcons); err != nil {
			pageErr(w, err)
			return
		}
	}
	s.homeTraffic(ctx, rows, owner)

	recent, err := s.collectDeployments(s.db.Query(ctx,
		`SELECT `+deploymentCols+deploymentFrom+` WHERE p.workspace_id = $1 ORDER BY d.created_at DESC LIMIT 8`, wsFrom(ctx)))
	if err != nil {
		pageErr(w, err)
		return
	}
	var topics []string
	for _, d := range recent {
		topics = append(topics, "deployment:"+d.ID)
	}

	data := map[string]any{"Title": "Projects", "Rows": rows, "Recent": recent, "Icons": svcIcons, "Topics": strings.Join(topics, " ")}
	// The platform's own health (its database, message bus, nodes and tunnel) is for
	// the people who run it, not for every workspace: others always see it as healthy.
	data["Healthy"] = true
	if s.needOperator(ctx) == nil {
		data["Checks"], data["Healthy"] = s.health(ctx)
	}
	s.render(w, r, homePage, data)
}

// homeRow is project p's card, without its traffic. It records each of p's services in
// owner (as row i) and its icon in svcIcons.
func (s *server) homeRow(ctx context.Context, p Project, i int, owner map[string]int, svcIcons map[string]template.HTML) (homeProject, error) {
	row := homeProject{Project: p, State: "none", StateMsg: "No services yet", series: make([]float64, 24)}
	var n homeTally
	for _, e := range p.Environments {
		svcs, err := s.describeAll(ctx, e)
		if err != nil {
			return row, err
		}
		for _, svc := range svcs {
			svcIcons[svc.ID] = serviceIcon(svc)
			if row.Icon == "" || (e.IsDefault && svc.Type == typeApp && svc.URL != "" && svc.Live != nil && row.URL == "") {
				row.Icon, row.Env, row.App = serviceIcon(svc), e.Name, svc.Name
				row.Repo, row.Branch = "", ""
				if svc.Repo != nil {
					row.Repo, row.Branch = svc.Repo.Repo, svc.Repo.Branch
				}
			}
			n.total++
			if svc.Live != nil || svc.Status == svcReady {
				n.running++
			}
			owner[svc.ID] = i
			switch {
			case svc.Status == svcFailed:
				n.bad++
			case inProgress(svc.Status) || svc.Status == svcProvisioning:
				n.busy++
			}
			if row.URL == "" && e.IsDefault && svc.URL != "" && svc.Live != nil {
				row.URL = svc.URL
				row.URLLabel = strings.TrimPrefix(strings.TrimPrefix(svc.URL, "https://"), "http://")
			}
			if l := svc.Latest; l != nil && (row.Last == nil || l.CreatedAt.After(row.Last.CreatedAt)) {
				row.Last = l
			}
		}
	}
	row.setState(n)
	return row, nil
}

// setState sums up the project's services on its card: failing, in progress, or how
// many are running. A project with none keeps its "none" state.
func (row *homeProject) setState(n homeTally) {
	switch {
	case n.bad > 0:
		row.State, row.StateMsg = "bad", fmt.Sprintf("%d failing", n.bad)
	case n.busy > 0:
		row.State, row.StateMsg = "busy", fmt.Sprintf("%d in progress", n.busy)
	case n.total > 0 && n.running == n.total:
		row.State, row.StateMsg = "ok", fmt.Sprintf("%d running", n.total)
	case n.total > 0 && n.running == 0:
		row.State, row.StateMsg = "none", fmt.Sprintf("%d of %d running", n.running, n.total)
	case n.total > 0:
		row.State, row.StateMsg = "ok", fmt.Sprintf("%d of %d running", n.running, n.total)
	}
}

// homeTraffic adds each card's traffic by hour over the last 24 hours, from the edge
// router's access logs; owner maps a service ID to its card in rows. Without
// ClickHouse the numbers show as dashes.
func (s *server) homeTraffic(ctx context.Context, rows []homeProject, owner map[string]int) {
	from := time.Now().UTC().Truncate(time.Hour).Add(-23 * time.Hour)
	points := make([]MetricPoint, 24)
	for i := range points {
		points[i].T = from.Add(time.Duration(i) * time.Hour).Unix()
	}
	trafficErr := s.chQuery(ctx, `SELECT service_id s, toUnixTimestamp(toStartOfHour(ts)) t, count() n, countIf(status >= 500) e
		FROM access_logs WHERE ts >= fromUnixTimestamp({from:UInt32}) GROUP BY s, t`,
		map[string]string{"from": strconv.FormatInt(from.Unix(), 10)}, func(line []byte) error {
			var v struct {
				S    string
				T    int64
				N, E int
			}
			if err := json.Unmarshal(line, &v); err != nil {
				return err
			}
			i, ok := owner[v.S]
			slot := int((v.T - from.Unix()) / 3600)
			if !ok || slot < 0 || slot > 23 {
				return nil // another workspace's service, or a partial hour
			}
			rows[i].series[slot] += float64(v.N)
			rows[i].Requests += v.N
			rows[i].Errors += v.E
			return nil
		})
	perHour := func(v float64) string { return compact(int(v)) + " requests" }
	for i := range rows {
		row := &rows[i]
		row.RequestsText, row.ErrorText = "–", "–"
		if trafficErr == nil {
			row.RequestsText, row.ErrorText = compact(row.Requests), percent(row.Errors, row.Requests)
			row.ErrorsBad = row.Errors > 0
			row.Trend = chart(chartSpec{Label: "Requests", Over: "the last 24 hours", Static: true}, points, row.series, perHour) // the card is the link
		}
	}
}
