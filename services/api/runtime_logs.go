// dockerRuntime's view of what instances do: their output (RuntimeLogs), their use of
// CPU, memory and network, and their limits (RuntimeResources), over the Engine API.

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// Logs streams a container's last tail lines, and with follow what follows, to out.
func (dockerRuntime) Logs(ctx context.Context, name string, tail int, follow bool, out io.Writer) error {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {strconv.Itoa(tail)}}
	if follow {
		q.Set("follow", "1")
	}
	return engineOf(nodeFor(ctx, name)).Stream(ctx, http.MethodGet, "/containers/"+name+"/logs", q, nil, out, out)
}

// FollowLogs streams a container's timestamped output from since until it stops.
func (dockerRuntime) FollowLogs(ctx context.Context, name string, since time.Time, stdout, stderr io.Writer) error {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {"1"}, "timestamps": {"1"}}
	if !since.IsZero() {
		q.Set("since", fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()))
	}
	return engineOf(nodeFor(ctx, name)).Stream(ctx, http.MethodGet, "/containers/"+name+"/logs", q, nil, stdout, stderr)
}

// cpuStats is one CPU reading of a container's stats.
type cpuStats struct {
	CPUUsage struct {
		TotalUsage uint64 `json:"total_usage"`
	} `json:"cpu_usage"`
	SystemUsage uint64 `json:"system_cpu_usage"`
	OnlineCPUs  uint64 `json:"online_cpus"`
}

// containerStats is the part of a container's stats the runtime reads.
type containerStats struct {
	CPU         cpuStats `json:"cpu_stats"`
	PreCPU      cpuStats `json:"precpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
}

// sample is the stats as docker stats shows them: CPU against the previous reading,
// memory less the page cache the kernel can reclaim.
func (s containerStats) sample(name string) InstanceStats {
	st := InstanceStats{Name: name, MemLimit: s.MemoryStats.Limit}
	cpu := float64(s.CPU.CPUUsage.TotalUsage) - float64(s.PreCPU.CPUUsage.TotalUsage)
	sys := float64(s.CPU.SystemUsage) - float64(s.PreCPU.SystemUsage)
	if cpu > 0 && sys > 0 && s.PreCPU.SystemUsage > 0 {
		st.CPUPerc = cpu / sys * float64(max(s.CPU.OnlineCPUs, 1)) * 100
	}
	st.MemBytes = s.MemoryStats.Usage
	cache := s.MemoryStats.Stats["inactive_file"] // cgroup v2
	if v, ok := s.MemoryStats.Stats["total_inactive_file"]; ok {
		cache = v // cgroup v1
	}
	if cache < st.MemBytes {
		st.MemBytes -= cache
	}
	for _, n := range s.Networks {
		st.NetRx += n.RxBytes
		st.NetTx += n.TxBytes
	}
	return st
}

// Stats samples each instance at once (the daemon takes about a second for each, to
// measure CPU over); ones that can't be sampled are left out, as docker stats does.
func (dockerRuntime) Stats(ctx context.Context, names []string) ([]InstanceStats, error) {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		stats []InstanceStats
		first error
	)
	for _, name := range names {
		wg.Go(func() {
			var s containerStats
			err := engineOf(nodeFor(ctx, name)).Call(ctx, http.MethodGet, "/containers/"+name+"/stats", url.Values{"stream": {"0"}}, nil, &s)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if first == nil && !isEngineStatus(err, http.StatusNotFound) {
					first = err
				}
				return
			}
			stats = append(stats, s.sample(name))
		})
	}
	wg.Wait()
	if len(stats) == 0 && first != nil {
		return nil, first
	}
	return stats, nil
}

// Limits are a container's limits, from inspecting it.
func (dockerRuntime) Limits(ctx context.Context, name string) (int64, int64, error) {
	ci, err := inspectContainer(ctx, name)
	return ci.HostConfig.NanoCpus, ci.HostConfig.Memory, err
}

// SetLimits updates containers' limits live, each on its node, with no swap beyond the
// memory limit.
func (dockerRuntime) SetLimits(ctx context.Context, cpu float64, memoryMB int, names ...string) error {
	nanoCPUs, memory := InstanceSpec{CPU: cpu, MemoryMB: memoryMB}.limits()
	if nanoCPUs == 0 && memory == 0 {
		return nil
	}
	body := map[string]int64{}
	if nanoCPUs > 0 {
		body["NanoCpus"] = nanoCPUs
	}
	if memory > 0 {
		body["Memory"], body["MemorySwap"] = memory, memory
	}
	return each(ctx, names, func(n *node, name string) error {
		err := onNode(ctx, n, func(c *engineClient) error {
			return c.Call(ctx, http.MethodPost, "/containers/"+name+"/update", nil, body, nil)
		})
		if err != nil {
			return fmt.Errorf("couldn't apply the new limits: %w", err)
		}
		return nil
	})
}
