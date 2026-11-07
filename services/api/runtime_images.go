// dockerRuntime's images (RuntimeImages): inspecting, pulling and removing them on a
// node. Sending an image built here to another node is in runtime_transfer.go.

package main

import (
	"context"
	"net/http"
	"net/url"
)

// imageInspect is the part of an image's inspection the runtime reads.
type imageInspect struct {
	Id          string
	RepoDigests []string
	Config      ImageConfig
}

// inspectImage inspects an image on the context's node (or the node an instance of that
// name is on).
func inspectImage(ctx context.Context, image string) (imageInspect, error) {
	var ii imageInspect
	err := onNode(ctx, nodeFor(ctx, image), func(c *engineClient) error {
		return c.Call(ctx, http.MethodGet, "/images/"+image+"/json", nil, nil, &ii)
	})
	return ii, err
}

// HasImage says an image can be inspected.
func (dockerRuntime) HasImage(ctx context.Context, image string) bool {
	_, err := inspectImage(ctx, image)
	return err == nil
}

// ImageID is an image's ID, from inspecting it.
func (dockerRuntime) ImageID(ctx context.Context, image string) string {
	ii, _ := inspectImage(ctx, image)
	return ii.Id
}

// ImageDigests are the name@digest references an image was pulled as, from inspecting it.
func (dockerRuntime) ImageDigests(ctx context.Context, image string) []string {
	ii, _ := inspectImage(ctx, image)
	return ii.RepoDigests
}

// ImageConfig is an image's default environment and command, from inspecting it.
func (dockerRuntime) ImageConfig(ctx context.Context, image string) (ImageConfig, error) {
	ii, err := inspectImage(ctx, image)
	return ii.Config, err
}

// RemoveImage force-removes an image; a missing one is fine.
func (dockerRuntime) RemoveImage(ctx context.Context, image string) error {
	err := onNode(ctx, nodeFor(ctx, image), func(c *engineClient) error {
		return c.Call(ctx, http.MethodDelete, "/images/"+image, url.Values{"force": {"1"}}, nil, nil)
	})
	if isEngineStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// PullImage is docker pull, quietly, on the context's node.
func (dockerRuntime) PullImage(ctx context.Context, image string) error {
	_, err := dockerOutput(ctx, "pull", "--quiet", image)
	return err
}
