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
// same workspace visibility as reads.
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
		return s.followFile(c, topic, deployLogSubject(id), s.logPath(id), offset)
	case "run-logs":
		if _, err := s.getRun(ctx, id); err != nil {
			return notFoundf("no run %s", id)
		}
		return s.followFile(c, topic, runLogSubject(id), s.runLogPath(id), offset)
	case "op-logs":
		if _, err := s.getOp(ctx, id); err != nil {
			return notFoundf("no deployment %s", id)
		}
		return s.followFile(c, topic, opLogSubject(id), s.logPath(id), offset)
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
// holds live chunks until the file is read, then forwards only what's past it.
func (s *server) followFile(c *streamClient, topic, subject, path string, offset int64) error {
	var mu sync.Mutex
	var held []logChunk
	sent := int64(-1) // until the file is read, live chunks are held
	forward := func(ch logChunk) {
		end := ch.Offset + int64(len(ch.Text))
		if end <= sent {
			return // already in what was read from the file
		}
		if ch.Offset < sent { // partly read: just the rest
			ch.Text, ch.Offset = ch.Text[sent-ch.Offset:], sent
		}
		sendLog(c, topic, ch.Offset, ch.Text)
		sent = end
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
	b, err := readFrom(path, max(offset, 0))
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	o := max(offset, 0)
	if len(b) > 0 {
		sendLog(c, topic, o, string(b))
	}
	sent = o + int64(len(b))
	for _, ch := range held {
		forward(ch)
	}
	return nil
}

// sendLog sends a piece of a log file that starts at offset, with internal detail hidden
// as the dashboard hides it (redactLog). The offset sent is moved by however much that
// changed the text's length, so offset plus length is still where the piece ends in the
// file, which is where a client resumes from.
func sendLog(c *streamClient, topic string, offset int64, text string) {
	shown := redactLog(text)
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
	// Accept checks Origin against the request's host, so other sites can't open a
	// stream with a user's cookie; the CLI sends no Origin.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &streamClient{ctx: ctx, out: make(chan streamMsg, outboxSize), subs: map[string]func(){}}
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

// readStreamRequests applies the client's subscribe and unsubscribe requests until
// reading fails or ctx ends. A refused subscription is reported on its topic.
func (s *server) readStreamRequests(ctx context.Context, conn *websocket.Conn, c *streamClient) {
	for {
		_, b, err := conn.Read(ctx)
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
			if err := s.subscribe(c, t, req.Offset); err != nil {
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
