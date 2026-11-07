// Tests of log_read.go: pages of a log from an offset or its end, cut at line breaks;
// the headers and redaction of a page answered over the API; the dashboard's tail; the
// cap on container output; and the cap on open output streams.

package main

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeLog writes text to a log file in a test's temporary directory.
func writeLog(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "d.log")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestReadLogPage checks pages from an offset, the end, and past it, and a missing file.
func TestReadLogPage(t *testing.T) {
	path := writeLog(t, "one\ntwo\nthree\nfour\n") // 19 bytes
	p, err := readLogPage(path, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if string(p.Text) != "one\ntwo\n" || p.End != 8 || !p.more() {
		t.Errorf("first page cut at a line break: %q end %d more %v", p.Text, p.End, p.more())
	}
	p, _ = readLogPage(path, p.End, 100)
	if string(p.Text) != "three\nfour\n" || p.End != 19 || p.more() {
		t.Errorf("the rest: %q end %d more %v", p.Text, p.End, p.more())
	}
	p, _ = readLogPage(path, -1, 9)
	if string(p.Text) != "four\n" || p.Start != 14 || p.End != 19 {
		t.Errorf("tail starts after a line break: %q start %d", p.Text, p.Start)
	}
	p, _ = readLogPage(path, 50, 10)
	if len(p.Text) != 0 || p.End != 19 || p.more() {
		t.Errorf("past the end: %q end %d", p.Text, p.End)
	}
	long := writeLog(t, strings.Repeat("x", 30))
	p, _ = readLogPage(long, 0, 10)
	if len(p.Text) != 10 || !p.more() {
		t.Errorf("a line longer than a page is cut at the page: %d", len(p.Text))
	}
	p, err = readLogPage(filepath.Join(t.TempDir(), "none.log"), 5, 10)
	if err != nil || len(p.Text) != 0 || p.End != 5 {
		t.Errorf("a missing log reads as empty: %v %+v", err, p)
	}
}

// TestWriteLogPage checks the headers, and that the page is shown redacted with the
// next offset still where it ends in the file.
func TestWriteLogPage(t *testing.T) {
	text := "==> building\nError response from daemon: no such container\nok\n"
	path := writeLog(t, text+text)
	r := httptest.NewRequest("GET", "/v1/deployments/d/logs?offset=0", nil)
	w := httptest.NewRecorder()
	p, err := requestedLogPage(r, path)
	if err != nil {
		t.Fatal(err)
	}
	writeLogPage(w, p, redactLog)
	if strings.Contains(w.Body.String(), "daemon") {
		t.Errorf("the API should redact as the dashboard does: %q", w.Body.String())
	}
	if w.Header().Get("X-Next-Offset") != "124" || w.Header().Get("X-More-Log") != "" {
		t.Errorf("headers: %v", w.Header())
	}
	r = httptest.NewRequest("GET", "/v1/deployments/d/logs?tail=10", nil)
	if p, _ := requestedLogPage(r, path); string(p.Text) != "ok\n" || p.End != 124 {
		t.Errorf("tail: %q end %d", p.Text, p.End)
	}
}

// TestShownTail checks that the dashboard notes left-out output and streams from the end.
func TestShownTail(t *testing.T) {
	old := logPageBytes
	logPageBytes = 8
	defer func() { logPageBytes = old }()
	text, end, err := shownTail(writeLog(t, "aaaa\nbbbb\ncc\n"), redactLog)
	if err != nil {
		t.Fatal(err)
	}
	if text != earlierNote+"cc\n" || end != 13 {
		t.Errorf("tail: %q end %d", text, end)
	}
	text, _, _ = shownTail(writeLog(t, "short\n"), redactLog)
	if text != "short\n" {
		t.Errorf("a whole log has no note: %q", text)
	}
}

// TestCappedWriter checks that output stops at the cap.
func TestCappedWriter(t *testing.T) {
	var out bytes.Buffer
	c := &cappedWriter{w: &out, left: 5}
	if n, err := c.Write([]byte("abc")); n != 3 || err != nil {
		t.Fatalf("under the cap: %d %v", n, err)
	}
	if n, err := c.Write([]byte("defg")); n != 2 || err != errLogCapped {
		t.Errorf("over the cap: %d %v", n, err)
	}
	if _, err := c.Write([]byte("h")); err != errLogCapped || out.String() != "abcde" {
		t.Errorf("after the cap: %v %q", err, out.String())
	}
}

// TestOpenCounts checks the cap on what one key holds open, and releasing once.
func TestOpenCounts(t *testing.T) {
	c := &openCounts{limit: 2, open: map[string]int{}}
	r1, ok1 := c.take("u")
	_, ok2 := c.take("u")
	_, ok3 := c.take("u")
	if !ok1 || !ok2 || ok3 {
		t.Fatalf("limit of 2: %v %v %v", ok1, ok2, ok3)
	}
	if _, ok := c.take("v"); !ok {
		t.Error("another key has its own count")
	}
	r1()
	r1()
	if _, ok := c.take("u"); !ok {
		t.Error("a released stream frees a place")
	}
	if _, ok := c.take("u"); ok {
		t.Error("releasing twice frees one place")
	}
}
