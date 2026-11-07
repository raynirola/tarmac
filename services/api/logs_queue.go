// The app log collector's queue, fair between workspaces and, within each, between
// services. Each service's lines wait in their own bounded queue, batches share out
// between workspaces and then their services, and the queue never holds more than its
// limit in all: once it's full, a line from a workspace below its fair share takes the
// place of the newest from the workspace with the most waiting. While the queue is more
// than half full, each service may add only so many lines a second
// (logLinesPerSecond). A noisy tenant loses its own lines, with a note saying how many,
// not another's.

package main

import (
	"cmp"
	"fmt"
	"sync"
	"time"
)

// logQueue holds lines waiting to be shipped, per service.
type logQueue struct {
	mu         sync.Mutex
	services   map[string]*serviceLogs
	workspaces map[string]int // lines waiting, per workspace that has any
	total      int            // lines waiting, in all
	rate       float64
	burst      float64 // tokens a service can bank: its largest burst of lines
	perSvc     int     // lines one service may have waiting
	max        int     // lines all services may have waiting
	full       chan struct{}
	fullAt     int // total that signals full
}

// serviceLogs is one service's waiting lines and its rate limit.
type serviceLogs struct {
	workspace string
	lines     []logLine
	tokens    float64
	refill    time.Time
	dropped   int       // lines dropped since the last one kept
	why       dropCause // why they were
	lastDrop  logLine   // the last of them
}

// dropCause is why a service's lines were dropped: a set of these.
type dropCause uint8

// Why lines are dropped: over the service's rate while the queue was busy, or because
// its own queue or the whole queue was full.
const (
	droppedOverRate dropCause = 1 << iota
	droppedBacklog
)

// newLogQueue is a queue of at most limit lines (at least 4), letting each service add
// rate lines a second (in bursts of up to five seconds' worth) while it's more than half
// full, and signalling on full once batch lines are waiting.
func newLogQueue(rate int64, batch, limit int) *logQueue {
	r := float64(rate)
	limit = max(limit, 4)
	return &logQueue{services: map[string]*serviceLogs{}, workspaces: map[string]int{}, rate: r, burst: 5 * r,
		perSvc: max(min(5*int(rate), batch, limit/2), 2), max: limit,
		full: make(chan struct{}, 1), fullAt: min(batch, limit)}
}

// push queues l, unless its service is over its rate while the queue is busy, or its
// service's queue is full, or the whole queue is full and l's workspace has its fair
// share waiting already. It reports whether l was queued. The first line kept after
// some were dropped is preceded by a note saying how many.
func (q *logQueue) push(l logLine, now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	svc := q.service(l, now)
	svc.tokens = min(q.burst, svc.tokens+now.Sub(svc.refill).Seconds()*q.rate)
	svc.refill = now
	switch {
	case svc.tokens >= 1:
		svc.tokens--
	case q.total >= q.max/2:
		svc.drop(l, droppedOverRate)
		return false
	}
	need := 1 // the line, and a note if lines were dropped before it
	if svc.dropped > 0 {
		need = 2
	}
	if len(svc.lines)+need > q.perSvc || !q.makeRoom(svc.workspace, need) {
		svc.drop(l, droppedBacklog)
		return false
	}
	q.noteDropped(svc, l.TS.Add(-time.Nanosecond))
	q.add(svc, l)
	if q.total >= q.fullAt {
		select {
		case q.full <- struct{}{}:
		default:
		}
	}
	return true
}

// service is l's service's queue, made if it has none.
func (q *logQueue) service(l logLine, now time.Time) *serviceLogs {
	svc := q.services[l.Service]
	if svc == nil {
		svc = &serviceLogs{workspace: cmp.Or(l.Workspace, l.Service), tokens: q.burst, refill: now}
		q.services[l.Service] = svc
	}
	return svc
}

// makeRoom reports whether there's room for need more lines from workspace ws, making
// it if the queue is full and ws has less than its fair share waiting: the newest lines
// of the workspace with the most waiting are dropped.
func (q *logQueue) makeRoom(ws string, need int) bool {
	for q.total+need > q.max {
		if q.workspaces[ws] >= q.max/max(len(q.workspaces), 1) {
			return false
		}
		victim := q.largest(ws)
		if victim == nil {
			return false
		}
		q.evict(victim)
	}
	return true
}

// largest is the service with the most lines waiting in the workspace with the most
// waiting, if that workspace has more than one line more waiting than ws.
func (q *logQueue) largest(ws string) *serviceLogs {
	top, most := "", q.workspaces[ws]+1
	for w, n := range q.workspaces {
		if n > most {
			top, most = w, n
		}
	}
	if top == "" {
		return nil
	}
	var victim *serviceLogs
	for _, svc := range q.services {
		if svc.workspace == top && (victim == nil || len(svc.lines) > len(victim.lines)) {
			victim = svc
		}
	}
	return victim
}

// evict drops svc's newest waiting line, counting it (or, for a note, the lines it
// counted) as dropped.
func (q *logQueue) evict(svc *serviceLogs) {
	l := svc.lines[len(svc.lines)-1]
	q.remove(svc, len(svc.lines)-1, len(svc.lines))
	svc.drop(l, droppedBacklog)
	if l.droppedCount > 0 { // a note: the lines it counted are counted again
		svc.dropped += l.droppedCount - 1
	}
}

// add queues l in svc.
func (q *logQueue) add(svc *serviceLogs, l logLine) {
	svc.lines = append(svc.lines, l)
	q.total++
	q.workspaces[svc.workspace]++
}

// remove takes svc's lines [from, to) out of the queue.
func (q *logQueue) remove(svc *serviceLogs, from, to int) {
	svc.lines = append(svc.lines[:from], svc.lines[to:]...)
	if len(svc.lines) == 0 {
		svc.lines = nil // let the shipped lines go
	}
	q.total -= to - from
	if q.workspaces[svc.workspace] -= to - from; q.workspaces[svc.workspace] <= 0 {
		delete(q.workspaces, svc.workspace)
	}
}

// drop counts l as dropped for why, remembering it for the note that will say so.
func (svc *serviceLogs) drop(l logLine, why dropCause) {
	svc.dropped++
	svc.why |= why
	svc.lastDrop = l
}

// noteDropped queues, at ts, a line saying how many of the service's lines were
// dropped since the last one kept, and why, if any were.
func (q *logQueue) noteDropped(svc *serviceLogs, ts time.Time) {
	if svc.dropped == 0 {
		return
	}
	note := svc.lastDrop
	note.TS = ts
	note.Line = fmt.Sprintf("[%d lines not kept: %s]", svc.dropped, q.dropReason(svc.why))
	note.droppedCount = svc.dropped
	q.add(svc, note)
	svc.dropped, svc.why = 0, 0
}

// dropReason is how a note words why lines were dropped.
func (q *logQueue) dropReason(why dropCause) string {
	rate := fmt.Sprintf("the output went over %g lines a second", q.rate)
	switch why {
	case droppedOverRate:
		return rate
	case droppedBacklog:
		return "logs arrived faster than they could be stored"
	}
	return "logs arrived faster than they could be stored, and " + rate
}

// take removes up to n waiting lines, sharing them out evenly between the workspaces
// that have any and, within each, between its services. A service that has gone quiet
// (its allowance is full again) gets the note for lines it dropped, if any, and is then
// forgotten.
func (q *logQueue) take(n int, now time.Time) []logLine {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.forgetQuiet(now)
	var out []logLine
	for len(out) < n && q.total > 0 {
		groups := map[string][]*serviceLogs{}
		for _, svc := range q.services {
			if len(svc.lines) > 0 {
				groups[svc.workspace] = append(groups[svc.workspace], svc)
			}
		}
		perWorkspace := max((n-len(out))/len(groups), 1)
		for _, svcs := range groups {
			share := max(perWorkspace/len(svcs), 1)
			for _, svc := range svcs {
				k := min(share, len(svc.lines), n-len(out))
				out = append(out, svc.lines[:k]...)
				q.remove(svc, 0, k)
			}
		}
	}
	return out
}

// forgetQuiet notes the dropped lines of services that have gone quiet, while there's
// room, and forgets those with nothing waiting.
func (q *logQueue) forgetQuiet(now time.Time) {
	for id, svc := range q.services {
		if svc.tokens+now.Sub(svc.refill).Seconds()*q.rate < q.burst {
			continue
		}
		if svc.dropped > 0 && q.total < q.max {
			q.noteDropped(svc, svc.lastDrop.TS)
		}
		if len(svc.lines) == 0 && svc.dropped == 0 {
			delete(q.services, id)
		}
	}
}
