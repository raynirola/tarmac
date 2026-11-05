package main

// Deploying a prebuilt image: `tarmac deploy --image ghcr.io/acme/web:1.4` runs a public
// image as is, with no build. Each node pulls it itself (images built here are copied
// instead, nodes.go), and redeploys, config changes and rollbacks pull it again where it's
// missing. Images that listen on their own port, not $PORT, set it with
// `tarmac config set port 80`.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const triggerImage = "image"

// imageRef is a Docker image reference: [registry/]name[:tag][@digest].
var imageRef = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)*(:[\w][\w.-]{0,127})?(@sha256:[a-f0-9]{64})?$`)

// builtHere reports whether an image was built by the platform (and lives on this host
// until copied), rather than pulled from a registry.
func builtHere(image string) bool { return strings.HasPrefix(image, "tarmac/") }

// POST .../services/{service}/deploy-image {"image": "nginx:1.27"}
func (s *server) handleDeployImage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Image string `json:"image"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	req.Image = strings.TrimSpace(req.Image)
	if !imageRef.MatchString(req.Image) || builtHere(req.Image) { // before creating anything
		writeErr(w, badRequestf("%q isn't an image to pull, e.g. nginx:1.27 or ghcr.io/acme/web:1.4", req.Image))
		return
	}
	var svc Service
	var err error
	if typ := r.URL.Query().Get("type"); r.URL.Query().Get("create") == "1" { // like uploads
		if typ == "" {
			typ = typeApp
		}
		if typ != typeApp && typ != typeWorker {
			writeErr(w, badRequestf("deploys can create apps and workers; create scheduled jobs first"))
			return
		}
		svc, err = s.ensureService(context.WithoutCancel(r.Context()), r.PathValue("project"), r.PathValue("env"), r.PathValue("service"), typ)
	} else {
		svc, err = s.pathService(r)
	}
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
		deployPlan{Image: req.Image, Pull: true, Reason: "deploying image " + req.Image})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// pullImage pulls an image on a node, retrying a registry or network hiccup. A missing
// image or tag fails at once.
func pullImage(ctx context.Context, n *node, image string, log io.Writer) error {
	nctx := withNode(ctx, n)
	if docker(nctx, io.Discard, "image", "inspect", image) == nil {
		return nil
	}
	start := time.Now()
	var out string
	err := retry(ctx, 3, "pulling "+image+" on "+n.ID, func() error {
		var err error
		out, err = dockerOutput(nctx, "pull", "--quiet", image)
		if err != nil && pullNotFound(err) {
			return nil // reported below, without retrying
		}
		return err
	})
	if err == nil && out == "" {
		_, err = dockerOutput(nctx, "image", "inspect", image)
		if err != nil {
			return fmt.Errorf("image %s wasn't found (is it public, and is the tag right?)", image)
		}
	}
	if err != nil {
		return infra(fmt.Errorf("pulling %s on %s: %w", image, n.ID, err))
	}
	where := ""
	if n.remote() {
		where = " on " + n.ID
	}
	fmt.Fprintf(log, "==> pulled %s%s in %s\n", image, where, time.Since(start).Round(100*time.Millisecond))
	return nil
}

func pullNotFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "manifest unknown") ||
		strings.Contains(msg, "pull access denied") || strings.Contains(msg, "repository does not exist")
}
