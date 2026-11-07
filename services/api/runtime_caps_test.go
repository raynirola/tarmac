// Tests for the caps that keep one tenant from starving others (runtime_caps.go): sizes
// and knobs, container caps, source extraction limits, capped live logs, the fair log
// queue and shell limits.

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestParseBytes reads sizes with and without units, and refuses the rest.
func TestParseBytes(t *testing.T) {
	for in, want := range map[string]int64{"512": 512, "10m": 10 << 20, "50MB": 50 << 20, " 4gb ": 4 << 30, "1k": 1024, "2T": 2 << 40} {
		if got, ok := parseBytes(in); !ok || got != want {
			t.Errorf("parseBytes(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "0", "-1", "mb", "1.5g", "10x", "99999999999999t"} {
		if got, ok := parseBytes(in); ok {
			t.Errorf("parseBytes(%q) = %d, want refused", in, got)
		}
	}
}

// TestCapKnobs checks the defaults, and that an operator's values are used when valid.
func TestCapKnobs(t *testing.T) {
	if containerPidsLimit() != 4096 || logFileMax() != 50<<20 || preDeployTimeout() != 30*time.Minute || runTimeout() != time.Hour {
		t.Errorf("defaults: pids %d, log %d, pre-deploy %s, run %s", containerPidsLimit(), logFileMax(), preDeployTimeout(), runTimeout())
	}
	t.Setenv("CONTAINER_PIDS_LIMIT", "0")
	t.Setenv("LOG_FILE_MAX", "1mb")
	t.Setenv("PRE_DEPLOY_TIMEOUT", "5m")
	t.Setenv("JOB_RUN_TIMEOUT", "nonsense")
	t.Setenv("SHELLS_PER_USER", "-3")
	if containerPidsLimit() != 0 || logFileMax() != 1<<20 || preDeployTimeout() != 5*time.Minute || runTimeout() != time.Hour || shellsPerUser() != 5 {
		t.Errorf("set: pids %d, log %d, pre-deploy %s, run %s, shells %d", containerPidsLimit(), logFileMax(), preDeployTimeout(), runTimeout(), shellsPerUser())
	}
}

// TestContainerCaps checks every container gets a PIDs limit and log rotation, and that
// a PIDs limit of 0 leaves it out.
func TestContainerCaps(t *testing.T) {
	c, _ := InstanceSpec{Image: "img", NoRestart: true}.create()
	if h := c.HostConfig; h.PidsLimit != 4096 || h.LogConfig == nil || h.LogConfig.Type != "json-file" || h.LogConfig.Config["max-file"] != "3" {
		t.Errorf("bare spec's caps: %+v", h)
	}
	t.Setenv("CONTAINER_PIDS_LIMIT", "0")
	t.Setenv("CONTAINER_LOG_MAX_SIZE", "5m")
	c, _ = InstanceSpec{Image: "img"}.create()
	if c.HostConfig.PidsLimit != 0 || c.HostConfig.LogConfig.Config["max-size"] != "5242880" {
		t.Errorf("caps with no PIDs limit: %+v", c.HostConfig)
	}
	args := strings.Join(InstanceSpec{Image: "img"}.args(), " ")
	if strings.Contains(args, "--pids-limit") || !strings.Contains(args, "--log-opt max-size=5242880") {
		t.Errorf("args with no PIDs limit: %s", args)
	}
}

// tarGz is a gzipped tarball of the given files (name → size, filled with zeros).
func tarGz(t *testing.T, files map[string]int) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		size := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(size), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write(make([]byte, size))
	}
	tw.Close()
	gz.Close()
	return &b
}

// TestExtractLimits checks extraction stops past the total size, a file's size and the
// entry count, and that an archive within them unpacks whole.
func TestExtractLimits(t *testing.T) {
	lim := extractLimits{total: 1000, file: 600, entries: 3}
	ok := tarGz(t, map[string]int{"a": 500, "dir/b": 400})
	dst := t.TempDir()
	if err := extractTarGzLimited(ok, dst, lim); err != nil {
		t.Fatalf("within limits: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(dst, "dir", "b")); err != nil || fi.Size() != 400 {
		t.Errorf("dir/b: %v, %v", fi, err)
	}
	for name, files := range map[string]map[string]int{
		"total":   {"a": 500, "b": 400, "c": 200},
		"file":    {"big": 700},
		"entries": {"a": 1, "b": 1, "c": 1, "d": 1},
	} {
		if err := extractTarGzLimited(tarGz(t, files), t.TempDir(), lim); err == nil {
			t.Errorf("%s: past the limit, extraction succeeded", name)
		}
	}
	if !strings.Contains(sourceLimitsError(t), "more than") {
		t.Errorf("the default limits don't apply to extractTarGz")
	}
}

// sourceLimitsError is extractTarGz's error for an archive just over SOURCE_MAX_FILES.
func sourceLimitsError(t *testing.T) string {
	t.Setenv("SOURCE_MAX_FILES", "1")
	err := extractTarGz(tarGz(t, map[string]int{"a": 1, "b": 1}), t.TempDir())
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestLiveLogCap checks a live log keeps output up to its cap, notes the truncation once,
// drops the rest while reporting it written, and still takes a step line.
func TestLiveLogCap(t *testing.T) {
	f, err := os.OpenFile(filepath.Join(t.TempDir(), "d.log"), os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	l := &liveLog{f: f, max: 10}
	for _, chunk := range []string{"12345", "6789abcdef", "more"} {
		if n, err := l.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	deployLog{l}.step("deploy failed: %s", "boom")
	b, _ := os.ReadFile(f.Name())
	got := string(b)
	if !strings.HasPrefix(got, "123456789a\n[output truncated") || strings.Count(got, "truncated") != 1 || strings.Contains(got, "more") {
		t.Errorf("log:\n%s", got)
	}
	if !strings.HasSuffix(got, "==> deploy failed: boom\n") {
		t.Errorf("the step line wasn't kept:\n%s", got)
	}
	l.writeStep(make([]byte, stepRoom))
	if b2, _ := os.ReadFile(f.Name()); len(b2) != len(b) {
		t.Errorf("a step line past the room was kept: %d bytes, was %d", len(b2), len(b))
	}
}

// TestLogQueueFair checks a noisy service loses only its own lines, with a note saying
// how many, and that batches share between services.
func TestLogQueueFair(t *testing.T) {
	q := newLogQueue(10, 100, 1000) // 10 lines a second, bursts of 50; 50 waiting per service
	now := time.Unix(1000, 0)
	line := func(svc string, i int) logLine {
		return logLine{Service: svc, Container: svc + "-c", TS: now.Add(time.Duration(i)), Line: "x"}
	}
	kept := 0
	for i := range 1000 {
		if q.push(line("noisy", i), now) {
			kept++
		}
	}
	for i := range 20 {
		if !q.push(line("quiet", i), now) {
			t.Fatalf("quiet line %d was dropped", i)
		}
	}
	if kept != 50 {
		t.Errorf("noisy kept %d lines, want the 50 it may have waiting", kept)
	}
	batch := q.take(40, now)
	count := map[string]int{}
	for _, l := range batch {
		count[l.Service]++
	}
	if count["quiet"] != 20 || count["noisy"] != 20 {
		t.Errorf("first batch: %v, want 20 each", count)
	}
	// A second later the noisy service has 10 more lines' allowance: the first kept one
	// comes after a note about the 950 dropped.
	later := now.Add(time.Second)
	q.push(line("noisy", 2000), later)
	rest := q.take(1000, later)
	var note string
	for _, l := range rest {
		if strings.Contains(l.Line, "not kept") {
			note = l.Line
		}
	}
	if !strings.Contains(note, "950 lines not kept") {
		t.Errorf("note = %q", note)
	}
	if len(q.take(10, later)) != 0 || q.total != 0 {
		t.Errorf("queue not empty: %d waiting", q.total)
	}
	// Once quiet again, a service is forgotten.
	q.take(1, later.Add(time.Minute))
	if len(q.services) != 0 {
		t.Errorf("services still tracked: %d", len(q.services))
	}
}

// TestLogQueueNoteWhenQuiet checks a service that drops lines and then goes quiet still
// gets its note.
func TestLogQueueNoteWhenQuiet(t *testing.T) {
	q := newLogQueue(1, 10, 1000) // bursts of 5; 5 waiting per service
	now := time.Unix(1000, 0)
	for i := range 8 {
		q.push(logLine{Service: "s", TS: now.Add(time.Duration(i)), Line: "x"}, now)
	}
	if got := len(q.take(100, now)); got != 5 {
		t.Fatalf("took %d lines, want 5", got)
	}
	out := q.take(100, now.Add(time.Minute))
	if len(out) != 1 || !strings.Contains(out[0].Line, "3 lines not kept") {
		t.Errorf("after going quiet: %+v", out)
	}
}

// TestShellLimits checks shells are capped per user and per workspace, and that release
// frees a place once.
func TestShellLimits(t *testing.T) {
	l := newShellLimits("shells", func() int64 { return 2 }, func() int64 { return 3 }, func() int64 { return 100 })
	r1, err1 := l.take("u1", "w")
	_, err2 := l.take("u1", "w")
	_, err3 := l.take("u1", "w")
	var ae *apiError
	if err1 != nil || err2 != nil || !errors.As(err3, &ae) || ae.status != http.StatusTooManyRequests {
		t.Fatalf("per user: %v, %v, %v", err1, err2, err3)
	}
	if _, err := l.take("u2", "w"); err != nil {
		t.Fatalf("another user: %v", err)
	}
	if _, err := l.take("u3", "w"); err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("per workspace: %v", err)
	}
	r1()
	r1()
	if l.users["u1"] != 1 || l.workspaces["w"] != 2 {
		t.Errorf("after release: user %d, workspace %d", l.users["u1"], l.workspaces["w"])
	}
	if _, err := l.take("u3", "w"); err != nil {
		t.Errorf("after release: %v", err)
	}
}

// TestShellLimitsPerHost checks the host's cap holds across users and workspaces, and
// that tunnels are counted apart from shells.
func TestShellLimitsPerHost(t *testing.T) {
	l := newShellLimits("database connections", func() int64 { return 5 }, func() int64 { return 5 }, func() int64 { return 2 })
	r1, _ := l.take("u1", "w1")
	if _, err := l.take("u2", "w2"); err != nil {
		t.Fatal(err)
	}
	_, err := l.take("u3", "w3")
	var ae *apiError
	if !errors.As(err, &ae) || ae.status != http.StatusServiceUnavailable || !strings.Contains(err.Error(), "database connections") {
		t.Fatalf("over the host's cap: %v", err)
	}
	r1()
	if _, err := l.take("u3", "w3"); err != nil || l.total != 2 {
		t.Errorf("after release: %v, %d open", err, l.total)
	}
	if shells == tunnels || shellsMax() != 256 || tunnelsPerUser() != 50 {
		t.Errorf("defaults: shells max %d, tunnels per user %d", shellsMax(), tunnelsPerUser())
	}
}

// TestCapBuilder checks a builder is capped once per container, again when it's new,
// tried again after a failure, and never with no PIDs limit.
func TestCapBuilder(t *testing.T) {
	var calls []string
	fail := false
	defer func(f func(context.Context, string, int64) error) { setPidsLimit = f }(setPidsLimit)
	setPidsLimit = func(_ context.Context, container string, n int64) error {
		calls = append(calls, fmt.Sprintf("%s=%d", container, n))
		if fail {
			return errors.New("no such container")
		}
		return nil
	}
	ctx := context.Background()
	capBuilder(ctx, "tcb1", false)
	capBuilder(ctx, "tcb1", false)
	capBuilder(ctx, "tcb1", true)
	if want := []string{"buildx_buildkit_tcb10=4096", "buildx_buildkit_tcb10=4096"}; !slices.Equal(calls, want) {
		t.Errorf("calls = %v, want %v", calls, want)
	}
	calls, fail = nil, true
	capBuilder(ctx, "tcb2", false)
	fail = false
	capBuilder(ctx, "tcb2", false)
	if len(calls) != 2 {
		t.Errorf("after a failure: calls = %v", calls)
	}
	calls = nil
	t.Setenv("CONTAINER_PIDS_LIMIT", "0")
	capBuilder(ctx, "tcb3", true)
	if len(calls) != 0 {
		t.Errorf("with no PIDs limit: calls = %v", calls)
	}
}

// TestKernelLimits checks the policy script raises the node's PID limits, saves them for
// boot, never fails over them, and is valid sh; and that NODE_PID_MAX=0 leaves them be.
func TestKernelLimits(t *testing.T) {
	s := egressPolicy{}.script()
	for _, want := range []string{"for k in pid_max threads-max", "-lt 4194304 ]", "/etc/sysctl.d/90-tarmac.conf", ") || true"} {
		if !strings.Contains(s, want) {
			t.Errorf("the script lacks %q", want)
		}
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		if out, err := exec.Command(sh, "-n", "-c", kernelLimits(1024)).CombinedOutput(); err != nil {
			t.Errorf("not valid sh: %v: %s", err, out)
		}
	}
	t.Setenv("NODE_PID_MAX", "0")
	if strings.Contains(egressPolicy{}.script(), "pid_max") {
		t.Error("NODE_PID_MAX=0 still sets pid_max")
	}
}

// TestShellSession checks idleness is measured from the last activity, and how the
// platform's reasons for ending a shell read.
func TestShellSession(t *testing.T) {
	ss := &shellSession{idle: time.Hour, limit: 12 * time.Hour}
	ss.touch()
	if ss.idleAt(time.Now().Add(59*time.Minute)) || !ss.idleAt(time.Now().Add(61*time.Minute)) {
		t.Error("idleAt doesn't measure from the last activity")
	}
	for d, want := range map[time.Duration]string{time.Hour: "1h", 30 * time.Minute: "30m", 90 * time.Minute: "1h30m", 45 * time.Second: "45s"} {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%s) = %q, want %q", d, got, want)
		}
	}
	live := newShellSession()
	if live.endNote() != "" {
		t.Errorf("a live session has an end note: %q", live.endNote())
	}
	live.cancel(errShellIdle)
	if note := live.endNote(); note != "closed after 1h without activity" {
		t.Errorf("idle note = %q", note)
	}
	live.end()
}
