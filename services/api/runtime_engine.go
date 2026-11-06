package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"tarmac/api/engines"
)

// dockerRuntime's instance, volume, network and image calls, over the Engine API
// (engineapi.go). Builds, pulls, image transfers and the stream commands callers wire up
// themselves (ExecCommand, RunCommand) still use the docker CLI (runtime.go).

type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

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

type hostConfig struct {
	Binds         []string                 `json:",omitempty"`
	NetworkMode   string                   `json:",omitempty"`
	PortBindings  map[string][]portBinding `json:",omitempty"`
	RestartPolicy struct{ Name string }
	NanoCpus      int64    `json:",omitempty"`
	Memory        int64    `json:",omitempty"`
	MemorySwap    int64    `json:",omitempty"`
	ExtraHosts    []string `json:",omitempty"`
}

type networkingConfig struct {
	EndpointsConfig map[string]endpointConfig
}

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

// create is a spec as a container create request.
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
	h.ExtraHosts = spec.ExtraHosts
	if !spec.NoRestart {
		h.RestartPolicy.Name = "unless-stopped"
	}
	return c, nil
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

func (spec InstanceSpec) volumes() []string {
	names := []string{spec.Name}
	for _, m := range spec.Mounts {
		names = append(names, m.Volume)
	}
	return names
}

// createContainer creates spec's container on n, pulling its image first if n lacks it.
func createContainer(ctx context.Context, n *node, spec InstanceSpec, log io.Writer) (string, error) {
	body, err := spec.create()
	if err != nil {
		return "", err
	}
	var created struct{ Id string }
	q := url.Values{"name": {spec.Name}}
	err = onNode(ctx, n, func(c *engineClient) error {
		return c.call(ctx, http.MethodPost, "/containers/create", q, body, &created)
	})
	if isEngineStatus(err, http.StatusNotFound) && strings.Contains(err.Error(), "No such image") {
		fmt.Fprintf(log, "pulling %s\n", spec.Image)
		if err := (dockerRuntime{}).PullImage(withNode(ctx, n), spec.Image); err != nil {
			return "", err
		}
		err = onNode(ctx, n, func(c *engineClient) error {
			return c.call(ctx, http.MethodPost, "/containers/create", q, body, &created)
		})
	}
	if err != nil {
		return "", err
	}
	fleet.record(spec.Name, n)
	return created.Id, nil
}

func (dockerRuntime) Start(ctx context.Context, spec InstanceSpec, log io.Writer) error {
	n := nodeFor(ctx, spec.volumes()...)
	id, err := createContainer(ctx, n, spec, log)
	if err != nil {
		return err
	}
	err = onNode(ctx, n, func(c *engineClient) error {
		return c.call(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
	})
	if err != nil {
		removeContainer(context.WithoutCancel(ctx), n, id) // created but not started
	}
	return err
}

func (dockerRuntime) Run(ctx context.Context, spec InstanceSpec, out io.Writer) error {
	spec.NoRestart = true
	n := nodeFor(ctx, spec.volumes()...)
	id, err := createContainer(ctx, n, spec, out)
	if err != nil {
		return err
	}
	defer removeContainer(context.WithoutCancel(ctx), n, id)
	c := engineOf(n)
	if err := c.call(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil); err != nil {
		return err
	}
	// Its output until it exits; the logs stream ends then.
	logs := url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {"1"}}
	if err := c.stream(ctx, http.MethodGet, "/containers/"+id+"/logs", logs, nil, out, out); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var exit struct{ StatusCode int }
	if err := c.call(ctx, http.MethodPost, "/containers/"+id+"/wait", nil, nil, &exit); err != nil {
		return err
	}
	if exit.StatusCode != 0 {
		return &exitError{exit.StatusCode}
	}
	return nil
}

func removeContainer(ctx context.Context, n *node, name string) error {
	err := onNode(ctx, n, func(c *engineClient) error {
		return c.call(ctx, http.MethodDelete, "/containers/"+name, url.Values{"force": {"1"}}, nil, nil)
	})
	if isEngineStatus(err, http.StatusNotFound) { // docker rm -f: gone is gone
		return nil
	}
	return err
}

// each does fn for every name, on its node, and joins the errors.
func each(ctx context.Context, names []string, fn func(n *node, name string) error) error {
	var errs []error
	for _, name := range names {
		if name == "" {
			continue
		}
		if err := fn(nodeFor(ctx, name), name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// post sends a bodiless POST about one container, e.g. /stop.
func post(ctx context.Context, n *node, path string, q url.Values) error {
	return onNode(ctx, n, func(c *engineClient) error { return c.call(ctx, http.MethodPost, path, q, nil, nil) })
}

func (dockerRuntime) Stop(ctx context.Context, grace time.Duration, names ...string) error {
	var q url.Values
	if grace > 0 {
		q = url.Values{"t": {strconv.Itoa(int(grace.Seconds()))}}
	}
	return each(ctx, names, func(n *node, name string) error { return post(ctx, n, "/containers/"+name+"/stop", q) })
}

func (dockerRuntime) Resume(ctx context.Context, names ...string) error {
	return each(ctx, names, func(n *node, name string) error { return post(ctx, n, "/containers/"+name+"/start", nil) })
}

func (dockerRuntime) Restart(ctx context.Context, name string) error {
	return post(ctx, nodeFor(ctx, name), "/containers/"+name+"/restart", nil)
}

func (dockerRuntime) Remove(ctx context.Context, names ...string) error {
	return each(ctx, names, func(n *node, name string) error { return removeContainer(ctx, n, name) })
}

type containerInspect struct {
	Image string
	State struct {
		Status   string
		ExitCode int
	}
	RestartCount int
	HostConfig   struct{ NanoCpus, Memory int64 }
	Mounts       []struct{ Type, Name string }
}

func inspectContainer(ctx context.Context, name string) (containerInspect, error) {
	var ci containerInspect
	err := onNode(ctx, nodeFor(ctx, name), func(c *engineClient) error {
		return c.call(ctx, http.MethodGet, "/containers/"+name+"/json", nil, nil, &ci)
	})
	return ci, err
}

func (dockerRuntime) State(ctx context.Context, name string) (InstanceState, error) {
	ci, err := inspectContainer(ctx, name)
	return InstanceState{Status: ci.State.Status, ExitCode: ci.State.ExitCode, Restarts: ci.RestartCount, Image: ci.Image}, err
}

type containerSummary struct {
	Command string
	Names   []string
	Labels  map[string]string
	Mounts  []struct{ Type, Name, Destination string }
	Ports   []struct {
		IP          string
		PrivatePort int
		PublicPort  int
		Type        string
	}
}

func (s containerSummary) name() string {
	if len(s.Names) == 0 {
		return ""
	}
	return strings.TrimPrefix(s.Names[0], "/")
}

// ports describes published ports as docker ps does: 127.0.0.1:32768->8080/tcp.
func (s containerSummary) ports() string {
	var out []string
	for _, p := range s.Ports {
		if p.PublicPort > 0 {
			out = append(out, fmt.Sprintf("%s:%d->%d/%s", p.IP, p.PublicPort, p.PrivatePort, p.Type))
		} else {
			out = append(out, fmt.Sprintf("%d/%s", p.PrivatePort, p.Type))
		}
	}
	return strings.Join(out, ", ")
}

func listContainers(ctx context.Context, c *engineClient, all bool, filter ...string) ([]containerSummary, error) {
	q := filters(filter...)
	if all {
		q.Set("all", "1")
	}
	var list []containerSummary
	err := c.call(ctx, http.MethodGet, "/containers/json", q, nil, &list)
	return list, err
}

func (dockerRuntime) List(ctx context.Context, label string, all bool) ([]InstanceInfo, error) {
	var list []containerSummary
	n := nodeFor(ctx)
	err := onNode(ctx, n, func(c *engineClient) (err error) {
		list, err = listContainers(ctx, c, all, "label", label)
		return err
	})
	if err != nil {
		return nil, err
	}
	infos := make([]InstanceInfo, 0, len(list))
	for _, s := range list {
		infos = append(infos, InstanceInfo{Name: s.name(), Labels: s.Labels, Ports: s.ports(), Command: s.Command})
	}
	return infos, nil
}

func (r dockerRuntime) Exec(ctx context.Context, name string, cmd []string, out io.Writer, opts ...ExecOpts) error {
	var o ExecOpts
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Stdin || o.TTY {
		return docker(ctx, out, execArgs(name, cmd, o)...)
	}
	return execIn(ctx, name, cmd, o.User, out, out)
}

func (dockerRuntime) ExecOutput(ctx context.Context, name string, cmd []string) (string, error) {
	var out bytes.Buffer
	err := execIn(ctx, name, cmd, "", &out, &out)
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, bytes.TrimSpace(out.Bytes()))
	}
	return strings.TrimSpace(out.String()), nil
}

// execIn runs a command in a container and waits for it. Its engines.ExecEnv elements
// become the command's environment: in the request, never in an argument list.
func execIn(ctx context.Context, name string, cmd []string, user string, stdout, stderr io.Writer) error {
	var argv, env []string
	for _, a := range cmd {
		if k, v, ok := engines.SplitExecEnv(a); ok {
			env = append(env, k+"="+v)
			continue
		}
		argv = append(argv, a)
	}
	body := map[string]any{"AttachStdout": true, "AttachStderr": true, "Cmd": argv, "Env": env, "User": user}
	return onNode(ctx, nodeFor(ctx, name), func(c *engineClient) error {
		var created struct{ Id string }
		if err := c.call(ctx, http.MethodPost, "/containers/"+name+"/exec", nil, body, &created); err != nil {
			return err
		}
		start := map[string]bool{"Detach": false, "Tty": false}
		if err := c.stream(ctx, http.MethodPost, "/exec/"+created.Id+"/start", nil, start, stdout, stderr); err != nil {
			return err
		}
		var done struct {
			Running  bool
			ExitCode int
		}
		if err := c.call(ctx, http.MethodGet, "/exec/"+created.Id+"/json", nil, nil, &done); err != nil {
			return err
		}
		if done.ExitCode != 0 {
			return &exitError{done.ExitCode}
		}
		return nil
	})
}

func (dockerRuntime) Logs(ctx context.Context, name string, tail int, follow bool, out io.Writer) error {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {strconv.Itoa(tail)}}
	if follow {
		q.Set("follow", "1")
	}
	return engineOf(nodeFor(ctx, name)).stream(ctx, http.MethodGet, "/containers/"+name+"/logs", q, nil, out, out)
}

func (dockerRuntime) FollowLogs(ctx context.Context, name string, since time.Time, stdout, stderr io.Writer) error {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {"1"}, "timestamps": {"1"}}
	if !since.IsZero() {
		q.Set("since", fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()))
	}
	return engineOf(nodeFor(ctx, name)).stream(ctx, http.MethodGet, "/containers/"+name+"/logs", q, nil, stdout, stderr)
}

type cpuStats struct {
	CPUUsage struct {
		TotalUsage uint64 `json:"total_usage"`
	} `json:"cpu_usage"`
	SystemUsage uint64 `json:"system_cpu_usage"`
	OnlineCPUs  uint64 `json:"online_cpus"`
}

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
			err := engineOf(nodeFor(ctx, name)).call(ctx, http.MethodGet, "/containers/"+name+"/stats", url.Values{"stream": {"0"}}, nil, &s)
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

func (dockerRuntime) Limits(ctx context.Context, name string) (int64, int64, error) {
	ci, err := inspectContainer(ctx, name)
	return ci.HostConfig.NanoCpus, ci.HostConfig.Memory, err
}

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
			return c.call(ctx, http.MethodPost, "/containers/"+name+"/update", nil, body, nil)
		})
		if err != nil {
			return fmt.Errorf("applying limits to %s: %w", name, err)
		}
		return nil
	})
}

func (dockerRuntime) CreateVolume(ctx context.Context, name string, labels ...string) error {
	l := map[string]string{}
	for _, kv := range labels {
		k, v, _ := strings.Cut(kv, "=")
		l[k] = v
	}
	n := nodeFor(ctx, name)
	err := onNode(ctx, n, func(c *engineClient) error {
		return c.call(ctx, http.MethodPost, "/volumes/create", nil, map[string]any{"Name": name, "Labels": l}, nil)
	})
	if err == nil {
		fleet.record(name, n)
	}
	return err
}

func (dockerRuntime) RemoveVolumes(ctx context.Context, names ...string) error {
	return each(ctx, names, func(n *node, name string) error {
		err := onNode(ctx, n, func(c *engineClient) error {
			return c.call(ctx, http.MethodDelete, "/volumes/"+name, url.Values{"force": {"1"}}, nil, nil)
		})
		if isEngineStatus(err, http.StatusNotFound) {
			return nil
		}
		return err
	})
}

type volumeList struct {
	Volumes []struct {
		Name      string
		UsageData *struct{ Size int64 }
	}
}

func (dockerRuntime) ListVolumes(ctx context.Context, label string) ([]string, error) {
	var list volumeList
	err := onNode(ctx, nodeFor(ctx), func(c *engineClient) error {
		return c.call(ctx, http.MethodGet, "/volumes", filters("label", label), nil, &list)
	})
	names := make([]string, 0, len(list.Volumes))
	for _, v := range list.Volumes {
		names = append(names, v.Name)
	}
	return names, err
}

func (dockerRuntime) VolumeExists(ctx context.Context, name string) bool {
	return onNode(ctx, nodeFor(ctx, name), func(c *engineClient) error {
		return c.call(ctx, http.MethodGet, "/volumes/"+name, nil, nil, nil)
	}) == nil
}

func (dockerRuntime) InstanceVolumes(ctx context.Context, name string) ([]string, error) {
	ci, err := inspectContainer(ctx, name)
	var vols []string
	for _, m := range ci.Mounts {
		if m.Name != "" {
			vols = append(vols, m.Name)
		}
	}
	return vols, err
}

func (dockerRuntime) UsingVolume(ctx context.Context, volume string) ([]string, error) {
	var list []containerSummary
	err := onNode(ctx, nodeFor(ctx, volume), func(c *engineClient) (err error) {
		list, err = listContainers(ctx, c, true, "volume", volume)
		return err
	})
	names := make([]string, 0, len(list))
	for _, s := range list {
		names = append(names, s.name())
	}
	return names, err
}

func (dockerRuntime) VolumeMounts(ctx context.Context) (map[string]VolumeMount, error) {
	var list []containerSummary
	err := onNode(ctx, nodeFor(ctx), func(c *engineClient) (err error) {
		list, err = listContainers(ctx, c, false) // running ones: only they write
		return err
	})
	mounts := map[string]VolumeMount{}
	for _, s := range list {
		for _, m := range s.Mounts {
			if m.Type == "volume" && m.Name != "" {
				mounts[m.Name] = VolumeMount{Instance: s.name(), Path: m.Destination}
			}
		}
	}
	return mounts, err
}

func (dockerRuntime) VolumeUsage(ctx context.Context) (map[string]int64, error) {
	var df volumeList
	err := onNode(ctx, nodeFor(ctx), func(c *engineClient) error {
		return c.call(ctx, http.MethodGet, "/system/df", url.Values{"type": {"volume"}}, nil, &df)
	})
	if err != nil {
		return nil, err
	}
	usage := map[string]int64{}
	for _, v := range df.Volumes {
		if v.UsageData != nil && v.UsageData.Size >= 0 {
			usage[v.Name] = v.UsageData.Size
		}
	}
	return usage, nil
}

func ensureNetworkOn(ctx context.Context, name string, create map[string]any) error {
	n := nodeFor(ctx, name)
	return onNode(ctx, n, func(c *engineClient) error {
		if c.call(ctx, http.MethodGet, "/networks/"+name, nil, nil, nil) == nil {
			return nil
		}
		create["Name"] = name
		create["Labels"] = map[string]string{"tarmac.network": "environment"}
		err := c.call(ctx, http.MethodPost, "/networks/create", nil, create, nil)
		if isEngineStatus(err, http.StatusConflict) || (err != nil && strings.Contains(err.Error(), "already exists")) {
			return nil
		}
		return err
	})
}

func (dockerRuntime) EnsureNetwork(ctx context.Context, name string) error {
	return ensureNetworkOn(ctx, name, map[string]any{})
}

func (dockerRuntime) EnsureClusterNetwork(ctx context.Context, name string) error {
	return ensureNetworkOn(ctx, name, map[string]any{"Driver": "overlay", "Attachable": true})
}

func (dockerRuntime) RemoveNetwork(ctx context.Context, name string) error {
	return onNode(ctx, nodeFor(ctx, name), func(c *engineClient) error {
		return c.call(ctx, http.MethodDelete, "/networks/"+name, nil, nil, nil)
	})
}

type imageInspect struct {
	Id     string
	Config ImageConfig
}

func inspectImage(ctx context.Context, image string) (imageInspect, error) {
	var ii imageInspect
	err := onNode(ctx, nodeFor(ctx, image), func(c *engineClient) error {
		return c.call(ctx, http.MethodGet, "/images/"+image+"/json", nil, nil, &ii)
	})
	return ii, err
}

func (dockerRuntime) HasImage(ctx context.Context, image string) bool {
	_, err := inspectImage(ctx, image)
	return err == nil
}

func (dockerRuntime) ImageID(ctx context.Context, image string) string {
	ii, _ := inspectImage(ctx, image)
	return ii.Id
}

func (dockerRuntime) ImageConfig(ctx context.Context, image string) (ImageConfig, error) {
	ii, err := inspectImage(ctx, image)
	return ii.Config, err
}

func (dockerRuntime) RemoveImage(ctx context.Context, image string) error {
	err := onNode(ctx, nodeFor(ctx, image), func(c *engineClient) error {
		return c.call(ctx, http.MethodDelete, "/images/"+image, url.Values{"force": {"1"}}, nil, nil)
	})
	if isEngineStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// Inventory asks once, without waiting out a dropped link: it's how a node is found down.
func (dockerRuntime) Inventory(ctx context.Context) ([]string, []string, error) {
	c := engineOf(nodeFor(ctx))
	ctrs, err := listContainers(ctx, c, true)
	if err != nil {
		return nil, nil, err
	}
	var vols volumeList
	c.call(ctx, http.MethodGet, "/volumes", nil, nil, &vols)
	names := make([]string, 0, len(ctrs))
	for _, s := range ctrs {
		names = append(names, s.name())
	}
	vnames := make([]string, 0, len(vols.Volumes))
	for _, v := range vols.Volumes {
		vnames = append(vnames, v.Name)
	}
	return names, vnames, nil
}
