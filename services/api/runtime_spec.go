// An InstanceSpec as Docker takes it: the Engine API's container create request (what
// dockerRuntime sends, runtime_containers.go), and docker run's flags (for RunCommand,
// runtime_exec.go). The env file both read is written by writeEnvFile (variables.go).

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"
)

// portBinding is where a container port is published on its host.
type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// containerCreate is the body of a container create request.
type containerCreate struct {
	Image            string
	Entrypoint       []string            `json:",omitempty"`
	Cmd              []string            `json:",omitempty"`
	Env              []string            `json:",omitempty"`
	Labels           map[string]string   `json:",omitempty"`
	ExposedPorts     map[string]struct{} `json:",omitempty"`
	HostConfig       hostConfig
	NetworkingConfig *networkingConfig `json:",omitempty"`
}

// hostConfig is how a container is wired to its host: mounts, network, ports, restarts,
// limits and its log.
type hostConfig struct {
	Binds         []string                 `json:",omitempty"`
	NetworkMode   string                   `json:",omitempty"`
	PortBindings  map[string][]portBinding `json:",omitempty"`
	RestartPolicy struct{ Name string }
	NanoCpus      int64      `json:",omitempty"`
	Memory        int64      `json:",omitempty"`
	MemorySwap    int64      `json:",omitempty"`
	PidsLimit     int64      `json:",omitempty"`
	LogConfig     *logConfig `json:",omitempty"`
	ExtraHosts    []string   `json:",omitempty"`
}

// logConfig is a container's log driver and its options.
type logConfig struct {
	Type   string
	Config map[string]string
}

// networkingConfig is the network a container joins at creation, and its aliases there.
type networkingConfig struct {
	EndpointsConfig map[string]endpointConfig
}

// endpointConfig is a container's place on one network.
type endpointConfig struct {
	Aliases []string `json:",omitempty"`
}

// limits are a spec's CPU and memory limits as the API takes them.
func (spec InstanceSpec) limits() (nanoCPUs, memory int64) {
	if spec.CPU > 0 {
		nanoCPUs = int64(spec.CPU * 1e9)
	}
	if spec.MemoryMB > 0 {
		memory = int64(spec.MemoryMB) << 20
	}
	return
}

// create is a spec as a container create request. It fails only if the env file can't
// be read.
func (spec InstanceSpec) create() (containerCreate, error) {
	c := containerCreate{Image: spec.Image, Cmd: spec.Command, Labels: map[string]string{}}
	if spec.Entrypoint != "" {
		c.Entrypoint = []string{spec.Entrypoint}
	}
	if spec.EnvFile != "" {
		env, err := envFile(spec.EnvFile)
		if err != nil {
			return c, err
		}
		c.Env = env
	}
	for _, l := range spec.Labels {
		k, v, _ := strings.Cut(l, "=")
		c.Labels[k] = v
	}
	h := &c.HostConfig
	for _, m := range spec.Mounts {
		h.Binds = append(h.Binds, m.Volume+":"+m.Path)
	}
	if spec.Network != "" {
		h.NetworkMode = spec.Network
		c.NetworkingConfig = &networkingConfig{EndpointsConfig: map[string]endpointConfig{spec.Network: {Aliases: spec.Aliases}}}
		for _, extra := range spec.ExtraNetworks {
			c.NetworkingConfig.EndpointsConfig[extra] = endpointConfig{}
		}
	}
	if p := spec.Publish; p != nil {
		port := strconv.Itoa(p.Port) + "/tcp"
		hostPort := ""
		if p.HostPort > 0 {
			hostPort = strconv.Itoa(p.HostPort)
		}
		c.ExposedPorts = map[string]struct{}{port: {}}
		h.PortBindings = map[string][]portBinding{port: {{HostIP: p.HostIP, HostPort: hostPort}}}
	}
	h.NanoCpus, h.Memory = spec.limits()
	h.MemorySwap = h.Memory // no swap: a limit is a limit
	h.PidsLimit = containerPidsLimit()
	h.LogConfig = &logConfig{Type: "json-file", Config: containerLogOpts()}
	h.ExtraHosts = spec.ExtraHosts
	if !spec.NoRestart {
		h.RestartPolicy.Name = "unless-stopped"
	}
	return c, nil
}

// capArgs are docker run's flags for the caps every tenant container gets: its PIDs
// limit and its log's rotation (runtime_caps.go).
func capArgs() []string {
	var args []string
	if n := containerPidsLimit(); n > 0 {
		args = append(args, "--pids-limit", strconv.FormatInt(n, 10))
	}
	opts := containerLogOpts()
	return append(args, "--log-driver", "json-file", "--log-opt", "max-size="+opts["max-size"], "--log-opt", "max-file="+opts["max-file"])
}

// envFile reads an env file as docker run --env-file does (KEY=value per line; # starts a
// comment; a bare KEY takes this process's value), plus the multi-line values
// writeEnvFile kept out of it.
func envFile(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var env []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimLeftFunc(sc.Text(), unicode.IsSpace)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.Contains(line, "=") {
			if v, ok := os.LookupEnv(line); ok {
				env = append(env, line+"="+v)
			}
			continue
		}
		env = append(env, line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if m, ok := multilineEnv.Load(path); ok {
		for k, v := range m.(map[string]string) {
			env = append(env, k+"="+v)
		}
	}
	return env, nil
}

// volumes names the instance and the volumes it mounts: what decides its node when the
// context doesn't.
func (spec InstanceSpec) volumes() []string {
	names := []string{spec.Name}
	for _, m := range spec.Mounts {
		names = append(names, m.Volume)
	}
	return names
}

// args are docker run's flags for a spec, then its image and command.
func (spec InstanceSpec) args() []string {
	var args []string
	if spec.Network != "" {
		args = append(args, "--network", spec.Network)
	}
	for _, a := range spec.Aliases {
		args = append(args, "--network-alias", a)
	}
	for _, extra := range spec.ExtraNetworks {
		args = append(args, "--network", extra)
	}
	if spec.EnvFile != "" {
		args = append(args, "--env-file", spec.EnvFile)
	}
	for _, l := range spec.Labels {
		args = append(args, "--label", l)
	}
	for _, m := range spec.Mounts {
		args = append(args, "-v", m.Volume+":"+m.Path)
	}
	if p := spec.Publish; p != nil {
		args = append(args, "-p", fmt.Sprintf("%s:%d:%d", p.HostIP, p.HostPort, p.Port))
	}
	if spec.CPU > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(spec.CPU, 'f', -1, 64))
	}
	if spec.MemoryMB > 0 {
		m := strconv.Itoa(spec.MemoryMB) + "m"
		args = append(args, "--memory", m, "--memory-swap", m) // no swap: a limit is a limit
	}
	args = append(args, capArgs()...)
	for _, h := range spec.ExtraHosts {
		args = append(args, "--add-host", h)
	}
	if spec.Entrypoint != "" {
		args = append(args, "--entrypoint", spec.Entrypoint)
	}
	return append(append(args, spec.Image), spec.Command...)
}
