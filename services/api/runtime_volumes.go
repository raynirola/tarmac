// dockerRuntime's volumes (RuntimeVolumes): creating, removing and listing Docker
// volumes, which containers mount them, and how much each holds, over the Engine API.
// Volumes as services see them (names, limits, usage readings) are in volumes.go and
// volumes_usage.go.

package main

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"tarmac/api/internal/dockerapi"
)

// CreateVolume creates a Docker volume with labels and records where it is.
func (dockerRuntime) CreateVolume(ctx context.Context, name string, labels ...string) error {
	l := map[string]string{}
	for _, kv := range labels {
		k, v, _ := strings.Cut(kv, "=")
		l[k] = v
	}
	n := nodeFor(ctx, name)
	err := onNode(ctx, n, func(c *engineClient) error {
		return c.Call(ctx, http.MethodPost, "/volumes/create", nil, map[string]any{"Name": name, "Labels": l}, nil)
	})
	if err == nil {
		fleet.record(name, n)
	}
	return err
}

// RemoveVolumes force-removes Docker volumes, each on its node; missing ones are fine.
func (dockerRuntime) RemoveVolumes(ctx context.Context, names ...string) error {
	return each(ctx, names, func(n *node, name string) error {
		err := onNode(ctx, n, func(c *engineClient) error {
			return c.Call(ctx, http.MethodDelete, "/volumes/"+name, url.Values{"force": {"1"}}, nil, nil)
		})
		if isEngineStatus(err, http.StatusNotFound) {
			return nil
		}
		return err
	})
}

// volumeList is a volume listing, or the volumes part of the daemon's disk usage.
type volumeList struct {
	Volumes []struct {
		Name      string
		UsageData *struct{ Size int64 }
	}
}

// ListVolumes lists the context's node's volumes with a label.
func (dockerRuntime) ListVolumes(ctx context.Context, label string) ([]string, error) {
	var list volumeList
	err := onNode(ctx, nodeFor(ctx), func(c *engineClient) error {
		return c.Call(ctx, http.MethodGet, "/volumes", dockerapi.Filters("label", label), nil, &list)
	})
	names := make([]string, 0, len(list.Volumes))
	for _, v := range list.Volumes {
		names = append(names, v.Name)
	}
	return names, err
}

// VolumeExists inspects a volume on its node.
func (dockerRuntime) VolumeExists(ctx context.Context, name string) bool {
	return onNode(ctx, nodeFor(ctx, name), func(c *engineClient) error {
		return c.Call(ctx, http.MethodGet, "/volumes/"+name, nil, nil, nil)
	}) == nil
}

// InstanceVolumes names a container's named volumes, from inspecting it.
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

// UsingVolume lists the containers, running or not, that mount a volume on its node.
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

// VolumeMounts lists the context's node's running containers and the volumes they mount.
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

// VolumeUsage is the daemon's disk usage of the context's node's volumes (docker system
// df, which walks every volume); ones it couldn't size are left out.
func (dockerRuntime) VolumeUsage(ctx context.Context) (map[string]int64, error) {
	var df volumeList
	err := onNode(ctx, nodeFor(ctx), func(c *engineClient) error {
		return c.Call(ctx, http.MethodGet, "/system/df", url.Values{"type": {"volume"}}, nil, &df)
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
