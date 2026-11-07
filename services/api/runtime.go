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
//
// This file holds the interfaces and the types they share. The Docker implementation is
// in runtime_containers.go, runtime_spec.go, runtime_exec.go, runtime_logs.go,
// runtime_volumes.go, runtime_networks.go and runtime_images.go.

package main

import (
	"context"
	"io"
	"os/exec"
	"time"
)

// Runtime runs instances: every capability below, together. Callers that need only one
// can take its narrower interface. Errors for an instance that doesn't exist are
// goneContainer.
type Runtime interface {
	RuntimeInstances
	RuntimeExecs
	RuntimeLogs
	RuntimeResources
	RuntimeVolumes
	RuntimeNetworks
	RuntimeImages
	RuntimeInventory
}

// RuntimeInstances starts, stops and inspects instances.
type RuntimeInstances interface {
	// Start creates and starts an instance that runs until stopped, and is restarted if
	// it exits. A failed start leaves nothing behind. Output from starting goes to log.
	Start(ctx context.Context, spec InstanceSpec, log io.Writer) error
	// Run runs an instance to completion (a job run, a pre-deploy command), sending its
	// output to out, and removes it. If ctx ends first, the instance is removed. A
	// non-zero exit is an error with an ExitCode() int method.
	Run(ctx context.Context, spec InstanceSpec, out io.Writer) error
	// Stop stops instances, giving them grace (0: the runtime's default) to exit.
	Stop(ctx context.Context, grace time.Duration, names ...string) error
	// Resume starts stopped instances again, as they were.
	Resume(ctx context.Context, names ...string) error
	// Restart stops an instance and starts it again, as it was.
	Restart(ctx context.Context, name string) error
	// Remove stops and deletes instances (not their volumes); missing ones are fine.
	Remove(ctx context.Context, names ...string) error
	// State is an instance's status, exit code, restarts and image.
	State(ctx context.Context, name string) (InstanceState, error)
	// List names the instances with a label (key=value), with their labels; all
	// includes stopped ones. On the context's node.
	List(ctx context.Context, label string, all bool) ([]InstanceInfo, error)
}

// RuntimeExecs runs commands inside instances.
type RuntimeExecs interface {
	// Exec runs a command inside an instance; its output goes to out. Commands may carry
	// engines.ExecEnv elements, for secrets. A non-zero exit is an error with an
	// ExitCode() int method.
	Exec(ctx context.Context, name string, cmd []string, out io.Writer, opts ...ExecOpts) error
	// ExecOutput runs a command inside an instance and returns its output, trimmed; on
	// failure, the error carries the output.
	ExecOutput(ctx context.Context, name string, cmd []string) (string, error)
	// ExecCommand is a command inside an instance for the caller to run, for streams
	// (backups, restores, terminals, the console).
	ExecCommand(ctx context.Context, name string, cmd []string, opts ExecOpts) *exec.Cmd
	// RunCommand is Run for the caller to start, for separate stdout and stderr.
	RunCommand(ctx context.Context, spec InstanceSpec) *exec.Cmd
}

// RuntimeLogs reads instances' output.
type RuntimeLogs interface {
	// Logs writes an instance's last lines of output, then, with follow, what follows.
	Logs(ctx context.Context, name string, tail int, follow bool, out io.Writer) error
	// FollowLogs streams an instance's output, each line timestamped (RFC 3339), from
	// since (zero: all) until it stops.
	FollowLogs(ctx context.Context, name string, since time.Time, stdout, stderr io.Writer) error
}

// RuntimeResources measures instances' use and sets their limits.
type RuntimeResources interface {
	// Stats samples instances' use; ones that can't be sampled are left out, and it
	// fails only if none could be.
	Stats(ctx context.Context, names []string) ([]InstanceStats, error)
	// Limits are an instance's CPU (in billionths of a core) and memory (bytes) limits.
	Limits(ctx context.Context, name string) (nanoCPUs, memory int64, err error)
	// SetLimits changes running instances' limits (cores, MB; 0 leaves one as it is).
	SetLimits(ctx context.Context, cpu float64, memoryMB int, names ...string) error
}

// RuntimeVolumes manages the volumes instances mount, and measures them.
type RuntimeVolumes interface {
	// CreateVolume creates a volume with labels (key=value), on the context's node, else
	// where a volume of that name is known to be.
	CreateVolume(ctx context.Context, name string, labels ...string) error
	// RemoveVolumes deletes volumes; missing ones are fine.
	RemoveVolumes(ctx context.Context, names ...string) error
	// ListVolumes names the volumes with a label (key=value; empty: all), on the context's node.
	ListVolumes(ctx context.Context, label string) ([]string, error)
	// VolumeExists says a volume exists (false also when its node can't be asked).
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
}

// RuntimeNetworks manages environments' private networks.
type RuntimeNetworks interface {
	// EnsureNetwork creates an environment's private network if it doesn't exist;
	// EnsureClusterNetwork one that spans a cluster's nodes (on its manager).
	EnsureNetwork(ctx context.Context, name string) error
	EnsureClusterNetwork(ctx context.Context, name string) error
	// RemoveNetwork deletes a network.
	RemoveNetwork(ctx context.Context, name string) error
}

// RuntimeImages manages the images instances start from, on each node.
type RuntimeImages interface {
	// HasImage says an image is on the context's node.
	HasImage(ctx context.Context, image string) bool
	// PullImage fetches an image from its registry to the context's node.
	PullImage(ctx context.Context, image string) error
	// ImageID identifies an image's current content ("" if it isn't there).
	ImageID(ctx context.Context, image string) string
	// ImageDigests are the name@digest references an image was pulled as (none if it
	// isn't there).
	ImageDigests(ctx context.Context, image string) []string
	// RemoveImage deletes an image, even if instances use it; a missing one is fine.
	RemoveImage(ctx context.Context, image string) error
	// ImageConfig is what an image runs by default.
	ImageConfig(ctx context.Context, image string) (ImageConfig, error)
	// TransferImage copies an image built here to node n.
	TransferImage(ctx context.Context, n *node, image string) error
}

// RuntimeInventory lists what a node holds.
type RuntimeInventory interface {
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

	// ExtraNetworks are more networks it joins beside Network, without aliases: the
	// storage network, for a database that archives (storage_relay.go).
	ExtraNetworks []string
}

// Mount is a volume an instance mounts, and where.
type Mount struct{ Volume, Path string }

// VolumeMount is a running instance that mounts a volume, and where.
type VolumeMount struct{ Instance, Path string }

// Publish exposes an instance's port on its node at HostIP:HostPort.
type Publish struct {
	HostIP   string
	HostPort int
	Port     int
}

// InstanceState is how an instance is doing, as the runtime last saw it.
type InstanceState struct {
	Status   string // running, restarting, exited, created...
	ExitCode int
	Restarts int
	Image    string // the image's ID, to compare with ImageID
}

// InstanceInfo is an instance as List finds it.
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

// dockerRuntime runs instances as Docker containers, over each node's Engine API
// (engineapi.go); pulls, image transfers and the commands callers run themselves
// (ExecCommand, RunCommand) use the docker CLI.
type dockerRuntime struct{}

// labelsOf is a service instance's labels: what it belongs to, for listing and cleanup.
func labelsOf(svc Service, extra ...string) []string {
	return append([]string{"tarmac.project=" + svc.env.project.Name, "tarmac.environment=" + svc.env.ID,
		"tarmac.service=" + svc.ID, "tarmac.service.name=" + svc.Name}, extra...)
}
