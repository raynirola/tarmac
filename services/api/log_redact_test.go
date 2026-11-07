// Tests of redacting pieces of logs that start mid-line (log_read.go, realtime.go), of
// telling when log search or container output was cut short (logs.go, log_read.go).

package main

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestPageFromMidLine checks that a page asked for from any offset inside an internal
// line shows none of it, while one inside an ordinary line shows the rest of it.
func TestPageFromMidLine(t *testing.T) {
	secret := "Error response from daemon: node 10.0.0.7 at /var/run/x.sock"
	text := "==> building\n" + secret + "\nstep two done\n"
	path := writeLog(t, text)
	start := int64(len("==> building\n"))
	for off := start + 1; off < start+int64(len(secret)); off++ {
		r := httptest.NewRequest("GET", fmt.Sprintf("/v1/deployments/d/logs?offset=%d", off), nil)
		p, err := requestedLogPage(r, path)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		writeLogPage(w, p, redactLog)
		body := w.Body.String()
		if strings.Contains(body, "10.0.0.7") || strings.Contains(body, ".sock") || strings.Contains(body, "daemon") {
			t.Fatalf("offset %d shows internal detail: %q", off, body)
		}
		if !strings.HasSuffix(body, "\nstep two done\n") {
			t.Fatalf("offset %d should still show the lines after: %q", off, body)
		}
	}
	r := httptest.NewRequest("GET", fmt.Sprintf("/v1/deployments/d/logs?offset=%d", 4), nil)
	p, _ := requestedLogPage(r, path)
	w := httptest.NewRecorder()
	writeLogPage(w, p, redactLog)
	if !strings.HasPrefix(w.Body.String(), "building\n") {
		t.Errorf("the rest of an ordinary line is shown as it is: %q", w.Body.String())
	}
}

// TestStreamPiecesRedacted checks that log pieces sent to a stream are judged with the
// start of their line: a client's offset inside an internal line, or an internal line
// written in two pieces, shows none of it.
func TestStreamPiecesRedacted(t *testing.T) {
	c := &streamClient{out: make(chan streamMsg, 10)}
	sendLog(c, "t", 20, "Error response fr", "om daemon: at 10.0.0.7\nok\n")
	m := <-c.out
	if strings.Contains(m.Text, "10.0.0.7") || !strings.HasSuffix(m.Text, "\nok\n") {
		t.Errorf("a piece starting inside an internal line: %q", m.Text)
	}
	if *m.Offset+int64(len(m.Text)) != 20+int64(len("om daemon: at 10.0.0.7\nok\n")) {
		t.Errorf("offset plus length should still be where the piece ends: %d %q", *m.Offset, m.Text)
	}
	before := lineAfter("", "build ok\nError response fr")
	if before != "Error response fr" {
		t.Errorf("the line left open: %q", before)
	}
	sendLog(c, "t", 0, before, "om daemon: at 10.0.0.7\n")
	if m := <-c.out; strings.Contains(m.Text, "10.0.0.7") {
		t.Errorf("the second piece of an internal line: %q", m.Text)
	}
	if got := lineAfter(strings.Repeat("x", lineContext), "yy"); len(got) != lineContext || !strings.HasSuffix(got, "yy") {
		t.Errorf("what's kept of a long line is capped: %d", len(got))
	}
	path := writeLog(t, "one\ntwo three\n")
	if got, _ := lineBeforeIn(path, 8); got != "two " {
		t.Errorf("the start of the line an offset falls in: %q", got)
	}
	if got, _ := lineBeforeIn(path, 4); got != "" {
		t.Errorf("an offset at a line's start has none: %q", got)
	}
}

// TestWholeTimes checks that a page of search results cut short ends before lines that
// share its oldest timestamp, and says where the next page starts, so none are skipped.
func TestWholeTimes(t *testing.T) {
	at := func(s int) LogEntry { return LogEntry{TS: time.Unix(int64(s), 0)} }
	page, next := wholeTimes([]LogEntry{at(9), at(8), at(7), at(7)})
	if len(page) != 2 || !next.Equal(time.Unix(8, 0)) {
		t.Errorf("cut before the oldest second: %d lines, next %v", len(page), next)
	}
	page, next = wholeTimes([]LogEntry{at(5), at(5)})
	if len(page) != 2 || !next.Equal(time.Unix(5, 0)) {
		t.Errorf("a page all of one time is kept: %d lines, next %v", len(page), next)
	}
	w := httptest.NewRecorder()
	writeLogSearch(w, page, next)
	if w.Header().Get("X-Next-Before") != "1970-01-01T00:00:05Z" {
		t.Errorf("X-Next-Before: %v", w.Header())
	}
	w = httptest.NewRecorder()
	writeLogSearch(w, page, time.Time{})
	if _, ok := w.Header()["X-Next-Before"]; ok {
		t.Error("a complete result has no next page")
	}
}

// TestCappedWriterSaysCut checks that output cut at its cap is marked as cut, and output
// that fits isn't.
func TestCappedWriterSaysCut(t *testing.T) {
	var out bytes.Buffer
	c := &cappedWriter{w: &out, left: 5}
	c.Write([]byte("abcde"))
	if c.cut {
		t.Error("output that fits isn't cut")
	}
	c.Write([]byte("f"))
	if !c.cut {
		t.Error("output over the cap is cut")
	}
}
