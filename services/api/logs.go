// App logs: every platform container's output (apps, workers, job runs, databases) is
// collected into ClickHouse and kept 7 days, so it can be searched across deployments,
// replicas and services, including containers that are long gone.
//
// A collector follows each running container labelled tarmac.service with docker logs,
// resuming where it left off (by timestamp) after an API restart or a container restart.
// Like the other telemetry, it's best effort: if ClickHouse is down, lines are dropped.
// Lines wait in a queue that's fair between workspaces and their services
// (logs_queue.go), so a noisy one only loses its own.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// How much of a line is kept, and how many lines go to ClickHouse at once at most.
const (
	maxLogLine  = 8 << 10 // longer lines are cut
	logBatchMax = 5000
)

// appLogsSchema is the app_logs table: a line per row, kept 7 days.
var appLogsSchema = `CREATE TABLE IF NOT EXISTS app_logs (
	ts DateTime64(9), service_id String, deployment_id String, run_id String, container String,
	stream LowCardinality(String), line String,
	INDEX line_tokens lower(line) TYPE tokenbf_v1(32768, 3, 0) GRANULARITY 4
) ENGINE = MergeTree ORDER BY (service_id, ts) TTL toDateTime(ts) + INTERVAL 7 DAY`

// logLine is one line of a container's output, and what the container belongs to.
type logLine struct {
	TS         time.Time `json:"ts"`
	Service    string    `json:"service_id"`
	Deployment string    `json:"deployment_id"`
	Run        string    `json:"run_id"`
	Container  string    `json:"container"`
	Stream     string    `json:"stream"`
	Line       string    `json:"line"`

	Workspace    string `json:"-"` // the service's, for sharing the queue fairly
	droppedCount int    // on the queue's note of dropped lines: how many
}

// logCollector follows the platform's containers on every node and ships their lines.
type logCollector struct {
	s     *server
	queue *logQueue
	mu    sync.Mutex
	tails map[string]bool // containers being followed
}

// collectLogs collects every platform container's output into ClickHouse, looking for
// new containers every 3 seconds, for as long as the API runs.
func (s *server) collectLogs() {
	c := &logCollector{s: s, queue: newLogQueue(logLinesPerSecond(), logBatchMax, int(logQueueLines())), tails: map[string]bool{}}
	go c.ship()
	for {
		c.scan()
		time.Sleep(3 * time.Second)
	}
}

// scan starts following containers that aren't followed yet, on every node.
func (c *logCollector) scan() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	onEachNode(ctx, c.scanNode)
}

// scanNode starts following the context's node's running containers labelled
// tarmac.service that aren't followed yet, recording where each is.
func (c *logCollector) scanNode(ctx context.Context) {
	list, err := runner.List(ctx, "tarmac.service", false)
	if err != nil {
		return
	}
	for _, in := range list {
		f := []string{in.Name, in.Labels["tarmac.service"], in.Labels["tarmac.deployment"], in.Labels["tarmac.run"]}
		c.mu.Lock()
		following := c.tails[f[0]]
		if !following {
			c.tails[f[0]] = true
		}
		c.mu.Unlock()
		if !following {
			fleet.record(f[0], nodeOrLocal(ctx))
			go c.follow(logLine{Container: f[0], Service: f[1], Deployment: f[2], Run: f[3]})
		}
	}
}

// follow streams one container's output until it stops.
func (c *logCollector) follow(meta logLine) {
	defer func() {
		c.mu.Lock()
		delete(c.tails, meta.Container)
		c.mu.Unlock()
	}()
	since := c.lastSeen(meta.Container)
	meta.Workspace = c.workspaceOf(meta.Service)
	var wg sync.WaitGroup
	var problem atomic.Value // the first line that wasn't log output
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	for stream, r := range map[string]io.Reader{"stdout": outR, "stderr": errR} {
		wg.Go(func() {
			c.read(meta, stream, r, since, &problem)
			io.Copy(io.Discard, r) // a line too long to scan mustn't stall the other stream
		})
	}
	err := runner.FollowLogs(context.Background(), meta.Container, since, outW, errW) // on the container's node
	outW.Close()
	errW.Close()
	wg.Wait()
	if err != nil {
		p, _ := problem.Load().(string)
		slog.Warn("following a container's logs stopped", "container", meta.Container, "node", fleet.nodeOf(meta.Container).ID, "err", err, "line", p)
	}
}

// workspaceOf is the workspace of service id, or "" if it can't be told (the queue
// then treats the service as a workspace of its own).
func (c *logCollector) workspaceOf(id string) string {
	if c.s.keys == nil || id == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, err := c.s.keys.workspaceOf(ctx, scopeService, id)
	if err != nil {
		return ""
	}
	return ws
}

// read queues one stream's timestamped lines newer than since, cut to maxLogLine, and
// publishes each for live tails (which follow one service each, so whatever the queue
// drops is still shown live). A line that isn't log output is noted in problem (the
// first only); lines are dropped rather than wait for a full queue.
func (c *logCollector) read(meta logLine, stream string, r io.Reader, since time.Time, problem *atomic.Value) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		ts, text, ok := strings.Cut(sc.Text(), " ")
		t, err := time.Parse(time.RFC3339Nano, ts)
		if !ok || err != nil {
			problem.CompareAndSwap(nil, sc.Text())
			continue
		}
		if !t.After(since) { // --since is inclusive; the last line seen is already stored
			continue
		}
		if len(text) > maxLogLine {
			text = text[:maxLogLine]
		}
		l := meta
		l.TS, l.Stream, l.Line = t.UTC(), stream, text
		c.queue.push(l, time.Now())
		if c.s.nc != nil { // live tail for stream subscribers (realtime.go)
			c.s.nc.Publish(serviceLogSubject(meta.Service), []byte(text+"\n"))
		}
	}
}

// lastSeen is the newest stored line from a container, to resume after it. If that
// can't be told, it's now: a gap is better than storing the container's history twice.
func (c *logCollector) lastSeen(container string) time.Time {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var t time.Time
	err := c.s.chQuery(ctx, `SELECT toString(max(ts)) AS last FROM app_logs WHERE container = {c:String} AND ts > now() - INTERVAL 7 DAY`,
		map[string]string{"c": container}, func(line []byte) error {
			var r struct {
				Last string `json:"last"`
			}
			if err := json.Unmarshal(line, &r); err != nil {
				return err
			}
			if !strings.HasPrefix(r.Last, "1970") {
				var err error
				t, err = time.Parse("2006-01-02 15:04:05.999999999", r.Last)
				return err
			}
			return nil
		})
	if err != nil {
		slog.Warn("finding where a container's logs left off; collecting from now", "container", container, "err", err)
		return time.Now().UTC()
	}
	return t
}

// ship batches lines into ClickHouse every 2 seconds, or as soon as a full batch waits.
func (c *logCollector) ship() {
	tick := time.NewTicker(2 * time.Second)
	for {
		select {
		case <-c.queue.full:
		case <-tick.C:
		}
		for {
			lines := c.queue.take(logBatchMax, time.Now())
			if len(lines) > 0 {
				c.insertLines(lines)
			}
			if len(lines) < logBatchMax {
				break
			}
		}
	}
}

// insertLines stores lines in ClickHouse, or logs that they were dropped.
func (c *logCollector) insertLines(lines []logLine) {
	batch := make([][]byte, 0, len(lines))
	for _, l := range lines {
		row, _ := json.Marshal(map[string]any{"ts": l.TS.Format("2006-01-02 15:04:05.000000000"), "service_id": l.Service,
			"deployment_id": l.Deployment, "run_id": l.Run, "container": l.Container, "stream": l.Stream, "line": l.Line})
		batch = append(batch, row)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.s.chInsert(ctx, "app_logs", batch); err != nil {
		slog.Warn("dropping app logs", "count", len(batch), "err", err)
	}
}

// --- search

// LogEntry is one line of output as log search returns it.
type LogEntry struct {
	TS          time.Time `json:"ts"`
	Service     string    `json:"service"`
	Environment string    `json:"environment"`
	Deployment  string    `json:"deployment,omitempty"`
	Run         string    `json:"run,omitempty"`
	Container   string    `json:"container"`
	Stream      string    `json:"stream"`
	Line        string    `json:"line"`
}

// logQuery is what a log search looks for.
type logQuery struct {
	Text       string        // case-insensitive substring; empty matches everything
	Since      time.Duration // how far back
	Stream     string        // stdout, stderr or empty
	Deployment string
	Before     time.Time // only lines older than this, to page back; zero is now
	Limit      int
}

// searchLogs finds lines from the given services, newest first: at most q.Limit, and
// no more than logPageBytes of text. When more lines match, next is where the next page
// starts (q.Before for it): the page then holds every line from the times it covers,
// so none are skipped between pages (unless more than a page shares one timestamp).
func (s *server) searchLogs(ctx context.Context, svcs []Service, q logQuery) (entries []LogEntry, next time.Time, err error) {
	if len(svcs) == 0 {
		return nil, time.Time{}, nil
	}
	byID := map[string]Service{}
	var ids []string
	for _, svc := range svcs {
		byID[svc.ID] = svc
		ids = append(ids, "'"+svc.ID+"'") // svc_<hex>: safe to quote
	}
	where := `service_id IN {ids:Array(String)} AND ts > now64() - INTERVAL {secs:UInt32} SECOND`
	params := map[string]string{"ids": "[" + strings.Join(ids, ",") + "]", "secs": strconv.Itoa(int(q.Since.Seconds())),
		"limit": strconv.Itoa(q.Limit + 1)} // one more tells there's more
	if q.Text != "" {
		where += ` AND positionCaseInsensitiveUTF8(line, {q:String}) > 0`
		params["q"] = q.Text
	}
	if q.Stream != "" {
		where += ` AND stream = {stream:String}`
		params["stream"] = q.Stream
	}
	if q.Deployment != "" {
		where += ` AND deployment_id = {dep:String}`
		params["dep"] = q.Deployment
	}
	if !q.Before.IsZero() {
		where += ` AND ts < {before:DateTime64(9)}`
		params["before"] = q.Before.UTC().Format("2006-01-02 15:04:05.000000000")
	}
	var out []LogEntry
	text, more := 0, false
	// Rows are at most q.Limit+1 lines of maxLogLine, and reading stops at a page of text.
	query := `SELECT ts, service_id, deployment_id, run_id, container, stream, line FROM app_logs WHERE ` + where +
		` ORDER BY ts DESC LIMIT {limit:UInt32}`
	err = s.chQuery(ctx, query, params, func(line []byte) error {
		var r struct {
			TS         string `json:"ts"`
			Service    string `json:"service_id"`
			Deployment string `json:"deployment_id"`
			Run        string `json:"run_id"`
			Container  string `json:"container"`
			Stream     string `json:"stream"`
			Line       string `json:"line"`
		}
		if err := json.Unmarshal(line, &r); err != nil {
			return err
		}
		if text += len(r.Line); len(out) == q.Limit || text > logPageBytes && len(out) > 0 {
			more = true
			return errEnoughLogs
		}
		t, _ := time.Parse("2006-01-02 15:04:05.999999999", r.TS)
		svc := byID[r.Service]
		out = append(out, LogEntry{TS: t.UTC(), Service: svc.Name, Environment: svc.env.Name, Deployment: r.Deployment, Run: r.Run,
			Container: logSource(svc, r.Container), Stream: r.Stream, Line: r.Line})
		return nil
	})
	if errors.Is(err, errEnoughLogs) {
		err = nil
	}
	if more {
		out, next = wholeTimes(out)
	}
	return out, next, err
}

// wholeTimes cuts a page of lines, newest first, that stops short of every match back
// to before the lines sharing its oldest timestamp, which may go on past it, and returns
// where the next page starts: the oldest timestamp left. A page that's all one timestamp
// is kept whole.
func wholeTimes(page []LogEntry) ([]LogEntry, time.Time) {
	if len(page) == 0 {
		return page, time.Time{}
	}
	oldest := page[len(page)-1].TS
	i := len(page)
	for i > 0 && page[i-1].TS.Equal(oldest) {
		i--
	}
	if i == 0 {
		return page, oldest
	}
	return page[:i], page[i-1].TS
}

// writeLogSearch answers with the lines a search found; X-Next-Before, when more lines
// match, is the before= of the next page.
func writeLogSearch(w http.ResponseWriter, entries []LogEntry, next time.Time) {
	if !next.IsZero() {
		w.Header().Set("X-Next-Before", next.UTC().Format(time.RFC3339Nano))
	}
	writeJSON(w, http.StatusOK, entries)
}

// errEnoughLogs stops reading search results once a response holds as much as it may.
var errEnoughLogs = errors.New("enough log lines")

// logSource names where a line came from as the user knows it: the service, or one of
// its read replicas, never the platform's own container name.
func logSource(svc Service, container string) string {
	if n, ok := strings.CutPrefix(container, "tarmac-"+svc.ID+"-r"); ok {
		if i, err := strconv.Atoi(n); err == nil {
			return fmt.Sprintf("%s replica %d", svc.Name, i+1)
		}
	}
	return svc.Name
}

// parseLogQuery reads ?q=&since=1h&stream=&deployment=&before=&limit= with sane bounds;
// before is a time (RFC 3339), like the oldest line of the last page.
func parseLogQuery(r *http.Request) (logQuery, error) {
	q := logQuery{Text: strings.TrimSpace(r.URL.Query().Get("q")), Stream: r.URL.Query().Get("stream"),
		Deployment: r.URL.Query().Get("deployment"), Since: time.Hour, Limit: 200}
	if v := r.URL.Query().Get("since"); v != "" {
		d, err := parseSince(v)
		if err != nil {
			return q, err
		}
		q.Since = d
	}
	if q.Stream != "" && q.Stream != "stdout" && q.Stream != "stderr" {
		return q, badRequestf("stream is stdout or stderr")
	}
	if v := r.URL.Query().Get("before"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return q, badRequestf("before is a time like 2026-01-02T15:04:05Z")
		}
		q.Before = t
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
		q.Limit = n
	}
	q.Limit = min(max(q.Limit, 1), 2000)
	return q, nil
}

// parseSince takes 30m, 6h, 2d (logs are kept 7 days).
func parseSince(v string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(v, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days < 1 {
			return 0, badRequestf("since is like 30m, 6h or 2d")
		}
		return min(time.Duration(days)*24*time.Hour, 7*24*time.Hour), nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, badRequestf("since is like 30m, 6h or 2d")
	}
	return min(d, 7*24*time.Hour), nil
}

// handleSearchServiceLogs searches one service's logs.
func (s *server) handleSearchServiceLogs(w http.ResponseWriter, r *http.Request) {
	q, err := parseLogQuery(r)
	var svc Service
	if err == nil {
		svc, err = s.pathService(r)
	}
	var entries []LogEntry
	var next time.Time
	if err == nil {
		entries, next, err = s.searchLogs(r.Context(), []Service{svc}, q)
	}
	if err != nil {
		writeErr(w, logsErr(err))
		return
	}
	writeLogSearch(w, entries, next)
}

// handleSearchEnvLogs searches every service in an environment.
func (s *server) handleSearchEnvLogs(w http.ResponseWriter, r *http.Request) {
	q, err := parseLogQuery(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	e, err := s.pathEnv(r)
	var svcs []Service
	if err == nil {
		svcs, err = s.listServices(r.Context(), e)
	}
	var entries []LogEntry
	var next time.Time
	if err == nil {
		entries, next, err = s.searchLogs(r.Context(), svcs, q)
	}
	if err != nil {
		writeErr(w, logsErr(err))
		return
	}
	writeLogSearch(w, entries, next)
}

// logsErr says log search is unavailable (its store is down, say), logging why; API
// errors pass through.
func logsErr(err error) error {
	var ae *apiError
	if errors.As(err, &ae) || errors.Is(err, errNotFound) {
		return err
	}
	slog.Warn("searching logs", "err", err)
	return &apiError{http.StatusServiceUnavailable, "log search isn't available right now; try again in a few minutes"}
}
