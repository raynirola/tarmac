// Reading network logs and metrics, and alerting on them.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// RequestLog is one request through the edge router.
type RequestLog struct {
	TS         string  `json:"ts"`
	Deployment string  `json:"deployment_id"`
	Host       string  `json:"host"`
	Method     string  `json:"method"`
	Path       string  `json:"path"`
	Status     int     `json:"status"`
	DurationMS float64 `json:"duration_ms"`
	Bytes      uint64  `json:"bytes"`
	ClientIP   string  `json:"client_ip"`
	Upstream   string  `json:"upstream"`
	TLS        bool    `json:"tls"`
}

// requestLogs are a service's (or one deployment's) last limit requests, newest first.
func (s *server) requestLogs(ctx context.Context, serviceID, deploymentID string, limit int) ([]RequestLog, error) {
	query := `SELECT toString(ts) ts, deployment_id, host, method, path, status, duration_ms, bytes, client_ip, upstream, tls
		FROM access_logs WHERE service_id = {svc:String}`
	params := map[string]string{"svc": serviceID, "limit": strconv.Itoa(limit)}
	if deploymentID != "" {
		query += ` AND deployment_id = {dep:String}`
		params["dep"] = deploymentID
	}
	logs := []RequestLog{}
	err := s.chQuery(ctx, query+` ORDER BY ts DESC LIMIT {limit:UInt32}`, params, func(line []byte) error {
		var l RequestLog
		err := json.Unmarshal(line, &l)
		l.Upstream = "" // the address inside tarmac the request went to: not the user's to see
		logs = append(logs, l)
		return err
	})
	return logs, err
}

// MetricPoint is one minute of a service's metrics, summed across its containers.
type MetricPoint struct {
	T        int64   `json:"t"` // unix seconds, start of the minute
	CPU      float64 `json:"cpu_pct"`
	MemoryMB float64 `json:"memory_mb"`
	Requests int     `json:"requests"`
	Errors   int     `json:"errors"` // 5xx responses
	P95MS    float64 `json:"p95_ms"`
	Sampled  bool    `json:"-"` // a container reported CPU and memory in this step
}

// metricSeries returns one point per step over the last span, gaps filled with zeros.
// CPU and memory are averages over each step; requests and errors are totals.
func (s *server) metricSeries(ctx context.Context, serviceID string, span, step time.Duration) ([]MetricPoint, error) {
	return s.metricSeriesFor(ctx, []string{serviceID}, span, step)
}

// metricSeriesFor adds up several services, e.g. a project's: CPU and memory summed over
// every container, requests and errors counted together, p95 over all their requests.
func (s *server) metricSeriesFor(ctx context.Context, serviceIDs []string, span, step time.Duration) ([]MetricPoint, error) {
	n := int(span / step)
	end := time.Now().UTC().Truncate(step)
	start := end.Add(-time.Duration(n-1) * step)
	quoted := make([]string, len(serviceIDs))
	for i, id := range serviceIDs {
		quoted[i] = "'" + strings.ReplaceAll(id, "'", "") + "'" // svc_<hex>
	}
	params := map[string]string{"svcs": "[" + strings.Join(quoted, ",") + "]", "step": strconv.Itoa(int(step.Seconds())), "from": strconv.FormatInt(start.Unix(), 10)}
	byMinute := map[int64]*MetricPoint{}
	points := make([]MetricPoint, n)
	for i := range points {
		points[i].T = start.Add(time.Duration(i) * step).Unix()
		byMinute[points[i].T] = &points[i]
	}
	err := s.chQuery(ctx, `SELECT toUnixTimestamp(t) t, sum(c) cpu, sum(m) / 1048576 mem FROM (
			SELECT toStartOfInterval(ts, INTERVAL {step:UInt32} SECOND) t, container, avg(cpu_pct) c, avg(mem_bytes) m FROM metrics
			WHERE service_id IN {svcs:Array(String)} AND ts >= fromUnixTimestamp({from:UInt32}) GROUP BY t, container
		) GROUP BY t`, params, func(line []byte) error {
		var r struct {
			T   int64   `json:"t"`
			CPU float64 `json:"cpu"`
			Mem float64 `json:"mem"`
		}
		if err := json.Unmarshal(line, &r); err != nil {
			return err
		}
		if p := byMinute[r.T]; p != nil {
			p.CPU, p.MemoryMB, p.Sampled = r.CPU, r.Mem, true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = s.chQuery(ctx, `SELECT toUnixTimestamp(toStartOfInterval(ts, INTERVAL {step:UInt32} SECOND)) t, count() requests,
			countIf(status >= 500) errors, quantile(0.95)(duration_ms) p95 FROM access_logs
		WHERE service_id IN {svcs:Array(String)} AND ts >= fromUnixTimestamp({from:UInt32}) GROUP BY t`, params, func(line []byte) error {
		var r struct {
			T        int64   `json:"t"`
			Requests int     `json:"requests"`
			Errors   int     `json:"errors"`
			P95      float64 `json:"p95"`
		}
		if err := json.Unmarshal(line, &r); err != nil {
			return err
		}
		if p := byMinute[r.T]; p != nil {
			p.Requests, p.Errors, p.P95MS = r.Requests, r.Errors, r.P95
		}
		return nil
	})
	return points, err
}

// handleRequests lists a service's recent requests: ?deployment= and ?limit= (1 to
// 1000).
func (s *server) handleRequests(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var logs []RequestLog
	if err == nil {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		logs, err = s.requestLogs(r.Context(), svc.ID, r.URL.Query().Get("deployment"), min(max(limit, 1), 1000))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, logs)
}

// handleMetrics is a service's metrics a minute at a time over the last ?minutes= (5
// to 1440; 60 by default).
func (s *server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var points []MetricPoint
	if err == nil {
		minutes, _ := strconv.Atoi(r.URL.Query().Get("minutes"))
		if minutes == 0 {
			minutes = 60
		}
		points, err = s.metricSeries(r.Context(), svc.ID, time.Duration(min(max(minutes, 5), 24*60))*time.Minute, time.Minute)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, points)
}

// --- alerts

// alertMetrics are the metrics alerts can watch, and how each is computed over a rule's
// window.
var alertMetrics = map[string]struct {
	unit  string
	query string // returns one row {"v": value, "n": samples}
}{
	// Per minute: average each container's samples, then add up the containers.
	"cpu": {"%", `SELECT avg(c) v, count() n FROM (SELECT t, sum(a) c FROM (
			SELECT toStartOfMinute(ts) t, container, avg(cpu_pct) a FROM metrics
			WHERE service_id = {svc:String} AND ts > now() - INTERVAL {m:UInt32} MINUTE GROUP BY t, container
		) GROUP BY t)`},
	"memory": {"% of limit", `SELECT avg(mem_bytes / mem_limit) * 100 v, count() n FROM metrics
		WHERE service_id = {svc:String} AND ts > now() - INTERVAL {m:UInt32} MINUTE AND mem_limit > 0`},
	"error_rate": {"% 5xx", `SELECT countIf(status >= 500) / count() * 100 v, count() n FROM access_logs
		WHERE service_id = {svc:String} AND ts > now() - INTERVAL {m:UInt32} MINUTE`},
	"latency_p95": {"ms", `SELECT quantile(0.95)(duration_ms) v, count() n FROM access_logs
		WHERE service_id = {svc:String} AND ts > now() - INTERVAL {m:UInt32} MINUTE`},
}

// AlertRule fires when a service's metric stays above a threshold over a window.
type AlertRule struct {
	ID            string    `json:"id"`
	Metric        string    `json:"metric"`
	Unit          string    `json:"unit"`
	Threshold     float64   `json:"threshold"`
	WindowMinutes int       `json:"window_minutes"`
	WebhookURL    string    `json:"webhook_url,omitempty"`
	State         string    `json:"state"` // ok, firing
	LastValue     *float64  `json:"last_value,omitempty"`
	ChangedAt     time.Time `json:"changed_at"`
	serviceID     string
	Events        []AlertEvt `json:"events,omitempty"`
}

// AlertEvt is an alert rule changing state.
type AlertEvt struct {
	State string    `json:"state"`
	Value *float64  `json:"value,omitempty"`
	At    time.Time `json:"at"`
}

// alertCols are alert_rules' columns, as scanAlert reads them.
const alertCols = `id, service_id, metric, threshold, window_minutes, webhook_url, state, last_value, changed_at`

// scanAlert reads an alert rule from a row of alertCols.
func scanAlert(row pgx.CollectableRow) (AlertRule, error) {
	var a AlertRule
	err := row.Scan(&a.ID, &a.serviceID, &a.Metric, &a.Threshold, &a.WindowMinutes, &a.WebhookURL, &a.State, &a.LastValue, &a.ChangedAt)
	a.Unit = alertMetrics[a.Metric].unit
	return a, err
}

// alertRules lists a service's alert rules (every rule if serviceID is empty), oldest
// first, with their webhook URLs decrypted.
func (s *server) alertRules(ctx context.Context, serviceID string) ([]AlertRule, error) {
	query, args := `SELECT `+alertCols+` FROM alert_rules ORDER BY created_at`, []any{}
	if serviceID != "" {
		query, args = `SELECT `+alertCols+` FROM alert_rules WHERE service_id = $1 ORDER BY created_at`, []any{serviceID}
	}
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	rules, err := pgx.CollectRows(rows, scanAlert)
	if err != nil {
		return nil, err
	}
	for i := range rules {
		if rules[i].WebhookURL == "" {
			continue
		}
		ws, err := s.keys.workspaceOf(ctx, scopeService, rules[i].serviceID)
		if err == nil {
			rules[i].WebhookURL, err = s.keys.openString(ctx, ws, kindAlert, rules[i].WebhookURL)
		}
		if err != nil {
			return nil, err
		}
	}
	return rules, nil
}

// maskAlertHooks hides the credential part of the rules' webhook URLs (see maskURL)
// unless the caller is an admin: those URLs often carry a token.
func maskAlertHooks(ctx context.Context, rules []AlertRule) {
	if need(ctx, roleAdmin) == nil {
		return
	}
	for i := range rules {
		if rules[i].WebhookURL != "" {
			rules[i].WebhookURL = maskURL(rules[i].WebhookURL)
		}
	}
}

// alertEvents are an alert rule's last 10 state changes, newest first.
func (s *server) alertEvents(ctx context.Context, ruleID string) ([]AlertEvt, error) {
	rows, err := s.db.Query(ctx, `SELECT state, value, at FROM alert_events WHERE rule_id = $1 ORDER BY at DESC LIMIT 10`, ruleID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AlertEvt, error) {
		var e AlertEvt
		return e, row.Scan(&e.State, &e.Value, &e.At)
	})
}

// runAlerts evaluates every rule once a minute.
func (s *server) runAlerts() {
	for range time.Tick(time.Minute) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		rules, err := s.alertRules(ctx, "")
		if err != nil {
			slog.Error("loading alert rules", "err", err)
		}
		for _, rule := range rules {
			if err := s.evaluateAlert(ctx, rule); err != nil {
				slog.Warn("evaluating alert", "rule", rule.ID, "err", err)
			}
		}
		cancel()
	}
}

// evaluateAlert fires a rule when its metric is above the threshold over its window,
// resolves it when it's back under, and records and announces each change. No data
// (e.g. no requests) counts as under the threshold.
func (s *server) evaluateAlert(ctx context.Context, rule AlertRule) error {
	var value float64
	var samples int
	err := s.chQuery(ctx, alertMetrics[rule.Metric].query, map[string]string{"svc": rule.serviceID, "m": strconv.Itoa(rule.WindowMinutes)},
		func(line []byte) error {
			var r struct {
				V *float64 `json:"v"`
				N int      `json:"n"`
			}
			err := json.Unmarshal(line, &r)
			if r.V != nil {
				value = *r.V
			}
			samples = r.N
			return err
		})
	if err != nil {
		return err
	}
	state := "ok"
	if samples > 0 && value > rule.Threshold {
		state = "firing"
	}
	if _, err := s.db.Exec(ctx, `UPDATE alert_rules SET last_value = $2 WHERE id = $1`, rule.ID, value); err != nil {
		return err
	}
	if state == rule.State {
		return nil
	}
	if _, err := s.db.Exec(ctx, `UPDATE alert_rules SET state = $2, changed_at = now() WHERE id = $1`, rule.ID, state); err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO alert_events (rule_id, state, value) VALUES ($1, $2, $3)`, rule.ID, state, value); err != nil {
		return err
	}
	svc, err := s.serviceByID(ctx, rule.serviceID)
	if err != nil {
		return err
	}
	slog.Warn("alert "+state, "service", svc.Name, "metric", rule.Metric, "value", value, "threshold", rule.Threshold)
	if rule.WebhookURL != "" {
		s.notify(rule, svc, state, value)
	}
	name, verb := "alert.firing", "is above"
	if state == "ok" {
		name, verb = "alert.resolved", "is back under"
	}
	s.emit(s.serviceEvent(svc, name,
		fmt.Sprintf("%s %s %.4g%s: %.4g%s over %dm", rule.Metric, verb, rule.Threshold, alertMetrics[rule.Metric].unit, value, alertMetrics[rule.Metric].unit, rule.WindowMinutes),
		fmt.Sprintf("/p/%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name),
		map[string]any{"rule": rule.ID, "metric": rule.Metric, "value": value, "threshold": rule.Threshold, "window_minutes": rule.WindowMinutes}))
	return nil
}

// notify POSTs an alert change to the rule's webhook, best effort.
func (s *server) notify(rule AlertRule, svc Service, state string, value float64) {
	body, _ := json.Marshal(map[string]any{
		"text": fmt.Sprintf("[tarmac] %s/%s/%s %s: %s is %.1f%s (threshold %.1f over %dm)",
			svc.env.project.Name, svc.env.Name, svc.Name, state, rule.Metric, value, alertMetrics[rule.Metric].unit, rule.Threshold, rule.WindowMinutes),
		"project": svc.env.project.Name, "environment": svc.env.Name, "service": svc.Name,
		"metric": rule.Metric, "value": value, "threshold": rule.Threshold, "state": state, "rule": rule.ID,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rule.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := webhookClient.Do(req)
	if err != nil {
		slog.Warn("alert webhook", "rule", rule.ID, "err", err)
		return
	}
	resp.Body.Close()
}

// handleListAlerts lists a service's alert rules with their recent events.
func (s *server) handleListAlerts(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var rules []AlertRule
	if err == nil {
		rules, err = s.alertRules(r.Context(), svc.ID)
	}
	maskAlertHooks(r.Context(), rules)
	for i := range rules {
		if err == nil {
			rules[i].Events, err = s.alertEvents(r.Context(), rules[i].ID)
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rules)
}

// handleAddAlert adds {"metric", "threshold", "window_minutes"?, "webhook_url"?}.
func (s *server) handleAddAlert(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Metric        string  `json:"metric"`
		Threshold     float64 `json:"threshold"`
		WindowMinutes int     `json:"window_minutes"`
		WebhookURL    string  `json:"webhook_url"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if req.WindowMinutes == 0 {
		req.WindowMinutes = 5
	}
	switch _, known := alertMetrics[req.Metric]; {
	case err != nil:
	case !known:
		err = badRequestf("alert metrics: cpu (%%), memory (%% of limit), error_rate (%% 5xx), latency_p95 (ms)")
	case req.Threshold < 0:
		err = badRequestf("thresholds can't be negative")
	case req.WindowMinutes < 1 || req.WindowMinutes > 60:
		err = badRequestf("windows are 1 to 60 minutes")
	case req.WebhookURL != "":
		if u, perr := url.Parse(req.WebhookURL); perr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			err = badRequestf("webhook URLs are http(s)://...")
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	id := "alr_" + newID()
	hook := req.WebhookURL
	if hook != "" {
		if hook, err = s.keys.sealString(r.Context(), svc.env.project.WorkspaceID, kindAlert, hook); err != nil {
			writeErr(w, err)
			return
		}
	}
	if _, err := s.db.Exec(r.Context(), `INSERT INTO alert_rules (id, service_id, metric, threshold, window_minutes, webhook_url)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, svc.ID, req.Metric, req.Threshold, req.WindowMinutes, hook); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

// handleRemoveAlert deletes one of a service's alert rules.
func (s *server) handleRemoveAlert(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		tag, derr := s.db.Exec(r.Context(), `DELETE FROM alert_rules WHERE id = $1 AND service_id = $2`, r.PathValue("id"), svc.ID)
		if err = derr; err == nil && tag.RowsAffected() == 0 {
			err = notFoundf("%s has no alert %s", svc.Name, r.PathValue("id"))
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
