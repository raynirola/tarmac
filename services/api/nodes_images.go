// Getting an image onto the node that runs it: registry images are pulled there; images
// built here are sent once per node, a couple at a time, and checked. How an image is
// sent is TransferImage (runtime_transfer.go).

package main

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// imageCopies keeps one copy of an image to a node at a time.
var imageCopies sync.Map // node/image → *sync.Mutex

// copySlots bounds how many images cross the SSH tunnel at once: a burst of deploys (a
// push to several linked repos) used to send them all together, each taking many
// minutes, and starve the tunnel's Docker and health-check traffic.
var copySlots = make(chan struct{}, 2)

// ensureImage copies an image built here to a remote node, if it isn't there yet. The
// copy is compressed (docker load takes gzip), checked, and retried if it fails.
// Registry images (deployed with --image) are pulled by the node instead, always by
// their full name (pullUserImage).
func ensureImage(ctx context.Context, n *node, image string, log io.Writer) error {
	if !builtHere(image) {
		return pullUserImage(ctx, n, image, log)
	}
	if !n.remote() {
		return nil
	}
	mu, _ := imageCopies.LoadOrStore(n.ID+"/"+image, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	nctx := withNode(ctx, n)
	if runner.HasImage(nctx, image) {
		return nil
	}
	select {
	case copySlots <- struct{}{}:
		defer func() { <-copySlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	start := time.Now()
	err := retry(ctx, 3, "copying "+image+" to "+n.ID, func() error {
		if err := runner.TransferImage(ctx, n, image); err != nil {
			return err
		}
		if !runner.HasImage(nctx, image) {
			return fmt.Errorf("the image isn't on %s after loading it", n.ID)
		}
		return nil
	})
	if err != nil {
		return infra(err)
	}
	fmt.Fprintf(log, "==> copied the image in %s\n", time.Since(start).Round(100*time.Millisecond))
	return nil
}
