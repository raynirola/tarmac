// Reading deployment, run and operation logs a page at a time, so a huge log (a job can
// print gigabytes) never has to fit in the control plane's memory: the API answers at
// most a page per request, and clients page on from where it ended; the dashboard shows
// the last page and streams the rest as it comes. LOG_PAGE_BYTES sets the page size
// (default 1 MiB).
//
// Internal detail is hidden a line at a time (redactLog), so a piece of a log that
// starts in the middle of a line (a page from any offset, a chunk written as it came) is
// judged with the start of its line: otherwise asking from just past where a marker
// starts would show the rest of that line as it is.

package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
)

// logPageBytes is the most of a log one request reads.
var logPageBytes = envPositive("LOG_PAGE_BYTES", 1<<20)

// logPage is a piece of a log file, from Start to End, of a file Size long when read.
// Before is the start of the line Start falls in, when it isn't a line's start.
type logPage struct {
	Text       []byte
	Start, End int64
	Size       int64
	Before     string
}

// shown is the page's text as it's shown (show, e.g. redactLog), its first line judged
// with Before.
func (p logPage) shown(show func(string) string) string {
	return show(redactFirstLine(p.Before, string(p.Text)))
}

// lineContext is the most of a line's start kept to judge a piece that starts in it.
const lineContext = 64 << 10

// redactFirstLine replaces the first line of text, a piece of a log that starts after
// before in its line, with the plain platform message if that whole line (before
// included) carries internal detail. The rest of text is left to redactLog.
func redactFirstLine(before, text string) string {
	if before == "" {
		return text
	}
	first, rest, more := strings.Cut(text, "\n")
	if !looksInternal(before + first) {
		return text
	}
	if !more {
		return platformFaultText("")
	}
	return platformFaultText("") + "\n" + rest
}

// lineAfter is the start of the line left open once text has followed before in it:
// what comes before the next piece in its line, at most lineContext bytes of it.
func lineAfter(before, text string) string {
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		before = text[i+1:]
	} else {
		before += text
	}
	if len(before) > lineContext {
		before = before[len(before)-lineContext:]
	}
	return before
}

// lineBefore is the start of the line offset falls in, in f, up to offset: "" when
// offset starts a line, and at most lineContext bytes.
func lineBefore(f io.ReaderAt, offset int64) (string, error) {
	n := min(offset, lineContext)
	if n <= 0 {
		return "", nil
	}
	buf := make([]byte, n)
	k, err := f.ReadAt(buf, offset-n)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	buf = buf[:k]
	return string(buf[bytes.LastIndexByte(buf, '\n')+1:]), nil
}

// lineBeforeIn is lineBefore for the file at path; "" if it doesn't exist.
func lineBeforeIn(path string, offset int64) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	return lineBefore(f, offset)
}

// more reports whether the file goes on past the page.
func (p logPage) more() bool { return p.End < p.Size }

// earlierNote starts a page shown from the middle of a log.
const earlierNote = "[earlier output isn't shown here]\n"

// readLogPage reads at most limit bytes of the file at path from offset or, with a
// negative offset, its last limit bytes. A page that stops short of the end ends at a
// line break, and a tail starts after one, so lines aren't cut (unless one line is
// longer than a page). A file that doesn't exist (yet) reads as empty.
func readLogPage(path string, offset int64, limit int) (logPage, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return logPage{Start: max(offset, 0), End: max(offset, 0), Size: max(offset, 0)}, nil
	}
	if err != nil {
		return logPage{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return logPage{}, err
	}
	size := info.Size()
	tail := offset < 0
	start := min(offset, size)
	if tail {
		start = max(size-int64(limit), 0)
	}
	buf := make([]byte, limit)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return logPage{}, err
	}
	text := buf[:n]
	if tail && start > 0 {
		if i := bytes.IndexByte(text, '\n'); i >= 0 && i < len(text)-1 {
			text, start = text[i+1:], start+int64(i+1)
		}
	}
	size = max(size, start+int64(len(text)))
	if start+int64(len(text)) < size {
		if i := bytes.LastIndexByte(text, '\n'); i >= 0 {
			text = text[:i+1]
		}
	}
	before, err := lineBefore(f, start)
	if err != nil {
		return logPage{}, err
	}
	return logPage{Text: text, Start: start, End: start + int64(len(text)), Size: size, Before: before}, nil
}

// requestedLogPage reads the page of the log at path a request asks for: from ?offset=
// (default 0), or the last ?tail= bytes, at most logPageBytes either way.
func requestedLogPage(r *http.Request, path string) (logPage, error) {
	if tail, err := strconv.Atoi(r.URL.Query().Get("tail")); err == nil && tail > 0 {
		return readLogPage(path, -1, min(tail, logPageBytes))
	}
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	return readLogPage(path, max(offset, 0), logPageBytes)
}

// writeLogPage answers with a page of a log as plain text, shown as it's shown
// everywhere else (show, e.g. redactLog), however far into a line it starts. X-Next-Offset is where the next page starts in
// the file, and X-More-Log says there's more after it already.
func writeLogPage(w http.ResponseWriter, p logPage, show func(string) string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Next-Offset", strconv.FormatInt(p.End, 10))
	if p.more() {
		w.Header().Set("X-More-Log", "true")
	}
	io.WriteString(w, p.shown(show))
}

// shownTail is the last page of a log as the dashboard shows it (show, e.g. redactLog),
// noting when earlier output was left out, and where streaming it carries on from.
func shownTail(path string, show func(string) string) (text string, end int64, err error) {
	p, err := readLogPage(path, -1, logPageBytes)
	if err != nil {
		return "", 0, err
	}
	text = p.shown(show)
	if p.Start > 0 {
		text = earlierNote + text
	}
	return text, p.End, nil
}

// maxRuntimeTail is the most lines of a container's output one request asks for.
const maxRuntimeTail = 2000

// runtimeTail is the number of lines a request for container output asks for: ?tail=,
// default 200, at most maxRuntimeTail.
func runtimeTail(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("tail"))
	if err != nil || n < 1 {
		return 200
	}
	return min(n, maxRuntimeTail)
}

// cappedWriter passes on at most left bytes, then fails, ending the copy into it; cut
// says it did.
type cappedWriter struct {
	w    io.Writer
	left int
	cut  bool
}

// cutNote ends output that was cut off at its size cap.
const cutNote = "\n[output cut off here: ask for fewer lines to see the newest]\n"

// errLogCapped ends a response that reached its size cap.
var errLogCapped = errors.New("the response reached its size cap")

// Write passes on what fits under the cap.
func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.left <= 0 {
		c.cut = true
		return 0, errLogCapped
	}
	n, err := c.w.Write(p[:min(len(p), c.left)])
	c.left -= n
	if err == nil && n < len(p) {
		c.cut, err = true, errLogCapped
	}
	return n, err
}

// followsPerUser is how many container output streams one user keeps open at once.
const followsPerUser = 8

// errTooManyFollows refuses another output stream to a user with followsPerUser open.
var errTooManyFollows = &apiError{http.StatusTooManyRequests, "too many log streams are open; close one and try again"}

// logFollowers counts each user's open output streams.
var logFollowers = &openCounts{limit: followsPerUser, open: map[string]int{}}

// openCounts counts what each key has open, up to limit.
type openCounts struct {
	limit int
	mu    sync.Mutex
	open  map[string]int
}

// take counts one more open for key, if it's under the limit, returning the func that
// counts it closed.
func (c *openCounts) take(key string) (release func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open[key] >= c.limit {
		return nil, false
	}
	c.open[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.open[key]--; c.open[key] <= 0 {
				delete(c.open, key)
			}
		})
	}, true
}
