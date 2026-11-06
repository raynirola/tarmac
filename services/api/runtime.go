package main

// The runtime runs services' instances on nodes: apps', workers' and jobs' replicas,
// databases' servers and their helpers. Starting, stopping, inspecting and reaching
// into them, their volumes and their networks all go through it, so another way of
// running them (Firecracker microVMs, roadmap phase 5d) is a second implementation of
// Runtime rather than a rewrite. Builds aren't part of it: they make OCI images, which
// any runtime starts from.
//
// The node an operation is for comes from its context (withNode), or, for an existing
// instance or volume, from where the fleet last saw it (nodes.go), as for docker
// commands. Instance and volume names are unique across the fleet.

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"sync/atomic"
	"time"
)

// Runtime runs instances. Errors for an instance that doesn't exist are goneContainer.
type Runtime interface {
	// Start creates and starts an instance that runs until stopped, and is restarted if
	// it exits. A failed start leaves nothing behind. Output from starting goes to log.
	Start(ctx context.Context, spec InstanceSpec, log io.Writer) error
	// Run runs an instance to completion (a job run, a pre-deploy command), sending its
	// output to out, and removes it. If ctx ends first, the instance is removed.
	Run(ctx context.Context, spec InstanceSpec, out io.Writer) error
	// Stop stops instances, giving them grace (0: the runtime's default) to exit.
	Stop(ctx context.Context, grace time.Duration, names ...string) error
	// Resume starts stopped instances again, as they were.
	Resume(ctx context.Context, names ...string) error
	Restart(ctx context.Context, name string) error
	// Remove stops and deletes instances (not their volumes); missing ones are fine.
	Remove(ctx context.Context, names ...string) error
	State(ctx context.Context, name string) (InstanceState, error)
	// List names the instances with a label (key=value), with their labels; all
	// includes stopped ones. On the context's node.
	List(ctx context.Context, label string, all bool) ([]InstanceInfo, error)

	// Exec runs a command inside an instance; its output goes to out. Commands may carry
	// engines.ExecEnv elements, for secrets.
	Exec(ctx context.Context, name string, cmd []string, out io.Writer, opts ...ExecOpts) error
	ExecOutput(ctx context.Context, name string, cmd []string) (string, error)
	// ExecCommand is a command inside an instance for the caller to run, for streams
	// (backups, restores, terminals, the console).
	ExecCommand(ctx context.Context, name string, cmd []string, opts ExecOpts) *exec.Cmd
	// RunCommand is Run for the caller to start, for separate stdout and stderr.
	RunCommand(ctx context.Context, spec InstanceSpec) *exec.Cmd

	// Logs writes an instance's last lines of output, then, with follow, what follows.
	Logs(ctx context.Context, name string, tail int, follow bool, out io.Writer) error
	// FollowLogs streams an instance's output, each line timestamped (RFC 3339), from
	// since (zero: all) until it stops.
	FollowLogs(ctx context.Context, name string, since time.Time, stdout, stderr io.Writer) error
	Stats(ctx context.Context, names []string) ([]InstanceStats, error)
	// Limits are an instance's CPU (in billionths of a core) and memory (bytes) limits.
	Limits(ctx context.Context, name string) (nanoCPUs, memory int64, err error)
	// SetLimits changes running instances' limits (cores, MB; 0 leaves one as it is).
	SetLimits(ctx context.Context, cpu float64, memoryMB int, names ...string) error

	CreateVolume(ctx context.Context, name string, labels ...string) error
	RemoveVolumes(ctx context.Context, names ...string) error
	// ListVolumes names the volumes with a label (key=value; empty: all), on the context's node.
	ListVolumes(ctx context.Context, label string) ([]string, error)
	VolumeExists(ctx context.Context, name string) bool
	// InstanceVolumes names the volumes an instance mounts.
	InstanceVolumes(ctx context.Context, name string) ([]string, error)
	// UsingVolume names the instances (running or not) that mount a volume.
	UsingVolume(ctx context.Context, volume string) ([]string, error)
	// VolumeMounts is, for each volume a running instance on the context's node mounts,
	// that instance and where.
	VolumeMounts(ctx context.Context) (map[string]VolumeMount, error)
	// VolumeUsage is the bytes each volume on the context's node holds.
	VolumeUsage(ctx context.Context) (map[string]int64, error)

	// EnsureNetwork creates an environment's private network if it doesn't exist;
	// EnsureClusterNetwork one that spans a cluster's nodes (on its manager).
	EnsureNetwork(ctx context.Context, name string) error
	EnsureClusterNetwork(ctx context.Context, name string) error
	RemoveNetwork(ctx context.Context, name string) error

	HasImage(ctx context.Context, image string) bool
	PullImage(ctx context.Context, image string) error
	// ImageID identifies an image's current content ("" if it isn't there).
	ImageID(ctx context.Context, image string) string
	RemoveImage(ctx context.Context, image string) error
	ImageConfig(ctx context.Context, image string) (ImageConfig, error)
	// TransferImage copies an image built here to node n.
	TransferImage(ctx context.Context, n *node, image string) error

	// Inventory names everything on the context's node, instances and volumes, asking
	// once: for finding out whether a node answers at all (fleet.refresh).
	Inventory(ctx context.Context) (instances, volumes []string, err error)
}

// ExecOpts are how a command runs inside an instance.
type ExecOpts struct {
	Stdin bool   // the caller's standard input is the command's
	TTY   bool   // a terminal (TERM=xterm-256color)
	User  string // run as this user; empty: the instance's
}

// ImageConfig is what an image runs by default.
type ImageConfig struct {
	Env, Cmd, Entrypoint []string
}

// InstanceSpec is what an instance runs and how it's wired.
type InstanceSpec struct {
	Name       string
	Image      string
	Entrypoint string   // replaces the image's, e.g. /bin/sh
	Command    []string // arguments after the image (to the entrypoint)
	EnvFile    string   // its variables (writeEnvFile); multi-line ones ride along (variables.go)
	Network    string   // the environment's private network
	Aliases    []string // names other instances there reach it by
	Labels     []string // key=value: what it belongs to (service, deployment, run...)
	Mounts     []Mount
	Publish    *Publish // a port on the node, for the edge router or the platform's tools
	CPU        float64  // cores; 0: no limit
	MemoryMB   int      // 0: no limit
	ExtraHosts []string // host:address entries for its /etc/hosts
	NoRestart  bool     // Start: leave it stopped if it exits (temporary instances)
}

type Mount struct{ Volume, Path string }

// VolumeMount is a running instance that mounts a volume, and where.
type VolumeMount struct{ Instance, Path string }

// Publish exposes an instance's port on its node at HostIP:HostPort.
type Publish struct {
	HostIP   string
	HostPort int
	Port     int
}

type InstanceState struct {
	Status   string // running, restarting, exited, created...
	ExitCode int
	Restarts int
	Image    string // the image's ID, to compare with ImageID
}

type InstanceInfo struct {
	Name    string
	Labels  map[string]string
	Ports   string // published ports as the runtime describes them, for diagnostics
	Command string // what it runs, as one line
}

// InstanceStats are a sample of an instance's use, as the runtime reports it.
type InstanceStats struct {
	Name               string
	CPUPerc            float64 // of one core: 150 is a core and a half
	MemBytes, MemLimit uint64  // in use (not counting reclaimable cache) and the limit
	NetRx, NetTx       uint64  // bytes since it started
}

// runner is the runtime in use.
var runner Runtime = dockerRuntime{}

// dockerRuntime runs instances as Docker containers.
type dockerRuntime struct{}

func (spec InstanceSpec) args() []string {
	var args []string
	if spec.Network != "" {
		args = append(args, "--network", spec.Network)
	}
	for _, a := range spec.Aliases {
		args = append(args, "--network-alias", a)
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
	for _, h := range spec.ExtraHosts {
		args = append(args, "--add-host", h)
	}
	if spec.Entrypoint != "" {
		args = append(args, "--entrypoint", spec.Entrypoint)
	}
	return append(append(args, spec.Image), spec.Command...)
}

func execArgs(name string, cmd []string, opts ExecOpts) []string {
	args := []string{"exec"}
	if opts.Stdin || opts.TTY {
		args = append(args, "-i")
	}
	if opts.TTY {
		args = append(args, "-t", "-e", "TERM=xterm-256color")
	}
	if opts.User != "" {
		args = append(args, "-u", opts.User)
	}
	return append(append(args, name), cmd...)
}

func (dockerRuntime) ExecCommand(ctx context.Context, name string, cmd []string, opts ExecOpts) *exec.Cmd {
	return dockerCmd(ctx, execArgs(name, cmd, opts)...)
}

func (dockerRuntime) RunCommand(ctx context.Context, spec InstanceSpec) *exec.Cmd {
	return dockerCmd(ctx, append([]string{"run", "--rm", "--name", spec.Name}, spec.args()...)...)
}

func (dockerRuntime) PullImage(ctx context.Context, image string) error {
	_, err := dockerOutput(ctx, "pull", "--quiet", image)
	return err
}

// TransferImage sends an image built here to a node: through the registry when the tunnel
// relays it (nodes.json relay.registry), so the node fetches only the layers it lacks,
// usually just the app's own; otherwise, or if that fails, as a whole-image copy.
func (dockerRuntime) TransferImage(ctx context.Context, n *node, image string) error {
	if fleet.cfg.Relay.Registry != "" {
		err := transferViaRegistry(ctx, n, image)
		if err == nil {
			return nil
		}
		slog.Warn("sending an image through the registry failed; copying it whole", "image", image, "node", n.ID, "err", lastLine(err.Error()))
	}
	return copyImage(ctx, n, image)
}

const (
	// registryHere is the registry as Docker here and on the nodes (through their relay)
	// reach it: on loopback, where Docker pulls plain HTTP without being configured to.
	registryHere = "127.0.0.1:5050"
	// registryRelay is the relay that gives a node registryHere.
	registryRelay      = "tarmac-registry-relay"
	registryRelayImage = "alpine/socat:1.8.0.1"
	// registryTimeout bounds one push or pull, so a stalled link fails it (and it's retried).
	registryTimeout = 5 * time.Minute
)

func transferViaRegistry(ctx context.Context, n *node, image string) error {
	ref := registryHere + "/" + image
	registryMu.RLock() // not while the registry collects garbage (registry_gc.go)
	defer registryMu.RUnlock()
	here := withNode(ctx, fleet.node(localNode))
	if err := docker(here, io.Discard, "tag", image, ref); err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(here, registryTimeout)
	defer cancel()
	if _, err := dockerOutput(pctx, "push", "--quiet", ref); err != nil { // layers it has are skipped
		return fmt.Errorf("pushing %s: %w", image, err)
	}
	there := withNode(ctx, n)
	if err := ensureRegistryRelay(there); err != nil {
		return fmt.Errorf("starting the registry relay on %s: %w", n.ID, err)
	}
	gctx, cancel2 := context.WithTimeout(there, registryTimeout)
	defer cancel2()
	if _, err := dockerOutput(gctx, "pull", "--quiet", ref); err != nil {
		return fmt.Errorf("pulling %s on %s: %w", image, n.ID, err)
	}
	if err := docker(there, io.Discard, "tag", ref, image); err != nil {
		return err
	}
	docker(there, io.Discard, "rmi", ref) // it stays under its own name only
	return nil
}

// ensureRegistryRelay runs a node's registry relay if it isn't running: its loopback
// port to the SSH host's relay, which the tunnel carries to the registry here.
func ensureRegistryRelay(ctx context.Context) error {
	if st, err := runner.State(ctx, registryRelay); err == nil && st.Status == "running" {
		return nil
	}
	docker(ctx, io.Discard, "rm", "-f", registryRelay)
	return docker(ctx, io.Discard, "run", "-d", "--name", registryRelay, "--network", "host", "--restart", "unless-stopped",
		"--label", "tarmac.registry-relay=1", registryRelayImage,
		"TCP-LISTEN:"+portOf(registryHere)+",bind=127.0.0.1,fork,reuseaddr", "TCP:"+fleet.cfg.Relay.Registry)
}

// labelsOf is a service instance's labels: what it belongs to, for listing and cleanup.
func labelsOf(svc Service, extra ...string) []string {
	return append([]string{"tarmac.project=" + svc.env.project.Name, "tarmac.environment=" + svc.env.ID,
		"tarmac.service=" + svc.ID, "tarmac.service.name=" + svc.Name}, extra...)
}

// copyStall is how long an image copy may go without moving a byte before it's given up
// (and retried): a link to a node can stall without dropping, which nothing else notices.
const copyStall = 60 * time.Second

// copyImage streams docker save here, gzipped, into docker load on the node, giving up
// if it stops making progress for copyStall.
func copyImage(ctx context.Context, n *node, image string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var last atomic.Int64 // when bytes last moved (unix nanoseconds)
	last.Store(time.Now().UnixNano())
	var stalled atomic.Bool
	go func() {
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if time.Since(time.Unix(0, last.Load())) > copyStall {
					stalled.Store(true)
					cancel() // kills save and load
					return
				}
			}
		}
	}()
	save := dockerCmd(withNode(ctx, fleet.node(localNode)), "save", image)
	load := dockerCmd(withNode(ctx, n), "load")
	out, err := save.StdoutPipe()
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	var saveErrs, loadErrs bytes.Buffer
	save.Stderr, load.Stdin, load.Stdout, load.Stderr = &saveErrs, pr, io.Discard, &loadErrs
	if err := save.Start(); err != nil {
		return err
	}
	go func() {
		zw, _ := gzip.NewWriterLevel(pw, gzip.BestSpeed)
		_, err := io.Copy(zw, progress{out, &last}) // blocks while load isn't reading: no progress
		pw.CloseWithError(errors.Join(err, zw.Close()))
	}()
	loadErr := load.Run()
	pr.CloseWithError(io.ErrClosedPipe) // unblocks the compressor if load stopped early
	if stalled.Load() {
		save.Process.Kill()
		save.Wait()
		return fmt.Errorf("copying %s to %s: no progress for %s (the link to the node stalled)", image, n.ID, copyStall)
	}
	if loadErr != nil {
		save.Process.Kill()
		save.Wait()
		return fmt.Errorf("copying %s to %s: %w: %s", image, n.ID, loadErr, lastLine(loadErrs.String()+saveErrs.String()))
	}
	if err := save.Wait(); err != nil {
		return fmt.Errorf("copying %s to %s: %w: %s", image, n.ID, err, lastLine(saveErrs.String()))
	}
	return nil
}

// progress is a reader that notes when it last read something.
type progress struct {
	r    io.Reader
	last *atomic.Int64
}

func (p progress) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.last.Store(time.Now().UnixNano())
	}
	return n, err
}
