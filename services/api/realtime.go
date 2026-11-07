// Realtime updates over one WebSocket per client (design doc §4.11). GET /v1/stream
// upgrades; the client sends {"subscribe": "<topic>", "offset": n} and
// {"unsubscribe": "<topic>"}, and gets
//
//	{"topic", "type": "state", "data": {...}}   a deployment's, service's or run's state
//	{"topic", "type": "log", "offset": n, "text": "..."}   log output, n is its byte offset
//	{"topic", "type": "error", "error": "..."}  a subscription refused
//	{"type": "lagged"}                         messages were dropped: resubscribe to resync
//
// Topics: deployment:<id>, deploy-logs:<id>, service:<id>, service-logs:<id>,
// environment:<id>, run:<id>, run-logs:<id>. Each is authorized when subscribed, with the
// same workspace visibility as reads. The stream itself is rechecked (live.go): before
// each subscription, periodically and on revocation; when its session, token or
// membership is gone, it's closed with status 1008 and the reason.
//
// State changes come from Postgres (a trigger notifies tarmac_changes on every status or
// error change, whatever code made it); log lines come from NATS, published by whichever
// process writes them, each with its byte offset, so a late subscriber reads the log file
// up to where the live lines take over, without gaps or duplicates.
//
// This file holds the endpoint and subscriptions; the hub, log publishing and state
// changes are in realtime_hub.go.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/nats-io/nats.go"
)

// outboxSize is how many messages a client's outbox holds before it lags.
const outboxSize = 512

// streamMsg is a message to a stream client: a state, a log chunk, an error or a lag
// notice (see the protocol above).
type streamMsg struct {
	Topic  string `json:"topic,omitempty"`
	Type   string `json:"type"`
	Data   any    `json:"data,omitempty"`
	Offset *int64 `json:"offset,omitempty"`
	Text   string `json:"text,omitempty"`
	Error  string `json:"error,omitempty"`
}

// logChunk is a piece of a log, as published to NATS: its byte offset in the log file
// and its text.
type logChunk struct {
	Offset int64  `json:"offset"`
	Text   string `json:"text"`
}

// maxSubscriptions is how many topics one stream may follow at once:
// TARMAC_STREAM_MAX_SUBSCRIPTIONS, 200 by default.
var maxSubscriptions = func() int {
	n, err := strconv.Atoi(env("TARMAC_STREAM_MAX_SUBSCRIPTIONS", "200"))
	if err != nil || n < 1 {
		return 200
	}
	return n
}()

// subscribeWithin subscribes the client to topic (subscribe), unless it already follows
// as many topics as a stream may. The caller holds c.subsMu.
func (s *server) subscribeWithin(c *streamClient, topic string, offset int64) error {
	if len(c.subs) >= maxSubscriptions {
		return &apiError{http.StatusTooManyRequests, "this stream follows too many topics; unsubscribe from some first"}
	}
	return s.subscribe(c, topic, offset)
}

// subscribe authorizes a topic for the client and starts it: the current state, or the
// log from offset followed by live lines. The caller holds c.subsMu.
func (s *server) subscribe(c *streamClient, topic string, offset int64) error {
	kind, id, ok := strings.Cut(topic, ":")
	if !ok || id == "" {
		return badRequestf("topics look like deployment:<id>")
	}
	switch kind {
	case "deployment", "service", "environment", "run", "op":
		state, err := s.topicState(c.ctx, kind, id)
		if err != nil {
			return err
		}
		s.hub.add(topic, c)
		if state != nil {
			c.send(streamMsg{Topic: topic, Type: "state", Data: state})
		}
		c.subs[topic] = func() { s.hub.remove(topic, c) }
		return nil
	case "deploy-logs", "run-logs", "op-logs", "service-logs":
		return s.subscribeLogs(c, topic, kind, id, offset)
	}
	return badRequestf("unknown topic %q", kind)
}

// topicState authorizes a state topic (deployment, service, environment or run) for
// the request ctx belongs to, and returns what to send first: the current state, or
// nil for an environment, whose topic only carries changes. What the caller can't see
// is a 404 error.
func (s *server) topicState(ctx context.Context, kind, id string) (map[string]any, error) {
	switch kind {
	case "deployment":
		d, err := s.getDeployment(ctx, id)
		if err != nil {
			return nil, notFoundf("no deployment %s", id)
		}
		return map[string]any{"kind": "deployment", "deployment": d}, nil
	case "service":
		svc, err := s.serviceByID(ctx, id)
		if err != nil {
			return nil, notFoundf("no service %s", id)
		}
		return map[string]any{"kind": "service",
			"service": serviceState{svc.ID, svc.Name, svc.Type, svc.Status, svc.Error}}, nil
	case "environment":
		var ws string
		if err := s.db.QueryRow(ctx, `SELECT p.workspace_id FROM environments e JOIN projects p ON p.id = e.project_id WHERE e.id = $1`, id).Scan(&ws); err != nil ||
			visible(ctx, ws) != nil {
			return nil, notFoundf("no environment %s", id)
		}
		return nil, nil
	case "op":
		o, err := s.getOp(ctx, id)
		if err != nil {
			return nil, notFoundf("no deployment %s", id)
		}
		return map[string]any{"kind": "op", "op": o}, nil
	default: // run
		run, err := s.getRun(ctx, id)
		if err != nil {
			return nil, notFoundf("no run %s", id)
		}
		return map[string]any{"kind": "run", "run": run}, nil
	}
}

// subscribeLogs authorizes a log topic and starts it: a deployment's or run's log file
// from offset, then its live chunks, or a service's live output (which has no file).
func (s *server) subscribeLogs(c *streamClient, topic, kind, id string, offset int64) error {
	ctx := c.ctx
	switch kind {
	case "deploy-logs":
		if _, err := s.getDeployment(ctx, id); err != nil {
			return notFoundf("no deployment %s", id)
		}
		return s.followFile(c, topic, deployLogSubject(id), s.deployLogPath(id), offset)
	case "run-logs":
		if _, err := s.getRun(ctx, id); err != nil {
			return notFoundf("no run %s", id)
		}
		return s.followFile(c, topic, runLogSubject(id), s.runLogPath(id), offset)
	case "op-logs":
		if _, err := s.getOp(ctx, id); err != nil {
			return notFoundf("no deployment %s", id)
		}
		return s.followFile(c, topic, opLogSubject(id), s.opLogPath(id), offset)
	default: // service-logs
		if _, err := s.serviceByID(ctx, id); err != nil {
			return notFoundf("no service %s", id)
		}
		sub, err := s.nc.Subscribe(serviceLogSubject(id), func(m *nats.Msg) {
			c.send(streamMsg{Topic: topic, Type: "log", Text: string(m.Data)})
		})
		if err != nil {
			return err
		}
		c.subs[topic] = func() { sub.Unsubscribe() }
		return nil
	}
}

// followFile sends a log file from offset, then its live chunks. It subscribes first and
// holds live chunks until the file is read, then forwards only what's past it. Each
// piece is redacted with the start of the line it begins in (before), so neither a
// client's offset nor a line written in pieces gets part of a line past redaction.
func (s *server) followFile(c *streamClient, topic, subject, path string, offset int64) error {
	var mu sync.Mutex
	var held []logChunk
	var before string // the start of the line the next piece begins in
	sent := int64(-1) // until the file is read, live chunks are held
	forward := func(ch logChunk) {
		end := ch.Offset + int64(len(ch.Text))
		if end <= sent {
			return // already in what was read from the file
		}
		if ch.Offset < sent { // partly read: just the rest
			ch.Text, ch.Offset = ch.Text[sent-ch.Offset:], sent
		}
		if ch.Offset != sent { // a gap: the line it starts in is in the file
			before, _ = lineBeforeIn(path, ch.Offset)
		}
		sendLog(c, topic, ch.Offset, before, ch.Text)
		before, sent = lineAfter(before, ch.Text), end
	}
	sub, err := s.nc.Subscribe(subject, func(m *nats.Msg) {
		var ch logChunk
		if json.Unmarshal(m.Data, &ch) != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if sent < 0 {
			held = append(held, ch)
			return
		}
		forward(ch)
	})
	if err != nil {
		return err
	}
	c.subs[topic] = func() { sub.Unsubscribe() }
	o := max(offset, 0)
	b, err := readFrom(path, o)
	if err != nil {
		return err
	}
	start, err := lineBeforeIn(path, o)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	before = start
	if len(b) > 0 {
		sendLog(c, topic, o, before, string(b))
		before = lineAfter(before, string(b))
	}
	sent = o + int64(len(b))
	for _, ch := range held {
		forward(ch)
	}
	return nil
}

// sendLog sends a piece of a log file that starts at offset, after before in its line,
// with internal detail hidden as the dashboard hides it (redactLog, the first line judged
// whole). The offset sent is moved by however much that changed the text's length, so
// offset plus length is still where the piece ends in the file, which is where a client
// resumes from.
func sendLog(c *streamClient, topic string, offset int64, before, text string) {
	shown := redactLog(redactFirstLine(before, text))
	o := offset + int64(len(text)) - int64(len(shown))
	c.send(streamMsg{Topic: topic, Type: "log", Offset: &o, Text: shown})
}

// streamRequest is a message from a stream client: a topic to subscribe to (from a log
// offset) or to unsubscribe from.
type streamRequest struct {
	Subscribe   string `json:"subscribe"`
	Unsubscribe string `json:"unsubscribe"`
	Offset      int64  `json:"offset"`
}

// handleStream upgrades GET /v1/stream to a WebSocket and serves it until either side
// closes it: requests are read in the background while messages are written, with a
// ping every 25 seconds. Its subscriptions end with it.
func (s *server) handleStream(w http.ResponseWriter, r *http.Request) {
	live, ctx, release, err := s.openLive(r.Context(), liveStream, roleViewer)
	if errors.Is(err, errTooManyLive) && r.Header.Get("Origin") != "" {
		refuseBrowserStream(w, r, err)
		return
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	defer release()
	// Accept checks Origin against the request's host, so other sites can't open a
	// stream with a user's cookie; the CLI sends no Origin.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := &streamClient{ctx: ctx, live: live, out: make(chan streamMsg, outboxSize), subs: map[string]func(){}}
	defer func() {
		c.subsMu.Lock()
		for _, unsub := range c.subs {
			unsub()
		}
		c.subsMu.Unlock()
	}()

	go func() {
		defer cancel()
		s.readStreamRequests(ctx, conn, c)
	}()
	writeStream(ctx, conn, c)
}

// streamTooMany is the close code that tells a browser its user holds too many streams.
// Unlike a 429 (which a browser's WebSocket can't see), the page knows not to reload for
// it, but to wait and try again (live.js).
const streamTooMany websocket.StatusCode = 4429

// refuseBrowserStream answers a browser's stream over its user's limit: it accepts the
// upgrade (Accept still checks Origin) and closes it at once with streamTooMany and why.
func refuseBrowserStream(w http.ResponseWriter, r *http.Request, why error) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.Close(streamTooMany, why.Error())
}

// readStreamRequests applies the client's subscribe and unsubscribe requests until
// reading fails (conn closes) or a recheck finds the stream revoked. A refused
// subscription is reported on its topic.
func (s *server) readStreamRequests(ctx context.Context, conn *websocket.Conn, c *streamClient) {
	for {
		// Reads end when conn closes, not with ctx: a read cut off by ctx would drop the
		// connection before writeStream could say why it's closing.
		_, b, err := conn.Read(context.WithoutCancel(ctx))
		if err != nil {
			return
		}
		var req streamRequest
		if json.Unmarshal(b, &req) != nil {
			c.send(streamMsg{Type: "error", Error: "send {\"subscribe\": \"<topic>\"}"})
			continue
		}
		c.subsMu.Lock()
		if t := req.Unsubscribe; t != "" {
			c.drop(t)
		}
		if t := req.Subscribe; t != "" {
			c.drop(t) // resubscribing (e.g. after lagging) starts over
			if s.recheckBeforeUse(ctx, c.live) != nil {
				c.subsMu.Unlock()
				return // closed: the writer tells the client why
			}
			if err := s.subscribeWithin(c, t, req.Offset); err != nil {
				msg := err.Error()
				var ae *apiError
				if !errors.As(err, &ae) {
					msg = "couldn't subscribe"
					slog.Warn("stream subscribe", "topic", t, "err", err)
				}
				c.send(streamMsg{Topic: t, Type: "error", Error: msg})
			}
		}
		c.subsMu.Unlock()
	}
}

// writeStream writes the client's queued messages to conn, then {"type": "lagged"} if
// any were dropped, and pings it every 25 seconds. It returns when ctx ends (closing
// conn normally) or a write or ping fails.
func writeStream(ctx context.Context, conn *websocket.Conn, c *streamClient) {
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			if reason := liveCloseReason(ctx); reason != "" {
				conn.Close(websocket.StatusPolicyViolation, reason)
				return
			}
			conn.Close(websocket.StatusNormalClosure, "")
			return
		case m := <-c.out:
			b, _ := json.Marshal(m)
			if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
				return
			}
			c.mu.Lock()
			lagged := c.lagged
			c.lagged = false
			c.mu.Unlock()
			if lagged {
				conn.Write(ctx, websocket.MessageText, []byte(`{"type":"lagged"}`))
			}
		case <-ping.C:
			pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Ping(pctx)
			pcancel()
			if err != nil {
				return
			}
		}
	}
}
