// Delivering notifications: posting an event to each channel that wants it, formatted
// and signed for the channel's kind, retrying, and recording how each delivery went.
// Webhooks can't reach private addresses (webhookClient).

package main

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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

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

// channelKind is what differs between kinds of channel: the body a delivery posts and
// the headers it carries. A new kind of channel is a new implementation, added to
// channelKinds.
type channelKind interface {
	// body is what's posted for ev.
	body(ev event) []byte
	// sign adds the kind's headers to a delivery of event name whose body is body,
	// signed with the channel's secret if the kind signs.
	sign(h http.Header, secret, name string, deliveryID int64, body []byte)
}

// channelKinds are the kinds of channel, by the name stored with each channel.
var channelKinds = map[string]channelKind{
	"webhook": webhookChannel{signed: true},
	"slack":   slackChannel{},
}

// kindOfChannel is the channelKind named kind. An unknown kind gets the event as
// unsigned JSON.
func kindOfChannel(kind string) channelKind {
	if k, ok := channelKinds[kind]; ok {
		return k
	}
	return webhookChannel{}
}

// webhookChannel posts the event as JSON. A signed one adds X-Tarmac-Event,
// X-Tarmac-Delivery and X-Tarmac-Signature (HMAC-SHA256 of the body, with the
// channel's secret).
type webhookChannel struct{ signed bool }

// body is the event as JSON.
func (webhookChannel) body(ev event) []byte {
	b, _ := json.Marshal(ev)
	return b
}

// sign adds the event, delivery and signature headers if the channel is signed.
func (c webhookChannel) sign(h http.Header, secret, name string, deliveryID int64, body []byte) {
	if !c.signed {
		return
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	h.Set("X-Tarmac-Event", name)
	h.Set("X-Tarmac-Delivery", strconv.FormatInt(deliveryID, 10))
	h.Set("X-Tarmac-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
}

// slackChannel posts a Slack incoming webhook message: an icon, the event's text and a
// link to it. Slack's URL is its credential, so nothing is signed.
type slackChannel struct{}

// body is {"text"} with the event's icon, text and, if it has one, a View link.
func (slackChannel) body(ev event) []byte {
	text := ev.Text
	if ev.URL != "" {
		text += " <" + ev.URL + "|View>"
	}
	b, _ := json.Marshal(map[string]string{"text": slackIcon(ev.Name) + " " + text})
	return b
}

// sign adds nothing: Slack messages aren't signed.
func (slackChannel) sign(http.Header, string, string, int64, []byte) {}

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

// recordDelivery stores how delivery d went, if it was recorded when it started, and
// returns it.
func (s *server) recordDelivery(d Delivery) Delivery {
	if d.ID != 0 {
		s.db.Exec(context.Background(), `UPDATE notification_deliveries SET status = $2, error = $3, attempts = $4 WHERE id = $1`,
			d.ID, d.Status, d.Error, d.Attempts)
	}
	return d
}

// post makes one delivery attempt of event name to target, with headers for the
// channel's kind. It returns the response status, or 0, and an error message: the
// failure, or the start of the receiver's response if it wasn't a success. Messages
// never include the URL, which for Slack is the credential.
func (s *server) post(ctx context.Context, kind, target, secret, name string, deliveryID int64, body []byte) (int, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "tarmac-webhooks/1")
	kindOfChannel(kind).sign(req.Header, secret, name, deliveryID, body)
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

// webhookBody is what a channel of the given kind is posted for ev.
func webhookBody(kind string, ev event) []byte {
	return kindOfChannel(kind).body(ev)
}

// slackIcon is the emoji a Slack message starts with: red for failures, an hourglass
// for approvals, green otherwise.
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
