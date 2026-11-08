// The Engine API client: one per daemon, keeping its connections, with requests that
// decode JSON answers (Call), stream a container's output (Stream, in stream.go), or
// hand back the raw response (Request). Errors are in errors.go.

package dockerapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// APIVersion is the API version the client speaks (Docker 25 and later).
const APIVersion = "v1.44"

// CallTimeout bounds a request that should answer promptly (all but waiting for an exit
// and streams): one sent into a link that went quiet would otherwise wait forever.
const CallTimeout = 3 * time.Minute

// Tracker notes a request in progress, for stall diagnostics, until the func it returns
// is called.
type Tracker func(what string) (done func())

// Client is the API client for one daemon. It's safe for concurrent use.
type Client struct {
	hc    *http.Client
	host  string // its DOCKER_HOST, for diagnostics
	track Tracker
}

// New is a client for the daemon at host, a DOCKER_HOST (unix:///path or tcp://addr).
// track, if not nil, is told of each Call that should answer promptly while it waits.
func New(host string, track Tracker) *Client {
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
	return &Client{hc: &http.Client{Transport: tr}, host: host, track: track}
}

// Host is the DOCKER_HOST the client talks to.
func (c *Client) Host() string { return c.host }

// Request sends a request, with body (if not nil) as JSON, and returns the daemon's
// answer for the caller to read and close. A refusal (status 400 or more) is an *Error;
// a failure to reach the daemon is a *LinkError, or ctx's error if ctx ended.
func (c *Client) Request(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	return c.RequestWithHeader(ctx, method, path, q, nil, body)
}

// RequestWithHeader is Request with header's fields added to the request, such as
// X-Registry-Auth for a push or a pull.
func (c *Client) RequestWithHeader(ctx context.Context, method, path string, q url.Values, header http.Header, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	u := "http://docker/" + APIVersion + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &LinkError{err}
	}
	if resp.StatusCode >= 400 {
		return nil, refusal(resp)
	}
	return resp, nil
}

// refusal is the *Error for a response the daemon refused, closing its body.
func refusal(resp *http.Response) error {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &m) != nil || m.Message == "" {
		m.Message = strings.TrimSpace(string(b))
	}
	return &Error{resp.StatusCode, m.Message}
}

// Call makes a request and decodes its JSON answer into out (if not nil). Every request
// but a wait for an exit (a path ending /wait) is bounded by CallTimeout; one that times
// out, or whose answer is cut off, is a *LinkError unless ctx itself ended.
func (c *Client) Call(ctx context.Context, method, path string, q url.Values, body, out any) error {
	outer := ctx
	if !strings.HasSuffix(path, "/wait") {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, CallTimeout)
		defer cancel()
		if c.track != nil {
			defer c.track(method + " " + path + " via " + c.host)()
		}
	}
	resp, err := c.Request(ctx, method, path, q, body)
	if err != nil {
		if outer.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return &LinkError{fmt.Errorf("%s %s: no answer in %s", method, path, CallTimeout)}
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
		return &LinkError{err}
	}
	return err
}

// Ping asks the daemon whether it answers (GET /_ping).
func (c *Client) Ping(ctx context.Context) error {
	return c.Call(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

// Filters is the API's filter query, {"label": ["k=v"]}, from key, value pairs; pairs
// with an empty value are left out, and none leaves an empty query.
func Filters(kv ...string) url.Values {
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
