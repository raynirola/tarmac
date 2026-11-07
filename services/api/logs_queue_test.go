// Tests for the app log queue's fairness between workspaces, its hard limit and when
// its rate limit applies (logs_queue.go). The basics are in runtime_caps_test.go.

package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// queueLine is a line of service svc in workspace ws at now plus i nanoseconds.
func queueLine(ws, svc string, now time.Time, i int) logLine {
	return logLine{Workspace: ws, Service: svc, Container: svc + "-c", TS: now.Add(time.Duration(i)), Line: "x"}
}

// TestLogQueueRateOnlyUnderPressure checks a service may go over its rate while the
// queue has room, losing nothing, but not once it's more than half full; and that the
// note then says the rate was why.
func TestLogQueueRateOnlyUnderPressure(t *testing.T) {
	q := newLogQueue(10, 1000, 1000) // bursts of 50, 50 waiting per service
	now := time.Unix(1000, 0)
	for i := range 200 { // four bursts' worth, shipped as it goes
		if !q.push(queueLine("w", "busy", now, i), now) {
			t.Fatalf("line %d dropped from a queue with room", i)
		}
		if len(q.services["busy"].lines) == 50 {
			q.take(1000, now)
		}
	}
	for _, l := range q.take(1000, now) {
		if strings.Contains(l.Line, "not kept") {
			t.Fatalf("a note in a queue that lost nothing: %q", l.Line)
		}
	}
	for s := range 10 { // half the queue, from others
		for i := range 50 {
			q.push(queueLine(fmt.Sprint("other", s), fmt.Sprint("o", s), now, i), now)
		}
	}
	if q.push(queueLine("w", "busy", now, 500), now) {
		t.Fatal("a service over its rate added to a busy queue")
	}
	q.take(1000, now)
	later := now.Add(time.Second)
	q.push(queueLine("w", "busy", later, 0), later)
	out := q.take(1000, later)
	if len(out) != 2 || !strings.Contains(out[0].Line, "1 lines not kept: the output went over 10 lines a second]") {
		t.Errorf("after the drop: %+v", out)
	}
}

// TestLogQueueWorkspaceFair checks the queue never holds more than its limit, that a
// workspace below its share takes room from the one with the most waiting, that one at
// or over its share doesn't, and that batches share between workspaces.
func TestLogQueueWorkspaceFair(t *testing.T) {
	q := newLogQueue(1000, 100, 100) // 50 waiting per service, 100 in all
	now := time.Unix(1000, 0)
	for i := range 200 {
		q.push(queueLine("noisy", fmt.Sprint("n", i%2), now, i), now)
		if q.total > q.max {
			t.Fatalf("%d lines waiting, over the limit of %d", q.total, q.max)
		}
	}
	if q.workspaces["noisy"] != 100 {
		t.Fatalf("noisy has %d waiting, want 100", q.workspaces["noisy"])
	}
	for i := range 10 {
		if !q.push(queueLine("quiet", "q", now, i), now) {
			t.Fatalf("quiet line %d dropped", i)
		}
	}
	if q.total > q.max || q.workspaces["quiet"] != 10 || q.workspaces["noisy"] != q.total-10 {
		t.Fatalf("after quiet pushed: total %d, %v", q.total, q.workspaces)
	}
	if q.push(queueLine("noisy", "n0", now, 1000), now) {
		t.Error("the workspace with the most waiting took room")
	}
	batch := q.take(20, now)
	count := map[string]int{}
	for _, l := range batch {
		count[l.Workspace]++
	}
	if count["quiet"] != 10 || count["noisy"] != 10 {
		t.Errorf("batch: %v, want 10 each", count)
	}
	// What noisy lost is noted, with the right cause, once it's quiet.
	notes := 0
	for _, l := range q.take(1000, now.Add(time.Minute)) {
		if strings.Contains(l.Line, "not kept: logs arrived faster than they could be stored]") {
			notes++
		}
	}
	if notes != 2 {
		t.Errorf("%d notes for noisy's two services, want 2", notes)
	}
}

// TestLogQueueEvictedNote checks the count of a note that's dropped to make room is
// carried into the next note.
func TestLogQueueEvictedNote(t *testing.T) {
	q := newLogQueue(1000, 10, 10)
	now := time.Unix(1000, 0)
	svc := q.service(queueLine("w", "s", now, 0), now)
	svc.dropped = 7
	q.noteDropped(svc, now)
	q.evict(svc)
	if svc.dropped != 7 {
		t.Errorf("dropped after the note went = %d, want 7", svc.dropped)
	}
}
