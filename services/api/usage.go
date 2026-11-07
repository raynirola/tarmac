// Usage metering: what each service in a workspace consumed, the input billing needs
// (roadmap phase 4d). CPU and memory come from the 15-second container samples in
// ClickHouse, egress and requests from the edge's access logs, storage from backups.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ServiceUsage is what one service consumed over a period.
type ServiceUsage struct {
	Project         string  `json:"project"`
	Environment     string  `json:"environment"`
	Service         string  `json:"service"`
	Type            string  `json:"type"`
	CPUCoreHours    float64 `json:"cpu_core_hours"`
	MemoryGBHours   float64 `json:"memory_gb_hours"`
	EgressGB        float64 `json:"egress_gb"`
	Requests        int64   `json:"requests"`
	BackupStorageGB float64 `json:"backup_storage_gb"`
	id              string
}

// Usage is what a workspace's services consumed over the last Days days, and in total.
type Usage struct {
	Days     int            `json:"days"`
	Services []ServiceUsage `json:"services"`
	Total    ServiceUsage   `json:"total"`
}

// usage meters workspace wsID's services over the last days days. Backup storage is
// what's stored now. If the request counts can't be read, the rest is still returned,
// with the error.
func (s *server) usage(ctx context.Context, wsID string, days int) (Usage, error) {
	u := Usage{Days: days}
	var err error
	if u.Services, err = s.usageServices(ctx, wsID); err != nil || len(u.Services) == 0 {
		return u, err
	}
	byID := map[string]*ServiceUsage{}
	var ids []string
	for i := range u.Services {
		byID[u.Services[i].id] = &u.Services[i]
		ids = append(ids, "'"+u.Services[i].id+"'") // IDs are svc_<hex>, safe to quote
	}
	params := map[string]string{"ids": "[" + strings.Join(ids, ",") + "]", "days": strconv.Itoa(days),
		"interval": strconv.Itoa(int(metricsInterval.Seconds()))}
	if err := s.usageCompute(ctx, params, byID); err != nil {
		return u, err
	}
	err = s.usageTraffic(ctx, params, byID)
	for _, su := range u.Services {
		u.Total.CPUCoreHours += su.CPUCoreHours
		u.Total.MemoryGBHours += su.MemoryGBHours
		u.Total.EgressGB += su.EgressGB
		u.Total.Requests += su.Requests
		u.Total.BackupStorageGB += su.BackupStorageGB
	}
	return u, err
}

// usageServices lists a workspace's services, by project, environment and name, with
// the size of their completed backups.
func (s *server) usageServices(ctx context.Context, wsID string) ([]ServiceUsage, error) {
	rows, err := s.db.Query(ctx,
		`SELECT s.id, p.slug, e.slug, s.slug, s.type,
			COALESCE((SELECT sum(b.size_bytes) FROM backups b WHERE b.service_id = s.id AND b.status = 'completed'), 0)
		 FROM services s JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
		 WHERE p.workspace_id = $1 ORDER BY p.slug, e.slug, s.slug`, wsID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ServiceUsage, error) {
		var su ServiceUsage
		var backupBytes int64
		err := row.Scan(&su.id, &su.Project, &su.Environment, &su.Service, &su.Type, &backupBytes)
		su.BackupStorageGB = float64(backupBytes) / (1 << 30)
		return su, err
	})
}

// usageCompute fills in CPU core-hours and memory GB-hours from the metrics samples
// (params: ids, days and interval), each standing for metricsInterval of use.
func (s *server) usageCompute(ctx context.Context, params map[string]string, byID map[string]*ServiceUsage) error {
	return s.chQuery(ctx, `SELECT service_id, sum(cpu_pct) / 100 * {interval:UInt32} / 3600 cpu,
			sum(mem_bytes) * {interval:UInt32} / 3600 / 1073741824 mem
		FROM metrics WHERE service_id IN {ids:Array(String)} AND ts > now() - INTERVAL {days:UInt32} DAY
		GROUP BY service_id`, params, func(line []byte) error {
		var r struct {
			ID  string  `json:"service_id"`
			CPU float64 `json:"cpu"`
			Mem float64 `json:"mem"`
		}
		if err := json.Unmarshal(line, &r); err != nil {
			return err
		}
		if su := byID[r.ID]; su != nil {
			su.CPUCoreHours, su.MemoryGBHours = r.CPU, r.Mem
		}
		return nil
	})
}

// usageTraffic fills in requests and egress from the edge's access logs (params: ids
// and days).
func (s *server) usageTraffic(ctx context.Context, params map[string]string, byID map[string]*ServiceUsage) error {
	return s.chQuery(ctx, `SELECT service_id, count() requests, sum(bytes) / 1073741824 egress
		FROM access_logs WHERE service_id IN {ids:Array(String)} AND ts > now() - INTERVAL {days:UInt32} DAY
		GROUP BY service_id`, params, func(line []byte) error {
		var r struct {
			ID       string  `json:"service_id"`
			Requests int64   `json:"requests"`
			Egress   float64 `json:"egress"`
		}
		if err := json.Unmarshal(line, &r); err != nil {
			return err
		}
		if su := byID[r.ID]; su != nil {
			su.Requests, su.EgressGB = r.Requests, r.Egress
		}
		return nil
	})
}

// handleUsage returns the workspace's usage over ?days= (1 to 365; default 30).
func (s *server) handleUsage(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days == 0 {
		days = 30
	}
	u, err := s.usage(r.Context(), wsFrom(r.Context()), min(max(days, 1), 365))
	if err != nil {
		slog.Warn("reading usage", "workspace", wsFrom(r.Context()), "err", err)
		writeErr(w, errors.New("usage isn't available right now; try again in a few minutes"))
		return
	}
	writeJSON(w, http.StatusOK, u)
}
