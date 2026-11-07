package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestOpLogSteps(t *testing.T) {
	var buf bytes.Buffer
	ctx := context.WithValue(context.Background(), opLogKey{}, &opLog{w: deployLog{&buf}})
	opStep(ctx, "starting %s", "redis")
	opStep(ctx, "starting %s", "redis") // a repeat isn't written again
	opNote(ctx, "try 1 failed")
	opStep(ctx, "starting %s", "redis") // after other output it is
	if want := "==> starting redis\ntry 1 failed\n==> starting redis\n"; buf.String() != want {
		t.Errorf("log = %q, want %q", buf.String(), want)
	}
	opStep(context.Background(), "nowhere") // outside an operation: no log, no panic

	internal := opFault(errors.New("dial unix /srv/tarmac/var/nodes/node-1.sock: connect: refused"))
	if strings.Contains(internal, "node-1") || errorRef(internal) == "" {
		t.Errorf("an internal failure should be short with a reference: %q", internal)
	}
	if got := opFault(errors.New("exited during startup: bad config")); got != "exited during startup: bad config" {
		t.Errorf("the app's own failure should stay as is: %q", got)
	}
}
