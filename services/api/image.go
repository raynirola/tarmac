// Deploying a prebuilt image: `tarmac deploy --image ghcr.io/acme/web:1.4` runs a public
// image as is, with no build. The reference is checked and normalised (image_ref.go),
// each node pulls it itself by its full name (images built here are copied instead,
// nodes.go), and the deployment is pinned to the digest the first pull got, which
// redeploys, scaling and rollbacks pull again where it's missing. Images that listen on
// their own port, not $PORT, set it with `tarmac config set port 80`.

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// triggerImage is the trigger of deployments of a prebuilt image.
const triggerImage = "image"

// imageRef is a Docker image reference: [registry/]name[:tag][@digest].
var imageRef = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)*(:[\w][\w.-]{0,127})?(@sha256:[a-f0-9]{64})?$`)

// builtHere reports whether an image was built by the platform (and lives on this host
// until copied), rather than pulled from a registry.
func builtHere(image string) bool { return strings.HasPrefix(image, "tarmac/") }

// handleDeployImage deploys {"image": "nginx:1.27"} to the service. Like uploads,
// with ?create=1 it creates the project, environment and service (as ?type=, default
// app) if they don't exist.
func (s *server) handleDeployImage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Image string `json:"image"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	req.Image = strings.TrimSpace(req.Image)
	image, err := checkPullImage(r.Context(), req.Image) // before creating anything
	if err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathOrNewService(r, "deploys can create apps and workers; create scheduled jobs first")
	switch {
	case err != nil:
	case !runsCode(svc.Type):
		err = badRequestf("%s is a %s; images deploy to apps, workers and scheduled jobs", svc.Name, svc.Type)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	d, err := s.startDeployment(context.WithoutCancel(r.Context()), svc, triggerImage, "",
		deployPlan{Image: image, Pull: true, Reason: "deploying image " + req.Image})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// pullUserImage gets a user's registry image onto node n by pulling it by its full
// name from its public registry, never by matching an image the node already holds (a
// node holds every workspace's builds, and Docker reads short names as local tags and
// hex strings as image IDs). An image pinned to a digest that the node already has under
// that name needs no pull: a digest names its content. A missing image or tag fails at
// once.
func pullUserImage(ctx context.Context, n *node, image string, log io.Writer) error {
	r, err := normaliseImageRef(image)
	if err != nil {
		return err
	}
	if err := checkRegistryHost(ctx, r, image); err != nil {
		return err
	}
	ref := r.String()
	if r.Digest != "" && runner.HasImage(withNode(ctx, n), ref) {
		return nil
	}
	return fetchImage(ctx, n, ref, shownImage(ref), log)
}

// pullImage pulls one of the platform's own public images (a database engine's, say)
// on a node, unless it's there already, retrying a registry or network hiccup. A missing
// image or tag fails at once. Users' images go through pullUserImage.
func pullImage(ctx context.Context, n *node, image string, log io.Writer) error {
	if runner.HasImage(withNode(ctx, n), image) {
		return nil
	}
	return fetchImage(ctx, n, image, image, log)
}

// fetchImage runs docker pull for image on node n, retrying a registry or network
// hiccup; a missing image or tag fails at once. shown names the image in messages.
func fetchImage(ctx context.Context, n *node, image, shown string, log io.Writer) error {
	nctx := withNode(ctx, n)
	start := time.Now()
	notFound := false
	err := retry(ctx, 3, "pulling "+image+" on "+n.ID, func() error {
		err := runner.PullImage(nctx, image)
		if err != nil && pullNotFound(err) {
			notFound = true
			return nil // reported below, without retrying
		}
		return err
	})
	if err == nil && notFound { // not by falling back on an image of that name the node has
		return fmt.Errorf("image %s wasn't found (is it public, and is the tag right?)", shown)
	}
	if err != nil {
		return infra(fmt.Errorf("pulling %s: %w", shown, err))
	}
	fmt.Fprintf(log, "==> pulled %s in %s\n", shown, time.Since(start).Round(100*time.Millisecond))
	return nil
}

// pullNotFound reports whether a pull failed because the image or tag doesn't exist
// (or isn't public), which retrying won't fix.
func pullNotFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "manifest unknown") ||
		strings.Contains(msg, "pull access denied") || strings.Contains(msg, "repository does not exist")
}
