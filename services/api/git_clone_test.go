// Tests of cloning Git repositories for dashboard deploys: the URL and ref checks, the
// proxy that keeps git to the public internet and caps the download, packing git's
// archive, and the limits on clones.

package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestCloneRepoNeedsHTTPS checks that cloning refuses anything but https URLs, and refs
// that look like git options.
func TestCloneRepoNeedsHTTPS(t *testing.T) {
	lim := gitCloneLimits{MaxBytes: 1 << 20, Timeout: time.Minute}
	for _, u := range []string{"file:///etc", "/etc", "ssh://git@github.com/a/b", "git@github.com:a/b", "http://github.com/a/b", "https:///a/b"} {
		if _, _, err := cloneRepo(t.Context(), u, "", t.TempDir(), lim); err == nil {
			t.Errorf("%s was accepted", u)
		}
	}
	if _, _, err := cloneRepo(t.Context(), "https://github.com/a/b", "--upload-pack=x", t.TempDir(), lim); err == nil {
		t.Error("a ref that looks like a flag was accepted")
	}
}

// TestCloneRepoRefusesPrivateHosts runs git against loopback and private hosts: the
// proxy refuses them, and the error names the host without git's own output.
func TestCloneRepoRefusesPrivateHosts(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't installed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { // a listener git must never reach
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Errorf("git reached %s", ln.Addr())
			c.Close()
		}
	}()
	lim := gitCloneLimits{MaxBytes: 1 << 20, Timeout: time.Minute}
	for _, u := range []string{"https://" + ln.Addr().String() + "/a/b.git", "https://localhost:1/a/b", "https://169.254.169.254/x", "https://[::1]:1/x"} {
		_, _, err := cloneRepo(t.Context(), u, "", t.TempDir(), lim)
		if err == nil || !strings.Contains(err.Error(), "public internet") {
			t.Errorf("cloning %s: got %v, want a refusal", u, err)
		}
		if err != nil && strings.Contains(err.Error(), "fatal:") {
			t.Errorf("cloning %s: the error shows git's output: %v", u, err)
		}
	}
}

// connect sends a CONNECT for target through proxy p with the given Proxy-Authorization
// and returns the response's status.
func connect(t *testing.T, p *gitProxy, method, target, auth string) int {
	t.Helper()
	c, err := net.Dial("tcp", p.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	req := method + " " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if auth != "" {
		req += "Proxy-Authorization: " + auth + "\r\n"
	}
	io.WriteString(c, req+"\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode
}

// TestGitProxy checks that the proxy wants its credentials and a CONNECT, and refuses
// to tunnel to a private address.
func TestGitProxy(t *testing.T) {
	p, err := startGitProxy(t.Context(), 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(p.user+":"+p.password))
	wrong := "Basic " + base64.StdEncoding.EncodeToString([]byte(p.user+":nope"))
	if got := connect(t, p, "CONNECT", "example.com:443", ""); got != http.StatusProxyAuthRequired {
		t.Errorf("without credentials: %d", got)
	}
	if got := connect(t, p, "CONNECT", "example.com:443", wrong); got != http.StatusProxyAuthRequired {
		t.Errorf("with the wrong password: %d", got)
	}
	if got := connect(t, p, "GET", "http://example.com/", auth); got != http.StatusMethodNotAllowed {
		t.Errorf("a plain request: %d", got)
	}
	for _, target := range []string{"127.0.0.1:443", "10.0.0.1:443", "100.100.100.200:80", "[64:ff9b::a00:1]:443"} {
		if got := connect(t, p, "CONNECT", target, auth); got != http.StatusBadGateway {
			t.Errorf("CONNECT %s: %d, want refused", target, got)
		}
	}
	if !p.unreachable.Load() {
		t.Error("the refusals weren't noted")
	}
	if !strings.Contains(p.URL(), p.password+"@127.0.0.1:") {
		t.Errorf("URL %s", p.URL())
	}
}

// TestCappedReaderStopsAtTheLimit checks that a tunnel's downstream fails once the
// proxy has received more than its limit, across tunnels.
func TestCappedReaderStopsAtTheLimit(t *testing.T) {
	p := &gitProxy{max: 10}
	first := &cappedReader{r: strings.NewReader("123456"), p: p}
	if b, err := io.ReadAll(first); err != nil || string(b) != "123456" {
		t.Fatalf("under the limit: %q %v", b, err)
	}
	second := &cappedReader{r: strings.NewReader("789012"), p: p}
	if _, err := io.ReadAll(second); !errors.Is(err, errGitTooBig) || !p.over.Load() {
		t.Fatalf("over the limit: %v, over=%v", err, p.over.Load())
	}
}

// tarOf is a tar stream of entries; a Linkname makes a symlink and a trailing slash a
// directory.
func tarOf(t *testing.T, entries ...tar.Header) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range entries {
		body := strings.Repeat("x", int(h.Size))
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, body)
	}
	tw.Close()
	return &buf
}

// TestPackGitArchive checks that only regular files inside the tree are packed, and that
// archives over the limit or with no files are refused.
func TestPackGitArchive(t *testing.T) {
	in := tarOf(t,
		tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": "abc"}},
		tar.Header{Typeflag: tar.TypeDir, Name: "app/", Mode: 0o755},
		tar.Header{Typeflag: tar.TypeReg, Name: "app/main.go", Size: 5, Mode: 0o4755},
		tar.Header{Typeflag: tar.TypeSymlink, Name: "app/secrets", Linkname: "/etc/passwd"},
		tar.Header{Typeflag: tar.TypeReg, Name: "../escape", Size: 1, Mode: 0o644},
		tar.Header{Typeflag: tar.TypeReg, Name: "README", Size: 3, Mode: 0o644},
	)
	var out bytes.Buffer
	if err := packGitArchive(in, &out, 100); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var got []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Mode&^0o755 != 0 {
			t.Errorf("%s has mode %o", h.Name, h.Mode)
		}
		got = append(got, h.Name)
	}
	if strings.Join(got, ",") != "app/main.go,README" {
		t.Errorf("packed %v", got)
	}

	big := tarOf(t, tar.Header{Typeflag: tar.TypeReg, Name: "a", Size: 60, Mode: 0o644}, tar.Header{Typeflag: tar.TypeReg, Name: "b", Size: 60, Mode: 0o644})
	if err := packGitArchive(big, io.Discard, 100); !errors.Is(err, errGitTooBig) {
		t.Errorf("over the limit: %v", err)
	}
	if err := packGitArchive(tarOf(t, tar.Header{Typeflag: tar.TypeDir, Name: "empty/"}), io.Discard, 100); err == nil {
		t.Error("an archive with no files was packed")
	}
}

// TestLoadGitCloneLimits checks the defaults and the settings.
func TestLoadGitCloneLimits(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	lim, err := loadGitCloneLimits(env(nil))
	if err != nil || lim.MaxBytes != maxUpload || lim.Timeout != 5*time.Minute {
		t.Errorf("defaults: %+v %v", lim, err)
	}
	lim, err = loadGitCloneLimits(env(map[string]string{"GIT_CLONE_MAX_MB": "64", "GIT_CLONE_TIMEOUT": "90s"}))
	if err != nil || lim.MaxBytes != 64<<20 || lim.Timeout != 90*time.Second {
		t.Errorf("set: %+v %v", lim, err)
	}
	for _, bad := range []map[string]string{{"GIT_CLONE_MAX_MB": "0"}, {"GIT_CLONE_MAX_MB": "lots"}, {"GIT_CLONE_TIMEOUT": "-1m"}} {
		if _, err := loadGitCloneLimits(env(bad)); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
}

// TestCloneSlots checks one clone per workspace and per user, and a cap on all of them.
func TestCloneSlots(t *testing.T) {
	s := &cloneSlots{max: 2, busy: map[string]bool{}}
	release, err := s.take("ws_a", "u_1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.take("ws_a", "u_2"); err == nil {
		t.Error("a second clone in one workspace was allowed")
	}
	if _, err := s.take("ws_b", "u_1"); err == nil {
		t.Error("a second clone by one user, in another workspace, was allowed")
	}
	if _, err := s.take("ws_b", "u_2"); err != nil {
		t.Error(err)
	}
	if _, err := s.take("ws_c", "u_3"); err == nil {
		t.Error("a clone over the cap was allowed")
	}
	release()
	release() // a second release frees nothing more
	if _, err := s.take("ws_c", "u_1"); err != nil {
		t.Errorf("after a release: %v", err)
	}
	if _, err := s.take("ws_d", "u_4"); err == nil {
		t.Error("a double release freed a second slot")
	}
}

// TestCloneRepoStallTimesOut clones from a server that takes the connection and never
// answers: the clone ends at its deadline, with git's helpers stopped and the tunnel
// cut, so the slot it held is freed.
func TestCloneRepoStallTimesOut(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't installed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conns := make(chan net.Conn, 4)
	go func() { // takes connections and never answers
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns <- c
		}
	}()
	slots := &cloneSlots{max: 1, busy: map[string]bool{}}
	release, err := slots.take("ws_a", "u_1")
	if err != nil {
		t.Fatal(err)
	}
	lim := gitCloneLimits{MaxBytes: 1 << 20, Timeout: 2 * time.Second, dialer: &net.Dialer{Timeout: time.Second}}
	start := time.Now()
	_, _, err = cloneRepo(t.Context(), "https://"+ln.Addr().String()+"/a/b.git", "", t.TempDir(), lim)
	release()
	if took := time.Since(start); took > lim.Timeout+gitWaitDelay {
		t.Errorf("the clone took %s, with a deadline of %s", took, lim.Timeout)
	}
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("got %v, want a timeout", err)
	}
	if _, err := slots.take("ws_b", "u_2"); err != nil {
		t.Errorf("the slot wasn't freed: %v", err)
	}
	select {
	case c := <-conns:
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.Copy(io.Discard, c); err != nil {
			t.Errorf("the tunnel to the server stayed open: %v", err)
		}
	default:
		t.Error("git never reached the server")
	}
}
