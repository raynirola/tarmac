package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// The Docker Engine API, spoken directly over each node's socket: no docker CLI process
// per call (~30ms each, plus a process per followed log), and a command's secrets go in
// the request body, never in any process's arguments or environment.

// engineAPIVersion is the API version tarmac speaks (Docker 25 and later).
const engineAPIVersion = "v1.44"

type engineClient struct {
	hc   *http.Client
	host string // its DOCKER_HOST, for diagnostics
}

var engineClients sync.Map // socket → *engineClient

// engineOf is the API client for node n's Docker, one per socket, keeping connections.
func engineOf(n *node) *engineClient {
	host := n.dockerHost
	if host == "" {
		host = cmpOr(os.Getenv("DOCKER_HOST"), "unix:///var/run/docker.sock")
	}
	if c, ok := engineClients.Load(host); ok {
		return c.(*engineClient)
	}
	network, addr := "unix", strings.TrimPrefix(host, "unix://")
	if a, ok := strings.CutPrefix(host, "tcp://"); ok {
		network, addr = "tcp", a
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     30 * time.Second, // the tunnel may drop; don't hold on to its connections long
	}
	c, _ := engineClients.LoadOrStore(host, &engineClient{hc: &http.Client{Transport: tr}, host: host})
	return c.(*engineClient)
}

// engineError is the daemon refusing a request. Its text is the CLI's, which callers match on.
type engineError struct {
	Status  int
	Message string
}

func (e *engineError) Error() string { return "Error response from daemon: " + e.Message }

func isEngineStatus(err error, status int) bool {
	var e *engineError
	return errors.As(err, &e) && e.Status == status
}

// linkError is the connection to a node's Docker failing, not the request: worth waiting out.
type linkError struct{ err error }

func (e *linkError) Error() string { return "error during connect: " + e.err.Error() }
func (e *linkError) Unwrap() error { return e.err }

func isLinkError(err error) bool {
	var l *linkError
	return errors.As(err, &l)
}

// exitError is a command that ran and exited non-zero.
type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }
func (e *exitError) ExitCode() int { return e.code }

func (c *engineClient) request(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	u := "http://docker/" + engineAPIVersion + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &linkError{err}
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var m struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(b, &m) != nil || m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
		}
		return nil, &engineError{resp.StatusCode, m.Message}
	}
	return resp, nil
}

// callTimeout bounds a request that should answer promptly (all but waiting for an exit
// and streams): one sent into a link that went quiet would otherwise wait forever.
const callTimeout = 3 * time.Minute

// call makes a request and decodes its JSON answer into out (if not nil).
func (c *engineClient) call(ctx context.Context, method, path string, q url.Values, body, out any) error {
	outer := ctx
	if !strings.HasSuffix(path, "/wait") {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, callTimeout)
		defer cancel()
		defer track(method+" "+path+" via "+c.host, false)() // stalls.go
	}
	resp, err := c.request(ctx, method, path, q, body)
	if err != nil {
		if outer.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return &linkError{fmt.Errorf("%s %s: no answer in %s", method, path, callTimeout)}
		}
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
	} else {
		err = json.NewDecoder(resp.Body).Decode(out)
	}
	if err != nil && outer.Err() == nil && (ctx.Err() != nil || errors.Is(err, io.ErrUnexpectedEOF) || isConnReset(err)) {
		return &linkError{err}
	}
	return err
}

func isConnReset(err error) bool {
	var op *net.OpError
	return errors.As(err, &op)
}

// stream makes a request whose answer is a container's output and copies it to stdout
// and stderr, split apart if the daemon multiplexed it.
func (c *engineClient) stream(ctx context.Context, method, path string, q url.Values, body any, stdout, stderr io.Writer) error {
	resp, err := c.request(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Raw only when it says so; but an exec's output says raw-stream while multiplexed
	// (Docker 29, without a TTY, which tarmac's execs never have).
	if resp.Header.Get("Content-Type") == "application/vnd.docker.raw-stream" && !strings.HasPrefix(path, "/exec/") {
		_, err = io.Copy(stdout, resp.Body)
	} else {
		err = demux(resp.Body, stdout, stderr)
	}
	if err != nil && ctx.Err() == nil && (errors.Is(err, io.ErrUnexpectedEOF) || isConnReset(err)) {
		return &linkError{err}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// demux splits Docker's multiplexed stream: frames of an 8-byte header (stream, 0, 0, 0,
// big-endian length) and that many bytes.
func demux(r io.Reader, stdout, stderr io.Writer) error {
	var h [8]byte
	for {
		if _, err := io.ReadFull(r, h[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		w := stdout
		if h[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(h[4:]))); err != nil {
			return err
		}
	}
}

// nodeFor is the node a request goes to: the context's, else wherever the named
// containers or volumes are (the local node if none is known), as dockerCmd picks.
func nodeFor(ctx context.Context, names ...string) *node {
	if n := nodeFrom(ctx); n != nil {
		return n
	}
	return fleet.locate(names)
}

// onNode runs fn against node n's API, waiting out a dropped link and trying again, at
// most twice, as docker() does for CLI commands.
func onNode(ctx context.Context, n *node, fn func(*engineClient) error) error {
	for attempt := 0; ; attempt++ {
		err := fn(engineOf(n))
		if err == nil || attempt == 2 || !isLinkError(err) {
			return err
		}
		if !waitForNode(ctx, n, nodeWait) {
			return unreachable(n, err)
		}
		slog.Warn("a node's link dropped mid-request; retrying", "node", n.ID, "attempt", attempt+2)
	}
}

// filters is the API's filter query: {"label": ["k=v"]}.
func filters(kv ...string) url.Values {
	f := map[string][]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			f[kv[i]] = append(f[kv[i]], kv[i+1])
		}
	}
	if len(f) == 0 {
		return url.Values{}
	}
	b, _ := json.Marshal(f)
	return url.Values{"filters": {string(b)}}
}

func ping(ctx context.Context, n *node) error {
	return engineOf(n).call(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}
