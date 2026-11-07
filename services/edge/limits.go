// The edge's limits, so slow or abusive clients can't take routing down for every app:
// server timeouts that leave long-lived websockets and streamed responses alone, a cap
// on header size, a deadline and a minimum rate for request bodies, a deadline on
// responses a client stops reading, a time limit on apps answering, a cap on HTTP/2
// streams per connection, and caps on open connections and requests in flight (caps.go).
// Each can be tuned from the environment (see .env.example).

package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"
)

// limits are the edge's server limits.
type limits struct {
	ReadHeader     time.Duration // to read a request's headers (and finish a TLS handshake)
	Idle           time.Duration // a keep-alive connection waits for its next request
	Stall          time.Duration // the longest a request body or a response may stall
	BodyMinRate    int           // bytes a second a body must average once it's had Stall
	ResponseHeader time.Duration // an app has to start answering; 0 waits forever
	MaxHeaderBytes int
	MaxStreams     int // HTTP/2 requests at once on one connection

	// Each connection and each request in flight may hold a file descriptor (a request,
	// one to an app), so by default each total is a quarter of the fd limit.
	MaxConns         int // open connections in all
	MaxConnsPerIP    int // from one client
	MaxRequests      int // requests in flight in all
	MaxRequestsPerIP int // from one client
	MaxRequestsApp   int // waiting on one app
	MaxRequestsAppIP int // waiting on one app from one client
	FDLimit          int // the process's fd limit, 0 if unknown

	// While a connection cap is full, a connection that hasn't sent a whole first
	// request in this long may be closed to make way for a newcomer.
	NewConnGrace time.Duration
}

// defaultTotal is each total cap when the fd limit is unknown.
const defaultTotal = 4096

// limitsFromEnv reads the limits from EDGE_* variables, with defaults that suit a
// proxy: a short header timeout, no overall read or write timeout (websockets and
// streamed responses can last as long as they like) and a deadline only while a body
// or response stalls. fds is the process's fd limit (0 if unknown).
func limitsFromEnv(getenv func(string) string, fds int) limits {
	total := defaultTotal
	if fds > 0 {
		total = min(max(fds/4, 64), 1<<16)
	}
	l := limits{
		ReadHeader:     envDuration(getenv, "EDGE_READ_HEADER_TIMEOUT", 10*time.Second),
		Idle:           envDuration(getenv, "EDGE_IDLE_TIMEOUT", 2*time.Minute),
		Stall:          envDuration(getenv, "EDGE_BODY_IDLE_TIMEOUT", time.Minute),
		BodyMinRate:    envInt(getenv, "EDGE_BODY_MIN_RATE", 1024),
		ResponseHeader: envDuration(getenv, "EDGE_RESPONSE_HEADER_TIMEOUT", 5*time.Minute),
		MaxHeaderBytes: envInt(getenv, "EDGE_MAX_HEADER_BYTES", 64<<10),
		MaxStreams:     envInt(getenv, "EDGE_MAX_STREAMS", 64),
		MaxConns:       envInt(getenv, "EDGE_MAX_CONNS", total),
		MaxRequests:    envInt(getenv, "EDGE_MAX_REQUESTS", total),
		FDLimit:        fds,
	}
	l.NewConnGrace = envDuration(getenv, "EDGE_NEW_CONN_GRACE", defaultNewConnGrace)
	l.MaxConnsPerIP = envInt(getenv, "EDGE_MAX_CONNS_PER_IP", clientShare(l.MaxConns))
	l.MaxRequestsPerIP = envInt(getenv, "EDGE_MAX_REQUESTS_PER_IP", clientShare(l.MaxRequests))
	l.MaxRequestsApp = envInt(getenv, "EDGE_MAX_REQUESTS_PER_APP", max(l.MaxRequests/4, 1))
	l.MaxRequestsAppIP = envInt(getenv, "EDGE_MAX_REQUESTS_PER_APP_PER_IP",
		min(l.MaxRequestsPerIP, max(l.MaxRequestsApp/32, min(4, l.MaxRequestsApp))))
	return l
}

// clientShare is the default cap per client for a total: a sixty-fourth of it, so it
// takes 64 clients (in 16 networks, each holding four clients' worth) to fill, but at
// most 64 (plenty for one browser, or an office behind one address) and, for a small
// total, at least 16 (or all of it).
func clientShare(total int) int {
	return min(64, max(total/64, min(16, total)))
}

// tight reports whether the connection and request caps add up to more than three
// quarters of the fd limit, leaving too little for the edge's own files and its idle
// connections to apps.
func (l limits) tight() bool {
	return l.FDLimit > 0 && l.MaxConns+l.MaxRequests > l.FDLimit*3/4
}

// envDuration is the duration in variable key (like 30s), or fallback when it's unset or
// not a duration. 0 turns the limit off.
func envDuration(getenv func(string) string, key string, fallback time.Duration) time.Duration {
	v := getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		slog.Warn("ignoring an invalid duration", "var", key, "value", v)
		return fallback
	}
	return d
}

// envInt is the positive number in variable key, or fallback when it's unset or not one.
func envInt(getenv func(string) string, key string, fallback int) int {
	v := getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		slog.Warn("ignoring an invalid number", "var", key, "value", v)
		return fallback
	}
	return n
}

// newServer is an HTTP server for handler with the limits' timeouts, its connections
// noted in conns (so idle ones can make way). It sets no ReadTimeout or WriteTimeout:
// those would cut off uploads, websockets and streamed responses, so bodies and
// responses get the stall deadlines of withStallLimits instead. Go applies
// ReadHeaderTimeout to the TLS handshake as well.
func (l limits) newServer(addr string, handler http.Handler, conns *connCaps) *http.Server {
	srv := &http.Server{
		Addr:              addr,
		Handler:           withStallLimits(l, handler),
		ReadHeaderTimeout: l.ReadHeader,
		IdleTimeout:       l.Idle,
		MaxHeaderBytes:    l.MaxHeaderBytes,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: l.MaxStreams},
	}
	if conns != nil {
		srv.ConnState = conns.connState
	}
	return srv
}

// withStallLimits gives each read of a request body a deadline of l.Stall and, once a
// body has had that long, a minimum rate (l.BodyMinRate) over the time spent waiting
// for it: a client that trickles a body (or stops sending one) is cut off, while one
// that keeps sending can upload for as long as it takes. Each write of the response gets
// the same deadline, so a client that stops reading is cut off too, while a response
// that pauses between writes (a stream of events) isn't. A Stall of 0 leaves bodies and
// responses alone.
//
// Each deadline is set just before its read, write or flush and cleared as soon as it
// returns, so only an operation that's actually blocked is timed. That matters over
// HTTP/2, where a stream's deadline is a timer that resets the stream when it fires
// whether or not anything is waiting: a deadline left behind would kill a response that
// pauses between writes (server-sent events, long polls, following logs) or a body the
// app is slow to read.
func withStallLimits(l limits, h http.Handler) http.Handler {
	if l.Stall <= 0 {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = &idleBody{ReadCloser: r.Body, rc: rc, idle: l.Stall, minRate: l.BodyMinRate}
		}
		h.ServeHTTP(&stallWriter{ResponseWriter: w, rc: rc, stall: l.Stall}, r)
		rc.SetWriteDeadline(time.Time{}) // the server finishes the response, and the connection may carry more
	})
}

// errBodyTooSlow ends a request body that comes in slower than the minimum rate.
var errBodyTooSlow = errors.New("the request body is arriving too slowly")

// idleBody is a request body whose every read has a deadline, and which must keep up a
// minimum rate.
type idleBody struct {
	io.ReadCloser
	rc      *http.ResponseController
	idle    time.Duration
	minRate int // bytes a second, once idle has passed; 0 for none

	read   int64         // bytes so far
	waited time.Duration // time spent waiting for them
}

// Read sets the read deadline, reads, and clears it again. The deadline is idle from
// now, or sooner where the body would fall below its minimum rate: in all it may make
// its client wait idle, plus a second for every minRate bytes it has sent. Clearing it
// matters: the server goes on reading the connection to notice a client that goes
// away, and over HTTP/2 a deadline left behind fires while the app is slow to read.
func (b *idleBody) Read(p []byte) (int, error) {
	wait := b.idle
	if b.minRate > 0 {
		earned := time.Duration(float64(b.read) / float64(b.minRate) * float64(time.Second))
		wait = min(wait, b.idle+earned-b.waited)
	}
	if wait <= 0 {
		b.rc.SetReadDeadline(time.Time{})
		return 0, errBodyTooSlow
	}
	start := time.Now()
	b.rc.SetReadDeadline(start.Add(wait))
	n, err := b.ReadCloser.Read(p)
	b.rc.SetReadDeadline(time.Time{})
	b.waited += time.Since(start)
	b.read += int64(n)
	return n, err
}

// stallWriter is a response whose every write and flush has a deadline. Unwrap lets the
// proxy hijack connections for websockets, which then have none.
type stallWriter struct {
	http.ResponseWriter
	rc    *http.ResponseController
	stall time.Duration
}

// Write writes p, giving the client stall to take it.
func (w *stallWriter) Write(p []byte) (int, error) {
	w.rc.SetWriteDeadline(time.Now().Add(w.stall))
	defer w.rc.SetWriteDeadline(time.Time{})
	return w.ResponseWriter.Write(p)
}

// FlushError flushes what's written, giving the client stall to take it.
func (w *stallWriter) FlushError() error {
	w.rc.SetWriteDeadline(time.Now().Add(w.stall))
	defer w.rc.SetWriteDeadline(time.Time{})
	return w.rc.Flush()
}

// Flush is FlushError for handlers that want an http.Flusher.
func (w *stallWriter) Flush() { w.FlushError() }

// Unwrap returns the wrapped ResponseWriter.
func (w *stallWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// osLimits is limitsFromEnv for the process's environment and fd limit.
func osLimits() limits { return limitsFromEnv(os.Getenv, fdLimit()) }
