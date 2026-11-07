// The realtime hub and its sources: which stream clients are subscribed to what, log
// files whose writes are published to NATS as they happen, and state changes from
// Postgres sent to the topics that care. The endpoint is in realtime.go.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// liveLog is a log file whose writes are also published to NATS with their offsets. It
// keeps at most max bytes of output (logFileMax), then a note that the rest was dropped;
// the platform's own step lines get a little room past that (see writeStep).
type liveLog struct {
	f       *os.File
	nc      *nats.Conn
	subject string
	max     int64
	mu      sync.Mutex
}

// stepRoom is how far past its cap a log still takes the platform's step lines, so a
// truncated log still ends with how its deploy or run went.
const stepRoom = 64 << 10

// liveLog wraps f, opened O_APPEND, so its writes are also published on subject.
func (s *server) liveLog(f *os.File, subject string) *liveLog {
	return &liveLog{f: f, nc: s.nc, subject: subject, max: logFileMax()}
}

// Write appends p to the file and publishes what was written with its offset. Writes
// are serialized, so offsets match the file. Output past the cap is dropped (and
// reported as written, so whatever produces it carries on): the write that reaches the
// cap keeps what fits and adds a note.
func (l *liveLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	size, err := l.size()
	if err != nil {
		return 0, err
	}
	switch room := l.max - size; {
	case room <= 0:
		return len(p), nil
	case int64(len(p)) >= room:
		note := fmt.Sprintf("\n[output truncated: logs keep up to %s]\n", humanBytes(l.max))
		if _, err := l.append(size, append(p[:room:room], note...)); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return l.append(size, p)
}

// writeStep is Write for one of the platform's step lines, which still fits up to
// stepRoom past the cap.
func (l *liveLog) writeStep(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	size, err := l.size()
	if err != nil {
		return 0, err
	}
	if size+int64(len(p)) > l.max+stepRoom {
		return len(p), nil
	}
	return l.append(size, p)
}

// size is how long the file is: where the next write lands.
func (l *liveLog) size() (int64, error) {
	info, err := l.f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// append writes p at the end of the file, which is at offset, and publishes it.
func (l *liveLog) append(offset int64, p []byte) (int, error) {
	n, err := l.f.Write(p) // the file is opened O_APPEND: this lands at offset
	if n > 0 && l.nc != nil {
		b, _ := json.Marshal(logChunk{Offset: offset, Text: string(p[:n])})
		l.nc.Publish(l.subject, b)
	}
	return n, err
}

// deployLogSubject is the NATS subject of a deployment's log.
func deployLogSubject(id string) string { return "tarmac.logs.deploy." + id }

// runLogSubject is the NATS subject of a job run's log.
func runLogSubject(id string) string { return "tarmac.logs.run." + id }

// serviceLogSubject is the NATS subject of a service's live output.
func serviceLogSubject(id string) string { return "tarmac.logs.svc." + id }

// streamClient is one WebSocket stream: its outbox and its subscriptions.
type streamClient struct {
	ctx    context.Context // the request's: its principal authorizes subscriptions
	live   *liveConn       // rechecked before each subscription (live.go)
	out    chan streamMsg
	lagged bool
	mu     sync.Mutex        // guards lagged
	subsMu sync.Mutex        // guards subs
	subs   map[string]func() // topic → unsubscribe
}

// drop ends the client's subscription to topic, if it has one. The caller holds subsMu.
func (c *streamClient) drop(topic string) {
	if unsub, ok := c.subs[topic]; ok {
		unsub()
		delete(c.subs, topic)
	}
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

// streamHub is who's subscribed to what: topic → its clients. It's safe for concurrent
// use.
type streamHub struct {
	mu     sync.RWMutex
	topics map[string]map[*streamClient]bool
}

// add subscribes c to topic.
func (h *streamHub) add(topic string, c *streamClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.topics[topic] == nil {
		h.topics[topic] = map[*streamClient]bool{}
	}
	h.topics[topic][c] = true
}

// remove unsubscribes c from topic.
func (h *streamHub) remove(topic string, c *streamClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.topics[topic], c)
	if len(h.topics[topic]) == 0 {
		delete(h.topics, topic)
	}
}

// watched reports whether any client is subscribed to any of topics.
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

// publish queues m, on topic, for every client subscribed to it.
func (h *streamHub) publish(topic string, m streamMsg) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	m.Topic = topic
	for c := range h.topics[topic] {
		c.send(m)
	}
}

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
	case "service_ops":
		o, err := s.getOp(ctx, id)
		if err != nil {
			return
		}
		msg := streamMsg{Type: "state", Data: map[string]any{"kind": "op", "op": o}}
		s.hub.publish("op:"+id, msg)
		s.hub.publish("service:"+o.ServiceID, msg)
	case "backups":
		b, err := s.getBackup(ctx, id)
		if err != nil {
			return
		}
		s.hub.publish("service:"+b.ServiceID, streamMsg{Type: "state", Data: map[string]any{"kind": "backup", "backup": b}})
	}
}

// envOfService is the ID of a service's environment, or "" if it can't be found.
func (s *server) envOfService(ctx context.Context, serviceID string) string {
	var env string
	s.db.QueryRow(ctx, `SELECT environment_id FROM services WHERE id = $1`, serviceID).Scan(&env)
	return env
}
