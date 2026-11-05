package main

// Notifications: a workspace's channels get its events (deploys, approvals, alerts,
// failed job runs and backups). A channel is a Slack incoming webhook, which gets a
// readable message, or a generic webhook, which gets JSON signed with the channel's
// secret:
//
//	X-Tarmac-Event: deploy.failed
//	X-Tarmac-Delivery: 42
//	X-Tarmac-Signature: sha256=<hex HMAC-SHA256 of the body>
//
// Channels can be limited to some events and to one project. Delivery is best effort:
// three attempts, then it's recorded as failed. Webhooks can't reach private or loopback
// addresses unless WEBHOOK_ALLOW_PRIVATE=true (development), so a channel can't be used
// to probe the platform's own network.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

// Events a channel can subscribe to.
var notificationEvents = []string{
	"deploy.succeeded", "deploy.failed", "deploy.awaiting_approval", "deploy.approved", "deploy.rejected",
	"alert.firing", "alert.resolved", "job.failed", "backup.failed", "database.failover", "volume.full",
}

var deliveryBackoff = []time.Duration{0, 2 * time.Second, 10 * time.Second}

type Channel struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"` // webhook, slack
	URL        string     `json:"url"`  // masked when listed: Slack URLs are secrets
	Events     []string   `json:"events"`
	Project    string     `json:"project,omitempty"`
	Secret     string     `json:"secret,omitempty"` // webhooks, only when created
	CreatedAt  time.Time  `json:"created_at"`
	Deliveries []Delivery `json:"deliveries,omitempty"`
}

type Delivery struct {
	ID       int64     `json:"id"`
	Event    string    `json:"event"`
	Summary  string    `json:"summary"`
	Status   int       `json:"status"`
	Error    string    `json:"error,omitempty"`
	Attempts int       `json:"attempts"`
	At       time.Time `json:"at"`
}

func (d Delivery) OK() bool { return d.Status >= 200 && d.Status < 300 }

// event is something that happened, for the channels that want it.
type event struct {
	Name        string         `json:"event"`
	Text        string         `json:"text"` // one line for people
	Workspace   string         `json:"workspace"`
	Project     string         `json:"project,omitempty"`
	Environment string         `json:"environment,omitempty"`
	Service     string         `json:"service,omitempty"`
	URL         string         `json:"url,omitempty"` // where to look, in the dashboard
	Data        map[string]any `json:"data,omitempty"`
	At          time.Time      `json:"at"`
	workspaceID string
	projectID   string
}

// webhookClient refuses private destinations (unless allowed) at connect time, so DNS
// tricks and redirects can't get around it, and doesn't follow redirects.
var webhookClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			if env("WEBHOOK_ALLOW_PRIVATE", "") == "true" {
				return nil
			}
			host, _, _ := net.SplitHostPort(address)
			ip := net.ParseIP(host)
			if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
				ip.IsUnspecified() || ip.IsMulticast() || ip.Equal(net.IPv4bcast) {
				return fmt.Errorf("webhooks can't reach %s (a private address)", host)
			}
			return nil
		}}).DialContext,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func checkWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return badRequestf("webhook URLs are http(s)://host/...")
	}
	return nil
}

// maskURL keeps a URL's host and hides its path, which for Slack is the credential.
func maskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(hidden)"
	}
	if u.Path == "" || u.Path == "/" {
		return u.Scheme + "://" + u.Host
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// --- store

const channelCols = `c.id, c.name, c.kind, c.url, c.events, COALESCE(p.slug, ''), c.created_at`

func scanChannel(row pgx.CollectableRow) (Channel, error) {
	var c Channel
	return c, row.Scan(&c.ID, &c.Name, &c.Kind, &c.URL, &c.Events, &c.Project, &c.CreatedAt)
}

func (s *server) channels(ctx context.Context, wsID string) ([]Channel, error) {
	rows, err := s.db.Query(ctx, `SELECT `+channelCols+` FROM notification_channels c LEFT JOIN projects p ON p.id = c.project_id
		WHERE c.workspace_id = $1 ORDER BY c.created_at`, wsID)
	if err != nil {
		return nil, err
	}
	chans, err := pgx.CollectRows(rows, scanChannel)
	if err != nil {
		return nil, err
	}
	for i := range chans {
		plain, err := s.keys.openString(ctx, wsID, kindChannel, chans[i].URL)
		if err != nil {
			return nil, err
		}
		chans[i].URL = maskURL(plain)
		if chans[i].Deliveries, err = s.deliveries(ctx, chans[i].ID, 5); err != nil {
			return nil, err
		}
	}
	return chans, nil
}

func (s *server) deliveries(ctx context.Context, channelID string, limit int) ([]Delivery, error) {
	rows, err := s.db.Query(ctx, `SELECT id, event, summary, status, error, attempts, at FROM notification_deliveries
		WHERE channel_id = $1 ORDER BY id DESC LIMIT $2`, channelID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Delivery, error) {
		var d Delivery
		return d, row.Scan(&d.ID, &d.Event, &d.Summary, &d.Status, &d.Error, &d.Attempts, &d.At)
	})
}

type channelRequest struct {
	Name    string   `json:"name"`
	URL     string   `json:"url"`
	Kind    string   `json:"kind"`    // inferred from the URL if empty
	Events  []string `json:"events"`  // empty: all
	Project string   `json:"project"` // empty: all
}

func (s *server) addChannel(ctx context.Context, req channelRequest) (Channel, error) {
	if err := need(ctx, roleAdmin); err != nil {
		return Channel{}, err
	}
	req.URL = strings.TrimSpace(req.URL)
	if err := checkWebhookURL(req.URL); err != nil {
		return Channel{}, err
	}
	if req.Kind == "" {
		req.Kind = "webhook"
		if u, _ := url.Parse(req.URL); u.Host == "hooks.slack.com" {
			req.Kind = "slack"
		}
	}
	if req.Kind != "webhook" && req.Kind != "slack" {
		return Channel{}, badRequestf("channel kinds: webhook, slack")
	}
	if req.Name = strings.TrimSpace(req.Name); req.Name == "" {
		req.Name = req.Kind
	}
	events := []string{}
	for _, e := range req.Events {
		if e = strings.TrimSpace(e); e == "" {
			continue
		}
		if !slices.Contains(notificationEvents, e) {
			return Channel{}, badRequestf("unknown event %q; events: %s", e, strings.Join(notificationEvents, ", "))
		}
		events = append(events, e)
	}
	var projectID *string
	if req.Project != "" {
		p, err := s.getProject(ctx, req.Project)
		if err != nil {
			return Channel{}, notFoundf("no project %s", req.Project)
		}
		projectID = &p.ID
	}
	c := Channel{ID: "nch_" + newID(), Name: req.Name, Kind: req.Kind, URL: maskURL(req.URL), Events: events, Project: req.Project,
		CreatedAt: time.Now().UTC()}
	if c.Kind == "webhook" {
		c.Secret, _ = newSecret("tmws_")
	}
	sealedURL, err := s.keys.sealString(ctx, wsFrom(ctx), kindChannel, req.URL)
	if err != nil {
		return c, err
	}
	sealedSecret := ""
	if c.Secret != "" {
		if sealedSecret, err = s.keys.sealString(ctx, wsFrom(ctx), kindChannel, c.Secret); err != nil {
			return c, err
		}
	}
	_, err = s.db.Exec(ctx, `INSERT INTO notification_channels (id, workspace_id, name, kind, url, secret, events, project_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, c.ID, wsFrom(ctx), c.Name, c.Kind, sealedURL, sealedSecret, events, projectID)
	if uniqueViolation(err, "notification_channels_workspace_id_name_key") {
		return c, conflictf("there's already a channel named %s", c.Name)
	}
	return c, err
}

func (s *server) removeChannel(ctx context.Context, id string) error {
	if err := need(ctx, roleAdmin); err != nil {
		return err
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM notification_channels WHERE workspace_id = $1 AND (id = $2 OR name = $2)`, wsFrom(ctx), id)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFoundf("no notification channel %s", id)
	}
	return err
}

// --- sending

// emit sends an event to every channel that wants it, in the background.
func (s *server) emit(ev event) {
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if ev.Workspace == "" {
			s.db.QueryRow(ctx, `SELECT slug FROM workspaces WHERE id = $1`, ev.workspaceID).Scan(&ev.Workspace)
		}
		rows, err := s.db.Query(ctx, `SELECT c.id, c.kind, c.url, c.secret FROM notification_channels c
			WHERE c.workspace_id = $1 AND (c.project_id IS NULL OR c.project_id = $2) AND (c.events = '{}' OR $3 = ANY (c.events))`,
			ev.workspaceID, ev.projectID, ev.Name)
		if err != nil {
			slog.Warn("loading notification channels", "err", err)
			return
		}
		type target struct{ id, kind, url, secret string }
		targets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (target, error) {
			var t target
			if err := row.Scan(&t.id, &t.kind, &t.url, &t.secret); err != nil {
				return t, err
			}
			return t, s.openChannel(ctx, ev.workspaceID, &t.url, &t.secret)
		})
		if err != nil {
			slog.Warn("loading notification channels", "err", err)
			return
		}
		var wg sync.WaitGroup
		for _, t := range targets {
			wg.Go(func() { s.deliver(ctx, t.id, t.kind, t.url, t.secret, ev, deliveryBackoff) })
		}
		wg.Wait() // ctx ends when this returns
	}()
}

// deliver sends one event to one channel, retrying, and records how it went.
func (s *server) deliver(ctx context.Context, channelID, kind, target, secret string, ev event, backoff []time.Duration) Delivery {
	d := Delivery{Event: ev.Name, Summary: ev.Text, At: time.Now().UTC()}
	if err := s.db.QueryRow(ctx, `INSERT INTO notification_deliveries (channel_id, event, summary) VALUES ($1, $2, $3) RETURNING id`,
		channelID, ev.Name, ev.Text).Scan(&d.ID); err != nil {
		slog.Warn("recording notification", "channel", channelID, "err", err)
	}
	body := webhookBody(kind, ev)
	for _, wait := range backoff {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			d.Error = ctx.Err().Error()
			return s.recordDelivery(d)
		}
		d.Attempts++
		d.Status, d.Error = s.post(ctx, kind, target, secret, ev.Name, d.ID, body)
		if d.OK() || (d.Status >= 400 && d.Status < 500 && d.Status != http.StatusTooManyRequests) {
			break // delivered, or the receiver refused it; retrying won't help
		}
	}
	if !d.OK() {
		slog.Warn("notification not delivered", "channel", channelID, "event", ev.Name, "status", d.Status, "err", d.Error)
	}
	return s.recordDelivery(d)
}

func (s *server) recordDelivery(d Delivery) Delivery {
	if d.ID != 0 {
		s.db.Exec(context.Background(), `UPDATE notification_deliveries SET status = $2, error = $3, attempts = $4 WHERE id = $1`,
			d.ID, d.Status, d.Error, d.Attempts)
	}
	return d
}

func (s *server) post(ctx context.Context, kind, target, secret, name string, deliveryID int64, body []byte) (int, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "tarmac-webhooks/1")
	if kind == "webhook" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		req.Header.Set("X-Tarmac-Event", name)
		req.Header.Set("X-Tarmac-Delivery", strconv.FormatInt(deliveryID, 10))
		req.Header.Set("X-Tarmac-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	resp, err := webhookClient.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // drop the URL: for Slack it's the credential
		}
		return 0, err.Error()
	}
	defer resp.Body.Close()
	msg := ""
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		msg = strings.TrimSpace(string(b))
	}
	return resp.StatusCode, msg
}

func webhookBody(kind string, ev event) []byte {
	if kind == "slack" {
		text := ev.Text
		if ev.URL != "" {
			text += " <" + ev.URL + "|View>"
		}
		b, _ := json.Marshal(map[string]string{"text": slackIcon(ev.Name) + " " + text})
		return b
	}
	b, _ := json.Marshal(ev)
	return b
}

func slackIcon(name string) string {
	switch {
	case strings.HasSuffix(name, ".failed"), name == "alert.firing", name == "deploy.rejected":
		return ":red_circle:"
	case name == "deploy.awaiting_approval":
		return ":hourglass:"
	case name == "test":
		return ":wave:"
	default:
		return ":large_green_circle:"
	}
}

// --- events from around the platform

func (s *server) serviceEvent(svc Service, name, text, link string, data map[string]any) event {
	return event{Name: name, Text: fmt.Sprintf("%s/%s/%s: %s", svc.env.project.Name, svc.env.Name, svc.Name, text),
		Project: svc.env.project.Name, Environment: svc.env.Name, Service: svc.Name, URL: s.dashboardURL + link, Data: data,
		workspaceID: svc.env.project.WorkspaceID, projectID: svc.env.project.ID}
}

// notifyDeployment announces a deployment's outcome or approval state.
func (s *server) notifyDeployment(ctx context.Context, d Deployment, name, text string, data map[string]any) {
	svc, err := s.serviceByID(context.WithoutCancel(ctx), d.ServiceID)
	if err != nil {
		slog.Warn("notification for deployment", "deployment", d.ID, "err", err)
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	data["deployment"], data["trigger"] = d.ID, d.Trigger
	s.emit(s.serviceEvent(svc, name, text, "/deployments/"+d.ID, data))
	s.reportToGitHub(ctx, d, name)
}

// actor names who did something, for messages.
func actor(ctx context.Context) string {
	if p, ok := principalFrom(ctx); ok && p.User.Email != "" {
		return p.User.Email
	}
	return "the platform"
}

// --- handlers

func (s *server) handleListChannels(w http.ResponseWriter, r *http.Request) {
	chans, err := s.channels(r.Context(), wsFrom(r.Context()))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": chans, "events": notificationEvents})
}

func (s *server) handleAddChannel(w http.ResponseWriter, r *http.Request) {
	var req channelRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	c, err := s.addChannel(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "name", c.Name)
	auditNote(r.Context(), "kind", c.Kind)
	writeJSON(w, http.StatusCreated, c)
}

func (s *server) handleRemoveChannel(w http.ResponseWriter, r *http.Request) {
	if err := s.removeChannel(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// testChannel sends a test event now, once, and reports how it went.
func (s *server) testChannel(ctx context.Context, id string) (Delivery, error) {
	if err := need(ctx, roleAdmin); err != nil {
		return Delivery{}, err
	}
	var kind, target, secret, ws string
	err := s.db.QueryRow(ctx, `SELECT c.id, c.kind, c.url, c.secret, w.slug FROM notification_channels c JOIN workspaces w ON w.id = c.workspace_id
		WHERE c.workspace_id = $1 AND (c.id = $2 OR c.name = $2)`, wsFrom(ctx), id).Scan(&id, &kind, &target, &secret, &ws)
	if errors.Is(err, pgx.ErrNoRows) {
		return Delivery{}, notFoundf("no notification channel %s", id)
	}
	if err == nil {
		err = s.openChannel(ctx, wsFrom(ctx), &target, &secret)
	}
	if err != nil {
		return Delivery{}, err
	}
	ev := event{Name: "test", Text: fmt.Sprintf("Test notification for %s from %s", ws, actor(ctx)), Workspace: ws,
		URL: s.dashboardURL + "/workspace", At: time.Now().UTC(), workspaceID: wsFrom(ctx)}
	return s.deliver(ctx, id, kind, target, secret, ev, deliveryBackoff[:1]), nil
}

func (s *server) handleTestChannel(w http.ResponseWriter, r *http.Request) {
	d, err := s.testChannel(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// openChannel decrypts a channel's URL and signing secret in place.
func (s *server) openChannel(ctx context.Context, wsID string, url, secret *string) error {
	var err error
	if *url, err = s.keys.openString(ctx, wsID, kindChannel, *url); err != nil {
		return err
	}
	if *secret != "" {
		*secret, err = s.keys.openString(ctx, wsID, kindChannel, *secret)
	}
	return err
}
