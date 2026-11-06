// Following deployments and services over the platform's WebSocket stream (GET
// /v1/stream), instead of polling. Callers fall back to polling if it can't connect.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// streamMsg is one message from the stream: a topic's state, a log chunk (Text,
// at Offset), or an error.
type streamMsg struct {
	Topic  string          `json:"topic"`
	Type   string          `json:"type"`
	Data   json.RawMessage `json:"data"`
	Offset *int64          `json:"offset"`
	Text   string          `json:"text"`
	Error  string          `json:"error"`
}

// stream is an open connection to the platform's WebSocket stream.
type stream struct{ c *websocket.Conn }

// openStream connects with the CLI's credentials (http.DefaultClient adds them).
func openStream(ctx context.Context) (*stream, error) {
	u := "ws" + strings.TrimPrefix(apiURL, "http") + "/v1/stream"
	c, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: http.DefaultClient})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(4 << 20)
	return &stream{c}, nil
}

// subscribe asks for a topic's messages, from offset in its log.
func (s *stream) subscribe(ctx context.Context, topic string, offset int64) error {
	b, _ := json.Marshal(map[string]any{"subscribe": topic, "offset": offset})
	return s.c.Write(ctx, websocket.MessageText, b)
}

// read blocks until the next message arrives or ctx ends.
func (s *stream) read(ctx context.Context) (streamMsg, error) {
	var m streamMsg
	_, b, err := s.c.Read(ctx)
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	return m, err
}

// close closes the connection normally.
func (s *stream) close() { s.c.Close(websocket.StatusNormalClosure, "") }

// followStream prints a deployment's log as it's written until the deployment settles,
// and returns the settled deployment.
// printed counts the log bytes written, so a fallback to polling can carry on from there.
func followStream(d deployment, printed *int64) (deployment, error) {
	ctx := context.Background()
	st, err := openStream(ctx)
	if err != nil {
		return d, err
	}
	defer st.close()
	if err := st.subscribe(ctx, "deployment:"+d.ID, 0); err != nil {
		return d, err
	}
	if err := st.subscribe(ctx, "deploy-logs:"+d.ID, 0); err != nil {
		return d, err
	}
	var settledAt time.Time
	for {
		rctx, cancel := context.WithTimeout(ctx, time.Minute)
		if !settledAt.IsZero() { // settled: the last lines may still be on their way
			cancel()
			rctx, cancel = context.WithDeadline(ctx, settledAt.Add(500*time.Millisecond))
		}
		m, err := st.read(rctx)
		cancel()
		if err != nil {
			if !settledAt.IsZero() {
				return d, nil
			}
			if rctx.Err() != nil { // a quiet minute: still connected, keep waiting
				continue
			}
			return d, err
		}
		switch m.Type {
		case "log":
			os.Stdout.WriteString(m.Text)
			*printed += int64(len(m.Text))
		case "state":
			var s struct{ Deployment deployment }
			if json.Unmarshal(m.Data, &s) == nil && s.Deployment.ID == d.ID {
				d = s.Deployment
				if !inProgress(d.Status) && settledAt.IsZero() {
					settledAt = time.Now()
				}
			}
		case "error":
			return d, fmt.Errorf("%s", m.Error)
		}
	}
}

// waitService waits for a service to leave "provisioning", printing a dot per update,
// and returns its final status and error.
func waitService(t target) (status, errMsg string, err error) {
	var svc struct{ ID, Status, Error string }
	if err := getJSON(t.servicePath(), &svc); err != nil {
		return "", "", err
	}
	ctx := context.Background()
	st, err := openStream(ctx)
	if err != nil {
		return "", "", err
	}
	defer st.close()
	if err := st.subscribe(ctx, "service:"+svc.ID, 0); err != nil {
		return "", "", err
	}
	for {
		m, err := st.read(ctx)
		if err != nil {
			return "", "", err
		}
		if m.Type == "error" {
			return "", "", fmt.Errorf("%s", m.Error)
		}
		var s struct {
			Kind    string
			Service struct{ Status, Error string }
		}
		if m.Type != "state" || json.Unmarshal(m.Data, &s) != nil || s.Kind != "service" {
			continue
		}
		if s.Service.Status != "provisioning" {
			return s.Service.Status, s.Service.Error, nil
		}
		if s.Service.Error != "" { // a retry, with why
			fmt.Printf("\n  %s", s.Service.Error)
		}
		fmt.Print(".")
	}
}
