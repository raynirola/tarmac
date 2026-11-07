// dockerRuntime's instances as containers: creating, starting, running to completion,
// stopping, removing, inspecting and listing them (RuntimeInstances), and a node's
// inventory (RuntimeInventory), over the Engine API (engineapi.go). The create request
// is built in runtime_spec.go.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tarmac/api/internal/dockerapi"
)

// createContainer creates spec's container on n, pulling its image first if n lacks it,
// and records where it is. It returns the container's ID.
func createContainer(ctx context.Context, n *node, spec InstanceSpec, log io.Writer) (string, error) {
	body, err := spec.create()
	if err != nil {
		return "", err
	}
	var created struct{ Id string }
	q := url.Values{"name": {spec.Name}}
	err = onNode(ctx, n, func(c *engineClient) error {
		return c.Call(ctx, http.MethodPost, "/containers/create", q, body, &created)
	})
	if isEngineStatus(err, http.StatusNotFound) && strings.Contains(err.Error(), "No such image") {
		if !pullsWhenMissing(spec.Image) {
			return "", errors.New("the deployment's image is missing; deploy again to build it")
		}
		fmt.Fprintln(log, "pulling the image")
		if err := (dockerRuntime{}).PullImage(withNode(ctx, n), spec.Image); err != nil {
			return "", err
		}
		err = onNode(ctx, n, func(c *engineClient) error {
			return c.Call(ctx, http.MethodPost, "/containers/create", q, body, &created)
		})
	}
	if err != nil {
		return "", err
	}
	fleet.record(spec.Name, n)
	return created.Id, nil
}

// pullsWhenMissing reports whether createContainer may pull an image a node lacks: not
// one the platform built, which reaches nodes only from here (ensureImage) and under a
// name that would otherwise be looked up on Docker Hub, nor one that names the
// platform's own repository or a registry that isn't public.
func pullsWhenMissing(image string) bool {
	if builtHere(image) {
		return false
	}
	_, err := normaliseImageRef(image)
	return err == nil
}

// Start creates and starts spec's container; one created but not started is removed.
func (dockerRuntime) Start(ctx context.Context, spec InstanceSpec, log io.Writer) error {
	n := nodeFor(ctx, spec.volumes()...)
	id, err := createContainer(ctx, n, spec, log)
	if err != nil {
		return err
	}
	err = onNode(ctx, n, func(c *engineClient) error {
		return c.Call(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
	})
	if err != nil {
		removeContainer(context.WithoutCancel(ctx), n, id) // created but not started
	}
	return err
}

// Run starts spec's container without a restart policy, streams its output to out until
// it exits, and removes it. A non-zero exit is an *exitError.
func (dockerRuntime) Run(ctx context.Context, spec InstanceSpec, out io.Writer) error {
	spec.NoRestart = true
	n := nodeFor(ctx, spec.volumes()...)
	id, err := createContainer(ctx, n, spec, out)
	if err != nil {
		return err
	}
	defer removeContainer(context.WithoutCancel(ctx), n, id)
	c := engineOf(n)
	if err := c.Call(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil); err != nil {
		return err
	}
	// Its output until it exits; the logs stream ends then.
	logs := url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {"1"}}
	if err := c.Stream(ctx, http.MethodGet, "/containers/"+id+"/logs", logs, nil, out, out); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var exit struct{ StatusCode int }
	if err := c.Call(ctx, http.MethodPost, "/containers/"+id+"/wait", nil, nil, &exit); err != nil {
		return err
	}
	if exit.StatusCode != 0 {
		return &exitError{Code: exit.StatusCode}
	}
	return nil
}

// removeContainer force-removes a container (by name or ID) on n; a missing one is fine.
func removeContainer(ctx context.Context, n *node, name string) error {
	err := onNode(ctx, n, func(c *engineClient) error {
		return c.Call(ctx, http.MethodDelete, "/containers/"+name, url.Values{"force": {"1"}}, nil, nil)
	})
	if isEngineStatus(err, http.StatusNotFound) { // docker rm -f: gone is gone
		return nil
	}
	return err
}

// each does fn for every name, on its node, and joins the errors. Empty names are skipped.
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
	return onNode(ctx, n, func(c *engineClient) error { return c.Call(ctx, http.MethodPost, path, q, nil, nil) })
}

// Stop stops containers, each on its node, with grace rounded down to whole seconds.
func (dockerRuntime) Stop(ctx context.Context, grace time.Duration, names ...string) error {
	var q url.Values
	if grace > 0 {
		q = url.Values{"t": {strconv.Itoa(int(grace.Seconds()))}}
	}
	return each(ctx, names, func(n *node, name string) error { return post(ctx, n, "/containers/"+name+"/stop", q) })
}

// Resume starts stopped containers again, each on its node.
func (dockerRuntime) Resume(ctx context.Context, names ...string) error {
	return each(ctx, names, func(n *node, name string) error { return post(ctx, n, "/containers/"+name+"/start", nil) })
}

// Restart restarts a container on its node.
func (dockerRuntime) Restart(ctx context.Context, name string) error {
	return post(ctx, nodeFor(ctx, name), "/containers/"+name+"/restart", nil)
}

// Remove force-removes containers, each on its node; missing ones are fine.
func (dockerRuntime) Remove(ctx context.Context, names ...string) error {
	return each(ctx, names, func(n *node, name string) error { return removeContainer(ctx, n, name) })
}

// containerInspect is the part of a container's inspection the runtime reads.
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

// inspectContainer inspects a container on its node.
func inspectContainer(ctx context.Context, name string) (containerInspect, error) {
	var ci containerInspect
	err := onNode(ctx, nodeFor(ctx, name), func(c *engineClient) error {
		return c.Call(ctx, http.MethodGet, "/containers/"+name+"/json", nil, nil, &ci)
	})
	return ci, err
}

// State is a container's state, from inspecting it.
func (dockerRuntime) State(ctx context.Context, name string) (InstanceState, error) {
	ci, err := inspectContainer(ctx, name)
	return InstanceState{Status: ci.State.Status, ExitCode: ci.State.ExitCode, Restarts: ci.RestartCount, Image: ci.Image}, err
}

// containerSummary is a container as a listing describes it.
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

// name is the container's name, without the API's leading slash.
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

// listContainers lists c's containers matching filter (key, value pairs, as
// dockerapi.Filters takes them); all includes stopped ones. It asks once.
func listContainers(ctx context.Context, c *engineClient, all bool, filter ...string) ([]containerSummary, error) {
	q := dockerapi.Filters(filter...)
	if all {
		q.Set("all", "1")
	}
	var list []containerSummary
	err := c.Call(ctx, http.MethodGet, "/containers/json", q, nil, &list)
	return list, err
}

// List lists the context's node's containers with a label.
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

// Inventory asks once, without waiting out a dropped link: it's how a node is found down.
// Only listing the containers can fail it; volumes it can't list are left out.
func (dockerRuntime) Inventory(ctx context.Context) ([]string, []string, error) {
	c := engineOf(nodeFor(ctx))
	ctrs, err := listContainers(ctx, c, true)
	if err != nil {
		return nil, nil, err
	}
	var vols volumeList
	c.Call(ctx, http.MethodGet, "/volumes", nil, nil, &vols)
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
