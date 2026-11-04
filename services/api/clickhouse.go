package main

// Network logs and metrics live in ClickHouse, which suits append-heavy, time-ordered
// data far better than Postgres. The API talks to it over HTTP and keeps 7 days.
//
// - access_logs: one row per request through the edge router, ingested from the NATS
//   subject "edge.access".
// - metrics: CPU, memory and network per container, sampled every 15s with docker stats.
// - app_logs: every platform container's output (see logs.go).
//
// All are best effort: if ClickHouse is down, rows are dropped and apps are unaffected.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

const metricsInterval = 15 * time.Second

var clickhouseSchema = []string{
	`CREATE TABLE IF NOT EXISTS access_logs (
		ts DateTime64(3), service_id String, deployment_id String, host String,
		method LowCardinality(String), path String, status UInt16, duration_ms Float32,
		bytes UInt64, client_ip String, upstream String, tls Bool
	) ENGINE = MergeTree ORDER BY (service_id, ts) TTL toDateTime(ts) + INTERVAL 7 DAY`,
	`CREATE TABLE IF NOT EXISTS metrics (
		ts DateTime, service_id String, deployment_id String, container String,
		cpu_pct Float32, mem_bytes UInt64, mem_limit UInt64, net_rx UInt64, net_tx UInt64
	) ENGINE = MergeTree ORDER BY (service_id, ts) TTL ts + INTERVAL 7 DAY`,
}

// chExec runs a statement. params fill {name:Type} placeholders, ClickHouse's own
// parameter binding, so values are never spliced into SQL.
func (s *server) chExec(ctx context.Context, query string, params map[string]string, body io.Reader) ([]byte, error) {
	u, err := url.Parse(s.chURL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("query", query)
	q.Set("output_format_json_quote_64bit_integers", "0")
	for k, v := range params {
		q.Set("param_"+k, v)
	}
	u.RawQuery = q.Encode()
	user := u.User
	u.User = nil
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), body)
	if err != nil {
		return nil, err
	}
	if user != nil {
		pass, _ := user.Password()
		req.SetBasicAuth(user.Username(), pass)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("clickhouse: %s", bytes.TrimSpace(out))
	}
	return out, err
}

// chQuery runs a SELECT and decodes each JSONEachRow line with fn.
func (s *server) chQuery(ctx context.Context, query string, params map[string]string, fn func(line []byte) error) error {
	out, err := s.chExec(ctx, query+" FORMAT JSONEachRow", params, nil)
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if err := fn(sc.Bytes()); err != nil {
			return err
		}
	}
	return sc.Err()
}

func (s *server) chInsert(ctx context.Context, table string, rows [][]byte) error {
	_, err := s.chExec(ctx, "INSERT INTO "+table+" FORMAT JSONEachRow", nil, bytes.NewReader(bytes.Join(rows, []byte("\n"))))
	return err
}

// startTelemetry creates the ClickHouse tables and starts the log ingester and metrics collector.
func (s *server) startTelemetry(ctx context.Context) {
	for _, stmt := range append(clickhouseSchema, appLogsSchema) {
		if _, err := s.chExec(ctx, stmt, nil, nil); err != nil {
			slog.Warn("clickhouse unavailable; network logs and metrics are off", "err", err)
			return
		}
	}
	go s.ingestAccessLogs()
	go s.collectMetrics()
	go s.collectLogs()
}

// ingestAccessLogs batches edge access logs into ClickHouse every 2s.
func (s *server) ingestAccessLogs() {
	lines := make(chan []byte, 10000)
	if _, err := s.nc.Subscribe("edge.access", func(m *nats.Msg) {
		select {
		case lines <- m.Data:
		default: // falling behind: drop rather than block NATS
		}
	}); err != nil {
		slog.Error("subscribing to access logs", "err", err)
		return
	}
	tick := time.NewTicker(2 * time.Second)
	var batch [][]byte
	for {
		select {
		case b := <-lines:
			var l struct {
				TS         time.Time `json:"ts"`
				Service    string    `json:"service"`
				Deployment string    `json:"deployment"`
				Host       string    `json:"host"`
				Method     string    `json:"method"`
				Path       string    `json:"path"`
				Status     int       `json:"status"`
				DurationMS float64   `json:"duration_ms"`
				Bytes      int64     `json:"bytes"`
				ClientIP   string    `json:"client_ip"`
				Upstream   string    `json:"upstream"`
				TLS        bool      `json:"tls"`
			}
			if json.Unmarshal(b, &l) != nil {
				continue
			}
			row, _ := json.Marshal(map[string]any{
				"ts": l.TS.UTC().Format("2006-01-02 15:04:05.000"), "service_id": l.Service, "deployment_id": l.Deployment,
				"host": l.Host, "method": l.Method, "path": l.Path, "status": l.Status, "duration_ms": l.DurationMS,
				"bytes": l.Bytes, "client_ip": l.ClientIP, "upstream": l.Upstream, "tls": l.TLS,
			})
			batch = append(batch, row)
		case <-tick.C:
			if len(batch) == 0 {
				continue
			}
			if err := s.chInsert(context.Background(), "access_logs", batch); err != nil {
				slog.Warn("dropping access logs", "count", len(batch), "err", err)
			}
			batch = batch[:0]
		}
	}
}

// collectMetrics samples every platform container's resource use.
func (s *server) collectMetrics() {
	for range time.Tick(metricsInterval) {
		ctx, cancel := context.WithTimeout(context.Background(), metricsInterval)
		var rows [][]byte
		onEachNode(ctx, func(ctx context.Context) {
			sampled, err := sampleContainers(ctx)
			if err != nil {
				slog.Debug("sampling containers", "node", nodeOrLocal(ctx).ID, "err", err) // e.g. one exited mid-sample
			}
			rows = append(rows, sampled...)
		})
		if len(rows) > 0 {
			if err := s.chInsert(ctx, "metrics", rows); err != nil {
				slog.Warn("dropping metrics", "err", err)
			}
		}
		cancel()
	}
}

func sampleContainers(ctx context.Context) ([][]byte, error) {
	// Which service and deployment each container belongs to.
	ps, err := dockerOutput(ctx, "ps", "--filter", "label=tarmac.service",
		"--format", `{{.Names}}	{{.Label "tarmac.service"}}	{{.Label "tarmac.deployment"}}`)
	if err != nil || ps == "" {
		return nil, err
	}
	owners := map[string][2]string{}
	var names []string
	for _, line := range strings.Split(ps, "\n") {
		f := fields(line, 3)
		owners[f[0]] = [2]string{f[1], f[2]}
		names = append(names, f[0])
	}
	stats, err := dockerOutput(ctx, append([]string{"stats", "--no-stream", "--format", "{{json .}}"}, names...)...)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	var rows [][]byte
	for _, line := range strings.Split(stats, "\n") {
		var st struct{ Name, CPUPerc, MemUsage, NetIO string }
		if json.Unmarshal([]byte(line), &st) != nil {
			continue
		}
		owner, ok := owners[st.Name]
		if !ok {
			continue
		}
		mem, limit := splitPair(st.MemUsage)
		rx, tx := splitPair(st.NetIO)
		cpu, _ := strconv.ParseFloat(strings.TrimSuffix(st.CPUPerc, "%"), 64)
		row, _ := json.Marshal(map[string]any{
			"ts": now, "service_id": owner[0], "deployment_id": owner[1], "container": st.Name, "cpu_pct": cpu,
			"mem_bytes": mem, "mem_limit": limit, "net_rx": rx, "net_tx": tx,
		})
		rows = append(rows, row)
	}
	return rows, nil
}

// splitPair parses docker stats' "12.5MiB / 512MiB" into bytes.
func splitPair(s string) (uint64, uint64) {
	a, b, _ := strings.Cut(s, "/")
	return parseSize(a), parseSize(b)
}

func parseSize(s string) uint64 {
	s = strings.TrimSpace(s)
	units := []struct {
		suffix string
		mult   float64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40},
		{"kB", 1e3}, {"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12}, {"B", 1}}
	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
			if err != nil {
				return 0
			}
			return uint64(f * u.mult)
		}
	}
	return 0
}
