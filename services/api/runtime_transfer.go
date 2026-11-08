// Sending an image built here to a remote node (TransferImage): through the registry,
// which the SSH tunnel relays to the nodes (tunnel.go), so a node fetches only the
// layers it lacks; or, without it, as a whole-image copy, docker save into docker load.
// Tokens the registry refuses fail the transfer and show in /healthz.
// The registry's garbage collection is in registry_gc.go; deciding when an image needs
// sending is ensureImage (nodes_images.go).
//
// Every push and pull carries a token the API mints for it, scoped to the image's one
// repository and its workspace (registry_auth.go, registry_scope.go), handed to the
// node's Docker daemon in that request alone (X-Registry-Auth); no docker config holds
// a registry credential. The registry is reachable only from this host's loopback
// and, through the tunnel, from the nodes themselves, never from containers (each
// node's network policy, egress.go). Nodes pull by digest, so even a tag changed
// between the push and the pull can't swap the image.

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// TransferImage sends an image built here to a node: through the registry when the tunnel
// relays it (nodes.json relay.registry), so the node fetches only the layers it lacks,
// usually just the app's own; otherwise, or if the registry fails for another reason
// than its tokens, as a whole-image copy. A token the registry refuses, or one that
// can't be made, fails the transfer (errRegistryTokens): copying whole would hide that
// every transfer is broken; /healthz says so too (registryTokenStatus).
func (dockerRuntime) TransferImage(ctx context.Context, n *node, image string) error {
	if fleet.cfg.Relay.Registry != "" {
		err := transferViaRegistry(ctx, n, image)
		if err == nil || errors.Is(err, errRegistryTokens) {
			return err
		}
		slog.Warn("sending an image through the registry failed; copying it whole", "image", image, "node", n.ID, "err", lastLine(err.Error()))
	}
	return copyImage(ctx, n, image)
}

// errRegistryTokens marks a transfer the registry refused the platform's token for, or
// that no token could be made for.
var errRegistryTokens = errors.New("the registry refused the platform's token")

// registryTokenError is err, from making a token or from a push or pull, marked
// errRegistryTokens if it's about the token.
func registryTokenError(err error, minting bool) error {
	if err == nil || !minting && !registryRefusedToken(err.Error()) {
		return err
	}
	return fmt.Errorf("%w: %w", errRegistryTokens, err)
}

// registryRefusedToken reports whether a push's or pull's error is the registry
// refusing its token, as Docker words it.
func registryRefusedToken(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "unauthorized") || strings.Contains(msg, "authentication required") || strings.Contains(msg, "denied:")
}


// The registry as the nodes reach it, and the relay that reaches it.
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

// transferViaRegistry pushes an image here to the registry and has node n pull it by
// the digest the push stored, so a tag changed in between can't swap the image, leaving
// it under its own name only. The push and the pull each carry a token for the image's
// one repository, from its workspace's subject (imageSubject): push and pull here, pull
// only on the node. Garbage collection waits while it runs.
func transferViaRegistry(ctx context.Context, n *node, image string) error {
	subject, err := imageSubject(image)
	if err != nil {
		return registryTokenError(err, true)
	}
	ref := registryHere + "/" + image
	registryMu.RLock() // not while the registry collects garbage (registry_gc.go)
	defer registryMu.RUnlock()
	here := withNode(ctx, fleet.node(localNode))
	if err := docker(here, io.Discard, "tag", image, ref); err != nil {
		return err
	}
	if err := pushToRegistry(here, subject, ref); err != nil { // layers it has are skipped
		return fmt.Errorf("pushing %s: %w", image, err)
	}
	digests, err := dockerOutput(here, "image", "inspect", "--format", "{{json .RepoDigests}}", ref)
	if err != nil {
		return fmt.Errorf("pushing %s: %w", image, err)
	}
	pinned := pushedDigest(digests, ref)
	if pinned == "" {
		return fmt.Errorf("pushing %s: the registry returned no digest", image)
	}
	there := withNode(ctx, n)
	if err := ensureRegistryRelay(there, n.ID); err != nil {
		return fmt.Errorf("preparing to send %s: %w", image, err)
	}
	if err := pullFromRegistry(there, subject, pinned); err != nil {
		return fmt.Errorf("receiving %s: %w", image, err)
	}
	if err := docker(there, io.Discard, "tag", pinned, image); err != nil {
		return err
	}
	docker(there, io.Discard, "rmi", pinned) // it stays under its own name only
	return nil
}

// pushToRegistry pushes ref (registryHere/repository:tag) from the context's node,
// with a push token for its repository from subject, within registryTimeout.
func pushToRegistry(ctx context.Context, subject, ref string) error {
	name, tag := splitImageTag(ref)
	return registryImageCall(ctx, subject, name, []string{"pull", "push"},
		"/images/"+name+"/push", url.Values{"tag": {tag}})
}

// pullFromRegistry pulls pinned (registryHere/repository@sha256:...) on the context's
// node, with a pull-only token for its repository from subject, within registryTimeout.
func pullFromRegistry(ctx context.Context, subject, pinned string) error {
	name, digest, _ := strings.Cut(pinned, "@")
	return registryImageCall(ctx, subject, name, []string{"pull"},
		"/images/create", url.Values{"fromImage": {name}, "tag": {digest}})
}

// registryImageCall makes a push or pull request (path, q) to the context's node's
// Docker for name (registryHere/repository), handing it a token from subject for that
// repository and actions alone, and reads its progress to the end. Each attempt (after
// a dropped link) gets a token of its own.
func registryImageCall(ctx context.Context, subject, name string, actions []string, path string, q url.Values) error {
	repo, ok := strings.CutPrefix(name, registryHere+"/")
	if !ok {
		return fmt.Errorf("%s isn't in the platform's registry", name)
	}
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	return onNode(ctx, nodeOrLocal(ctx), func(c *engineClient) error {
		token, err := issueRegistryToken(subject, repositoryAccess(repo, actions...))
		if err != nil {
			return registryTokenError(err, true)
		}
		header := http.Header{"X-Registry-Auth": {registryAuthHeader(token)}}
		resp, err := c.RequestWithHeader(ctx, http.MethodPost, path, q, header, nil)
		if err != nil {
			return registryTokenError(err, false)
		}
		defer resp.Body.Close()
		return registryTokenError(readImageProgress(resp.Body), false)
	})
}

// splitImageTag splits a reference without a digest into its name and tag ("latest"
// when it has none).
func splitImageTag(ref string) (name, tag string) {
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i], ref[i+1:]
	}
	return ref, "latest"
}

// imageProgress is one message of a push or pull's progress stream; only its error
// matters here.
type imageProgress struct {
	Error       string `json:"error"`
	ErrorDetail *struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

// readImageProgress reads a push or pull's progress stream to its end: the daemon
// answers 200 at once and reports a failure as the stream's last message. A stream cut
// off before its end is a failure too.
func readImageProgress(r io.Reader) error {
	dec := json.NewDecoder(r)
	for {
		var m imageProgress
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading the daemon's progress: %w", err)
		}
		if m.ErrorDetail != nil && m.ErrorDetail.Message != "" {
			return errors.New(m.ErrorDetail.Message)
		}
		if m.Error != "" {
			return errors.New(m.Error)
		}
	}
}

// pushedDigest picks ref's repository@digest out of an image's RepoDigests (as JSON),
// "" if it has none there.
func pushedDigest(repoDigests, ref string) string {
	var list []string
	if json.Unmarshal([]byte(repoDigests), &list) != nil {
		return ""
	}
	repo := ref
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		repo = ref[:i] // without the tag
	}
	for _, d := range list {
		if strings.HasPrefix(d, repo+"@sha256:") {
			return d
		}
	}
	return ""
}

// ensureRegistryRelay runs node id's registry relay (on the context's node) if one with
// the current spec isn't running: its loopback port to the SSH host's relay, which the
// tunnel carries to the registry here, from the helper image (pinned by
// TARMAC_HELPER_IMAGE). Its label holds the spec, so a changed target or a re-pinned
// image replaces it. One transfer to a node at a time checks and replaces it
// (registryRelayLocks), so two never remove the relay the other just started.
func ensureRegistryRelay(ctx context.Context, id string) error {
	mu := registryRelayLocks.of(id)
	mu.Lock()
	defer mu.Unlock()
	image := helperImage()
	spec := registryRelaySpec(fleet.cfg.Relay.Registry, image)
	if list, err := runner.List(ctx, "tarmac.registry-relay="+spec, false); err == nil && len(list) > 0 {
		return nil
	}
	docker(ctx, io.Discard, "rm", "-f", registryRelay)
	return docker(ctx, io.Discard, "run", "-d", "--name", registryRelay, "--network", "host", "--restart", "unless-stopped",
		"--label", "tarmac.registry-relay="+spec, image,
		"TCP-LISTEN:"+portOf(registryHere)+",bind=127.0.0.1,fork,reuseaddr", "TCP:"+fleet.cfg.Relay.Registry)
}

// registryRelayLocks serializes setting up each node's registry relay.
var registryRelayLocks nodeLocks

// registryRelaySpec is what a registry relay does: forward to target, run from image.
func registryRelaySpec(target, image string) string {
	return target + " " + image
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
	go watchCopyStall(ctx, cancel, &last, &stalled)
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
		return fmt.Errorf("sending %s: no progress for %s", image, copyStall)
	}
	if loadErr != nil {
		save.Process.Kill()
		save.Wait()
		return fmt.Errorf("sending %s: %w: %s", image, loadErr, lastLine(loadErrs.String()+saveErrs.String()))
	}
	if err := save.Wait(); err != nil {
		return fmt.Errorf("sending %s: %w: %s", image, err, lastLine(saveErrs.String()))
	}
	return nil
}

// watchCopyStall checks every 5 seconds when a copy last moved bytes; once that's over
// copyStall ago, it sets stalled and cancels the copy (killing save and load). It
// returns when ctx ends.
func watchCopyStall(ctx context.Context, cancel context.CancelFunc, last *atomic.Int64, stalled *atomic.Bool) {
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
}

// progress is a reader that notes when it last read something.
type progress struct {
	r    io.Reader
	last *atomic.Int64
}

// Read reads from the underlying reader, noting the time if it got any bytes.
func (p progress) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.last.Store(time.Now().UnixNano())
	}
	return n, err
}
