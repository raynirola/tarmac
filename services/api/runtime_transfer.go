// Sending an image built here to a remote node (TransferImage): through the registry,
// which the SSH tunnel relays to the nodes (tunnel.go), so a node fetches only the
// layers it lacks; or, without it, as a whole-image copy, docker save into docker load.
// The registry's garbage collection is in registry_gc.go; deciding when an image needs
// sending is ensureImage (nodes_images.go).

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"
)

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

// transferViaRegistry pushes an image here to the registry and has node n pull it,
// leaving it under its own name only. Garbage collection waits while it runs.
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
