// Waking sleeping apps: the first request for one asks the API to start it, and the
// requests that come in meanwhile wait for that same wake instead of asking again. How
// many may wait on one app is capped, so a flood of requests to a sleeping app can't
// pile up goroutines and connections at the edge.

package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// wakeTimeout is how long a request waits for a sleeping app to wake.
const wakeTimeout = 90 * time.Second

// errWakeBusy refuses a request for an app that already has as many requests waiting
// for it to wake as are allowed.
var errWakeBusy = errors.New("too many requests are waiting for it to wake")

// waker asks the API to wake sleeping apps, and holds requests until they're up.
type waker struct {
	ask        func(service string) ([]byte, error) // asks the API to wake a service; its answer
	maxWaiters int                                  // requests one app's wake may hold

	mu    sync.Mutex
	calls map[string]*wakeCall // by service, while waking
}

// wakeCall is one wake in progress, which every request for its app waits on.
type wakeCall struct {
	done    chan struct{} // closed once it's answered
	route   *liveRoute
	err     error
	waiters int
}

// newWaker wakes apps through the API over nc, holding at most maxWaiters requests per
// app while one wakes.
func newWaker(nc *nats.Conn, maxWaiters int) *waker {
	return &waker{maxWaiters: maxWaiters, calls: map[string]*wakeCall{}, ask: func(service string) ([]byte, error) {
		msg, err := nc.Request("tarmac.wake", []byte(service), wakeTimeout)
		if err != nil {
			return nil, err
		}
		return msg.Data, nil
	}}
}

// wake returns the route of a woken app, or nil with the problem, for the log. Requests
// for an app that's already waking wait for that wake; one over the cap gets errWakeBusy
// at once, and one whose client leaves stops waiting.
func (wk *waker) wake(ctx context.Context, rt *liveRoute) (*liveRoute, error) {
	wk.mu.Lock()
	c := wk.calls[rt.Service]
	if c == nil {
		c = &wakeCall{done: make(chan struct{})}
		wk.calls[rt.Service] = c
		go wk.run(rt.Service, c)
	}
	if c.waiters >= wk.maxWaiters {
		wk.mu.Unlock()
		return nil, errWakeBusy
	}
	c.waiters++
	wk.mu.Unlock()
	defer func() {
		wk.mu.Lock()
		c.waiters--
		wk.mu.Unlock()
	}()
	select {
	case <-c.done:
		return c.route, c.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// run asks the API to wake service once, for every request waiting on c.
func (wk *waker) run(service string, c *wakeCall) {
	data, err := wk.ask(service)
	if err != nil {
		c.err = errors.New("the platform didn't answer: " + err.Error())
	} else {
		c.route, c.err = wokenRoute(data)
	}
	wk.mu.Lock()
	delete(wk.calls, service)
	wk.mu.Unlock()
	close(c.done)
}

// wokenRoute is the route the API answered a wake with, or why it couldn't wake it.
func wokenRoute(data []byte) (*liveRoute, error) {
	if text, ok := strings.CutPrefix(string(data), "error: "); ok {
		return nil, errors.New(text)
	}
	woken := parseRoute(data)
	if woken == nil || woken.Sleeping || len(woken.Targets) == 0 {
		return nil, errors.New("it has no replicas to wake")
	}
	return woken, nil
}
