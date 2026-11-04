package main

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

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/nats-io/nats.go"
)

const outboxSize = 512

type streamMsg struct {
	Topic  string `json:"topic,omitempty"`
	Type   string `json:"type"`
	Data   any    `json:"data,omitempty"`
	Offset *int64 `json:"offset,omitempty"`
	Text   string `json:"text,omitempty"`
	Error  string `json:"error,omitempty"`
}

type logChunk struct {
	Offset int64  `json:"offset"`
	Text   string `json:"text"`
}

// --- publishing log lines

// liveLog is a log file whose writes are also published to NATS with their offsets.
type liveLog struct {
	f       *os.File
	nc      *nats.Conn
	subject string
	mu      sync.Mutex
}

func (s *server) liveLog(f *os.File, subject string) *liveLog {
	return &liveLog{f: f, nc: s.nc, subject: subject}
}

func (l *liveLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	info, err := l.f.Stat()
	if err != nil {
		return 0, err
	}
	n, err := l.f.Write(p) // the file is opened O_APPEND: this lands at info.Size()
	if n > 0 && l.nc != nil {
		b, _ := json.Marshal(logChunk{Offset: info.Size(), Text: string(p[:n])})
		l.nc.Publish(l.subject, b)
	}
	return n, err
}

func deployLogSubject(id string) string  { return "tarmac.logs.deploy." + id }
func runLogSubject(id string) string     { return "tarmac.logs.run." + id }
func serviceLogSubject(id string) string { return "tarmac.logs.svc." + id }

// --- the hub: who's subscribed to what

type streamClient struct {
	ctx    context.Context // the request's: its principal authorizes subscriptions
	out    chan streamMsg
	lagged bool
	mu     sync.Mutex
	subs   map[string]func() // topic → unsubscribe
}

// send queues a message; a full outbox drops it and flags the client as lagged.
func (c *streamClient) send(m streamMsg) {
	select {
	case c.out <- m:
	default:
		c.mu.Lock()
		c.lagged = true
		c.mu.Unlock()
	}
}

type streamHub struct {
	mu     sync.RWMutex
	topics map[string]map[*streamClient]bool
}

func (h *streamHub) add(topic string, c *streamClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.topics[topic] == nil {
		h.topics[topic] = map[*streamClient]bool{}
	}
	h.topics[topic][c] = true
}

func (h *streamHub) remove(topic string, c *streamClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.topics[topic], c)
	if len(h.topics[topic]) == 0 {
		delete(h.topics, topic)
	}
}

func (h *streamHub) watched(topics ...string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, t := range topics {
		if len(h.topics[t]) > 0 {
			return true
		}
	}
	return false
}

func (h *streamHub) publish(topic string, m streamMsg) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	m.Topic = topic
	for c := range h.topics[topic] {
		c.send(m)
	}
}

// --- state changes from Postgres

// listenChanges streams the tarmac_changes notifications into the hub, reconnecting if the
// connection drops.
func (s *server) listenChanges() {
	for {
		err := func() error {
			ctx := context.Background()
			conn, err := s.db.Acquire(ctx)
			if err != nil {
				return err
			}
			defer conn.Release()
			if _, err := conn.Exec(ctx, "LISTEN tarmac_changes"); err != nil {
				return err
			}
			for {
				n, err := conn.Conn().WaitForNotification(ctx)
				if err != nil {
					return err
				}
				var change struct{ Table, ID string }
				if json.Unmarshal([]byte(n.Payload), &change) == nil {
					s.changed(change.Table, change.ID)
				}
			}
		}()
		slog.Warn("listening for changes; reconnecting", "err", err)
		time.Sleep(2 * time.Second)
	}
}

// serviceState is what a service's topic sends: enough to update a badge or a CLI wait.
type serviceState struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// changed loads a changed row once and sends it to the topics that care.
func (s *server) changed(table, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	switch table {
	case "deployments":
		d, err := s.getDeployment(ctx, id)
		if err != nil {
			return
		}
		env := s.envOfService(ctx, d.ServiceID)
		if !s.hub.watched("deployment:"+id, "service:"+d.ServiceID, "environment:"+env) {
			return
		}
		msg := streamMsg{Type: "state", Data: map[string]any{"kind": "deployment", "deployment": d}}
		s.hub.publish("deployment:"+id, msg)
		s.hub.publish("service:"+d.ServiceID, msg)
		s.hub.publish("environment:"+env, msg)
	case "services":
		svc, err := s.serviceByID(ctx, id)
		if err != nil || !s.hub.watched("service:"+id, "environment:"+svc.env.ID) {
			return
		}
		msg := streamMsg{Type: "state", Data: map[string]any{"kind": "service",
			"service": serviceState{svc.ID, svc.Name, svc.Type, svc.Status, svc.Error}}}
		s.hub.publish("service:"+id, msg)
		s.hub.publish("environment:"+svc.env.ID, msg)
	case "job_runs":
		run, err := s.getRun(ctx, id)
		if err != nil {
			return
		}
		msg := streamMsg{Type: "state", Data: map[string]any{"kind": "run", "run": run}}
		s.hub.publish("run:"+id, msg)
		s.hub.publish("service:"+run.ServiceID, msg)
	case "backups":
		b, err := s.getBackup(ctx, id)
		if err != nil {
			return
		}
		s.hub.publish("service:"+b.ServiceID, streamMsg{Type: "state", Data: map[string]any{"kind": "backup", "backup": b}})
	}
}

func (s *server) envOfService(ctx context.Context, serviceID string) string {
	var env string
	s.db.QueryRow(ctx, `SELECT environment_id FROM services WHERE id = $1`, serviceID).Scan(&env)
	return env
}

// --- subscriptions

// subscribe authorizes a topic for the client and starts it: the current state, or the
// log from offset followed by live lines.
func (s *server) subscribe(c *streamClient, topic string, offset int64) error {
	kind, id, ok := strings.Cut(topic, ":")
	if !ok || id == "" {
		return badRequestf("topics look like deployment:<id>")
	}
	ctx := c.ctx
	switch kind {
	case "deployment":
		d, err := s.getDeployment(ctx, id)
		if err != nil {
			return notFoundf("no deployment %s", id)
		}
		s.hub.add(topic, c)
		c.send(streamMsg{Topic: topic, Type: "state", Data: map[string]any{"kind": "deployment", "deployment": d}})
		c.subs[topic] = func() { s.hub.remove(topic, c) }
	case "service":
		svc, err := s.serviceByID(ctx, id)
		if err != nil {
			return notFoundf("no service %s", id)
		}
		s.hub.add(topic, c)
		c.send(streamMsg{Topic: topic, Type: "state", Data: map[string]any{"kind": "service",
			"service": serviceState{svc.ID, svc.Name, svc.Type, svc.Status, svc.Error}}})
		c.subs[topic] = func() { s.hub.remove(topic, c) }
	case "environment":
		var ws string
		if err := s.db.QueryRow(ctx, `SELECT p.workspace_id FROM environments e JOIN projects p ON p.id = e.project_id WHERE e.id = $1`, id).Scan(&ws); err != nil ||
			visible(ctx, ws) != nil {
			return notFoundf("no environment %s", id)
		}
		s.hub.add(topic, c)
		c.subs[topic] = func() { s.hub.remove(topic, c) }
	case "run":
		run, err := s.getRun(ctx, id)
		if err != nil {
			return notFoundf("no run %s", id)
		}
		s.hub.add(topic, c)
		c.send(streamMsg{Topic: topic, Type: "state", Data: map[string]any{"kind": "run", "run": run}})
		c.subs[topic] = func() { s.hub.remove(topic, c) }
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
	case "service-logs":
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
	default:
		return badRequestf("unknown topic %q", kind)
	}
	return nil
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
		o := ch.Offset
		c.send(streamMsg{Topic: topic, Type: "log", Offset: &o, Text: ch.Text})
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
		c.send(streamMsg{Topic: topic, Type: "log", Offset: &o, Text: string(b)})
	}
	sent = o + int64(len(b))
	for _, ch := range held {
		forward(ch)
	}
	return nil
}

// --- the endpoint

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
	var subsMu sync.Mutex
	defer func() {
		subsMu.Lock()
		for _, unsub := range c.subs {
			unsub()
		}
		subsMu.Unlock()
	}()

	go func() { // reads subscribe and unsubscribe requests
		defer cancel()
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				Subscribe   string `json:"subscribe"`
				Unsubscribe string `json:"unsubscribe"`
				Offset      int64  `json:"offset"`
			}
			if json.Unmarshal(b, &req) != nil {
				c.send(streamMsg{Type: "error", Error: "send {\"subscribe\": \"<topic>\"}"})
				continue
			}
			subsMu.Lock()
			if t := req.Unsubscribe; t != "" {
				if unsub, ok := c.subs[t]; ok {
					unsub()
					delete(c.subs, t)
				}
			}
			if t := req.Subscribe; t != "" {
				if unsub, ok := c.subs[t]; ok { // resubscribing (e.g. after lagging) starts over
					unsub()
					delete(c.subs, t)
				}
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
			subsMu.Unlock()
		}
	}()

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
