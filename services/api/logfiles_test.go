// Tests for the per-workspace quota on deploy, run and operation logs (logfiles.go).
// The rest of the sweep's rules are tested in authz_test.go.

package main

import (
	"slices"
	"testing"
	"time"
)

// TestOverQuota checks each workspace keeps its newest logs up to the quota and those
// it must keep, and that logs whose workspace isn't known are left to the other rules.
func TestOverQuota(t *testing.T) {
	now := time.Now()
	log := func(id, ws string, age time.Duration, size int64, keep bool) keptLog {
		return keptLog{logEntry{path: id, id: id, modified: now.Add(-age), size: size},
			logRecord{exists: true, keep: keep, workspace: ws}}
	}
	logs := []keptLog{
		log("a-new", "a", time.Minute, 40, false),
		log("a-mid", "a", time.Hour, 40, false),
		log("a-live", "a", 2*time.Hour, 40, true), // a live deployment's: kept
		log("a-old", "a", 3*time.Hour, 10, false),
		log("b-new", "b", time.Minute, 20, false),
		log("b-old", "b", 3*time.Hour, 90, false),
		log("c", "c", time.Hour, 100, false),
		log("unknown", "", time.Hour, 500, false),
	}
	var got []string
	for _, e := range overQuota(logs, 100) {
		got = append(got, e.id)
	}
	slices.Sort(got)
	// a's newest two fit, its live one is kept anyway and puts it over: its oldest goes.
	if want := []string{"a-old", "b-old"}; !slices.Equal(got, want) {
		t.Errorf("deleted %v, want %v", got, want)
	}
	if len(overQuota(logs, 1<<40)) != 0 {
		t.Error("logs deleted under the quota")
	}
}
