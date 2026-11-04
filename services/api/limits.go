package main

// CPU and memory limits. Apps, workers and jobs default to 1 core and 512 MB; databases
// to none (they're sized by their settings, like Postgres's shared_buffers). A change
// reaches running containers at once (docker update); clearing a database's limit, which
// docker can't do live, restarts it on the same data.

import (
	"context"
	"fmt"
	"io"
	"strconv"
)

const (
	defaultAppCPU      = 1.0
	defaultAppMemoryMB = 512
	maxCPU             = 16.0
	maxMemoryMB        = 64 * 1024
)

// limits are the CPU (cores) and memory (MB) a service's containers get; 0 is no limit.
func (svc Service) limits() (cpu float64, memoryMB int) {
	cpu, memoryMB = svc.CPULimit, svc.MemoryLimitMB
	if !svc.engineBacked() {
		cpu, memoryMB = cmpOr(cpu, defaultAppCPU), cmpOr(memoryMB, defaultAppMemoryMB)
	}
	return cpu, memoryMB
}

func cmpOr[T comparable](v, fallback T) T {
	var zero T
	if v == zero {
		return fallback
	}
	return v
}

// limitArgs are docker run's flags for a service's limits.
func limitArgs(svc Service) []string {
	cpu, mem := svc.limits()
	var args []string
	if cpu > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(cpu, 'f', -1, 64))
	}
	if mem > 0 {
		m := strconv.Itoa(mem) + "m"
		args = append(args, "--memory", m, "--memory-swap", m) // no swap: a limit is a limit
	}
	return args
}

// LimitsText describes the limits for people, e.g. "1 vCPU · 512 MB".
func (svc Service) LimitsText() string {
	cpu, mem := svc.limits()
	c, m := "no CPU limit", "no memory limit"
	if cpu > 0 {
		c = strconv.FormatFloat(cpu, 'f', -1, 64) + " vCPU"
	}
	if mem > 0 {
		m = humanBytes(int64(mem) << 20)
	}
	return c + " · " + m
}

func checkLimits(set serviceSettings) error {
	if c := set.CPULimit; c != nil && (*c < 0 || *c > maxCPU || (*c > 0 && *c < 0.1)) {
		return badRequestf("CPU: 0.1 to %g cores (0 for the default)", maxCPU)
	}
	if m := set.MemoryLimitMB; m != nil && (*m < 0 || *m > maxMemoryMB || (*m > 0 && *m < 64)) {
		return badRequestf("memory: 64 to %d MB (0 for the default)", maxMemoryMB)
	}
	return nil
}

// applyLimits gives a service's running containers its current limits.
func (s *server) applyLimits(ctx context.Context, svc Service) error {
	var containers []string
	if svc.engineBacked() {
		// Docker can't lift a limit live: a database losing one restarts on its data.
		cpu, mem := svc.limits()
		var nanoCPUs, memory int64
		if out, err := dockerOutput(ctx, "inspect", "-f", "{{.HostConfig.NanoCpus}} {{.HostConfig.Memory}}", svc.Container); err == nil {
			fmt.Sscan(out, &nanoCPUs, &memory)
		}
		if (cpu == 0 && nanoCPUs > 0) || (mem == 0 && memory > 0) {
			if svc.Status == svcReady {
				_, err := s.restartService(ctx, svc)
				return err
			}
			return nil
		}
		containers = append(containers, svc.Container)
		for i := range runningReplicas(ctx, svc) {
			containers = append(containers, replicaContainer(svc, i))
		}
	} else if live, err := s.liveDeployment(ctx, svc.ID); err == nil {
		for _, in := range live.Instances {
			containers = append(containers, in.Container)
		}
	}
	args := append([]string{"update"}, limitArgs(svc)...)
	if len(args) == 1 {
		return nil // nothing to limit
	}
	for _, c := range containers {
		if c == "" {
			continue
		}
		if err := docker(ctx, io.Discard, append(args, c)...); err != nil {
			return fmt.Errorf("applying limits to %s: %w", c, err)
		}
	}
	return nil
}
