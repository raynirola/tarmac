// Cloning a public Git repository for a dashboard deploy. git runs on the control
// plane, so it's fenced in: HTTPS only (also for redirects), and every connection goes
// through a proxy here that dials public internet addresses only (dialPublicOnly), after
// resolving the name itself, so no internal host, loopback service or cloud metadata
// endpoint can be reached or probed, and DNS rebinding can't get around it. The proxy
// also caps what's downloaded (GIT_CLONE_MAX_MB), the clone has a deadline
// (GIT_CLONE_TIMEOUT) that ends git and every process it started and cuts the proxy's
// tunnels, a transfer that stalls is given up, the files are packed from git's own
// archive with a cap on their total size (nothing is checked out), and a workspace, and
// a user, clone one repository at a time.
// Errors never echo git's output, which would describe the hosts it tried.

package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// The limits on cloning a Git repository that an operator can't change.
const (
	gitCloneEntries     = 100_000 // files in one deploy
	gitClonesAtOnce     = 4       // across all workspaces
	gitProxyDialTimeout = 10 * time.Second
	// A transfer slower than gitLowSpeedBytes a second for gitLowSpeedTime is given up.
	gitLowSpeedBytes = 1000
	gitLowSpeedTime  = 60 * time.Second
	// How long git's output may stay open after git was stopped, before it's cut.
	gitWaitDelay = 5 * time.Second
)

// gitCloneLimits bound one clone: the bytes downloaded and, separately, the total size
// of the files deployed, and how long it may take.
type gitCloneLimits struct {
	MaxBytes int64
	Timeout  time.Duration

	dialer *net.Dialer // how the proxy dials; nil is public addresses only (tests reach loopback)
}

// loadGitCloneLimits reads GIT_CLONE_MAX_MB (default 512) and GIT_CLONE_TIMEOUT
// (default 5m) through getenv.
func loadGitCloneLimits(getenv func(string) string) (gitCloneLimits, error) {
	lim := gitCloneLimits{MaxBytes: maxUpload, Timeout: 5 * time.Minute}
	if v := getenv("GIT_CLONE_MAX_MB"); v != "" {
		mb, err := strconv.Atoi(v)
		if err != nil || mb <= 0 {
			return lim, fmt.Errorf("GIT_CLONE_MAX_MB=%q isn't a number of megabytes", v)
		}
		lim.MaxBytes = int64(mb) << 20
	}
	if v := getenv("GIT_CLONE_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return lim, fmt.Errorf("GIT_CLONE_TIMEOUT=%q isn't a duration like 5m", v)
		}
		lim.Timeout = d
	}
	return lim, nil
}

// errGitTooBig refuses a repository over the size limit.
var errGitTooBig = errors.New("over the size limit")

// checkGitURL is rawURL as an https URL with a host, or why it can't be cloned.
func checkGitURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Opaque != "" {
		return nil, badRequestf("Git URLs start with https://, e.g. https://github.com/owner/repo")
	}
	return u, nil
}

// cloneRepo fetches a public HTTPS repository's branch or tag (default: its default
// branch) within lim and packs its files into a new .tar.gz in dir. It returns a
// description of the source with any credentials in the URL redacted, and the archive.
func cloneRepo(ctx context.Context, rawURL, ref, dir string, lim gitCloneLimits) (what, archive string, err error) {
	u, err := checkGitURL(rawURL)
	if err != nil {
		return "", "", err
	}
	if strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " \t\r\n") {
		return "", "", badRequestf("%q isn't a branch or tag", ref)
	}
	what = "cloned " + u.Redacted()
	if ref != "" {
		what += " at " + ref
	}
	ctx, cancel := context.WithTimeout(ctx, lim.Timeout)
	defer cancel()
	proxy, err := startGitProxy(ctx, lim.MaxBytes, lim.dialer)
	if err != nil {
		return what, "", err
	}
	defer proxy.Close()
	repo := filepath.Join(dir, "repo")
	args := []string{"clone", "--depth", "1", "--single-branch", "--no-tags", "--no-checkout"}
	if ref != "" {
		args = append(args, "--branch", ref)
	}
	out, err := gitCommand(ctx, dir, proxy.URL(), append(args, "--", rawURL, repo)...).CombinedOutput()
	if err != nil {
		return what, "", cloneFailure(ctx, proxy, string(out), u.Hostname(), ref, lim)
	}
	archive, err = archiveHead(ctx, repo, dir, lim.MaxBytes)
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		err = badRequestf("cloning timed out after %s", lim.Timeout)
	case errors.Is(err, errGitTooBig):
		err = badRequestf("that repository's files are over %d MB", lim.MaxBytes>>20)
	}
	return what, archive, err
}

// cloneFailure is what to tell the user about a failed clone of host at ref, from what
// the proxy saw and git's output out, which isn't shown: it would describe the hosts
// and ports git tried.
func cloneFailure(ctx context.Context, proxy *gitProxy, out, host, ref string, lim gitCloneLimits) error {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return badRequestf("cloning timed out after %s", lim.Timeout)
	case proxy.over.Load():
		return badRequestf("that repository is over %d MB", lim.MaxBytes>>20)
	case proxy.unreachable.Load():
		return badRequestf("couldn't reach %s; only repositories on the public internet, over HTTPS, can be deployed", host)
	case ref != "" && strings.Contains(out, "Remote branch") && strings.Contains(out, "not found"):
		return badRequestf("%q isn't a branch or tag of that repository", ref)
	}
	return badRequestf("couldn't clone that repository; check that the URL is right and the repository is public")
}

// gitCommand is git with args, run in dir, fenced in: no system or user config (their
// credential helpers, insteadOf rewrites and proxies), no prompts, HTTPS only (also
// for redirects and submodules: no file://, ssh or ext:: transports), every connection
// through proxyURL, a stalled transfer given up, and none of the API's own environment.
// The end of ctx stops git and every process it started (stopWithGroup).
func gitCommand(ctx context.Context, dir, proxyURL string, args ...string) *exec.Cmd {
	fenced := []string{"-c", "credential.helper=", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always",
		"-c", "http.proxyAuthMethod=basic", "-c", "core.hooksPath=" + os.DevNull,
		"-c", fmt.Sprintf("http.lowSpeedLimit=%d", gitLowSpeedBytes),
		"-c", fmt.Sprintf("http.lowSpeedTime=%d", int(gitLowSpeedTime/time.Second))}
	cmd := exec.CommandContext(ctx, "git", append(fenced, args...)...)
	stopWithGroup(cmd)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "LC_ALL=C",
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true", "GCM_INTERACTIVE=never",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		// The proxy's password stays out of the process's arguments.
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.proxy", "GIT_CONFIG_VALUE_0=" + proxyURL}
	return cmd
}

// stopWithGroup runs cmd in a process group of its own and, when its context ends, kills
// the whole group: git's helpers (git-remote-https) hold its output open and would
// otherwise outlive it, and Wait with them. Output still open gitWaitDelay after that is
// cut, so Wait always returns.
func stopWithGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = gitWaitDelay
}

// archiveHead packs the files of repo's HEAD (as git archive sees them) into a new
// .tar.gz in dir, up to max bytes of files.
func archiveHead(ctx context.Context, repo, dir string, max int64) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stops git if packing gave up early
	cmd := gitCommand(ctx, dir, "", "-C", repo, "archive", "--format=tar", "HEAD")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "upload-*.tar.gz")
	if err != nil {
		cancel()
		cmd.Wait()
		return "", err
	}
	err = packGitArchive(stdout, f, max)
	if err != nil {
		cancel()
	}
	err = errors.Join(err, f.Close())
	if werr := cmd.Wait(); err == nil && werr != nil {
		err = fmt.Errorf("git archive: %w", werr)
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// packGitArchive copies the regular files of the tar stream r into w as a .tar.gz, and
// refuses a stream whose files add up to more than max bytes or gitCloneEntries files,
// or that has none.
func packGitArchive(r io.Reader, w io.Writer, max int64) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	tr := tar.NewReader(r)
	var total int64
	count := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if h.Typeflag != tar.TypeReg || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			continue // directories come with their files; links and the rest aren't deployed
		}
		if err := checkGitEntry(name, h.Size); err != nil {
			return err
		}
		if total += h.Size; total > max || count >= gitCloneEntries {
			return errGitTooBig
		}
		count++
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: h.Size,
			Mode: h.Mode & 0o755, ModTime: h.ModTime, Format: tar.FormatPAX}); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		return err
	}
	if count == 0 {
		return badRequestf("there are no files to deploy")
	}
	return nil
}

// checkGitEntry refuses a repository file the source limits would refuse once it's
// unpacked (extract.go): a path too long or too deep, or a file too big. Packing stops
// there, before writing the rest.
func checkGitEntry(name string, size int64) error {
	if err := checkSourceName(name); err != nil {
		return badRequestf("%s", err)
	}
	if max := sourceMaxFileSize(); size > max {
		return badRequestf("%s is larger than %s; the source can't hold files that big", name, humanBytes(max))
	}
	return nil
}

// --- the proxy git connects through

// gitProxy is an HTTP CONNECT proxy on loopback for one clone. It takes only CONNECT
// requests carrying its own random credentials, dials public addresses only, and cuts
// every tunnel once max bytes in all have come back.
type gitProxy struct {
	ln       net.Listener
	ctx      context.Context
	user     string
	password string
	max      int64
	dialer   *net.Dialer

	received    atomic.Int64
	over        atomic.Bool // the download went over max
	unreachable atomic.Bool // a destination was refused or didn't answer

	mu    sync.Mutex
	conns map[net.Conn]bool
	wg    sync.WaitGroup
}

// startGitProxy starts a gitProxy that dials with dialer (nil: public addresses only)
// and lives until Close or the end of ctx, which cut its tunnels.
func startGitProxy(ctx context.Context, max int64, dialer *net.Dialer) (*gitProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	if dialer == nil {
		dialer = publicDialer(gitProxyDialTimeout)
	}
	p := &gitProxy{ln: ln, ctx: ctx, user: "git", password: newID() + newID(), max: max,
		dialer: dialer, conns: map[net.Conn]bool{}}
	p.wg.Add(1)
	go p.serve()
	return p, nil
}

// URL is the proxy's address with its credentials, for git's http.proxy.
func (p *gitProxy) URL() string {
	return "http://" + p.user + ":" + p.password + "@" + p.ln.Addr().String()
}

// Close stops the proxy, cuts its tunnels and waits for them to end.
func (p *gitProxy) Close() {
	p.shut()
	p.wg.Wait()
}

// shut stops the proxy taking connections and cuts the ones it has. It may be called
// more than once.
func (p *gitProxy) shut() {
	p.ln.Close()
	p.mu.Lock()
	for c := range p.conns {
		c.Close()
	}
	p.conns = nil
	p.mu.Unlock()
}

// track remembers c, to close it with the proxy; false if the proxy is closed.
func (p *gitProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns == nil {
		c.Close()
		return false
	}
	p.conns[c] = true
	return true
}

// serve accepts connections until the proxy is shut, which the end of its context does.
func (p *gitProxy) serve() {
	defer p.wg.Done()
	stop := context.AfterFunc(p.ctx, p.shut)
	defer stop()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		if !p.track(c) {
			return
		}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.handle(c)
		}()
	}
}

// handle serves one client connection: a CONNECT request, then the tunnel.
func (p *gitProxy) handle(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(gitProxyDialTimeout))
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	switch {
	case req.Method != http.MethodConnect:
		io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\nConnection: close\r\n\r\n")
		return
	case !p.authorized(req.Header.Get("Proxy-Authorization")):
		io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"git\"\r\nConnection: close\r\n\r\n")
		return
	}
	up, err := p.dialer.DialContext(p.ctx, "tcp", req.Host)
	if err != nil {
		p.unreachable.Store(true)
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n")
		return
	}
	if !p.track(up) {
		return
	}
	defer up.Close()
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	c.SetDeadline(time.Time{})
	go func() {
		io.Copy(up, br) // what git sends, including anything it sent ahead
		up.Close()
	}()
	io.Copy(c, &cappedReader{r: up, p: p})
}

// authorized reports whether a Proxy-Authorization header carries the proxy's
// credentials.
func (p *gitProxy) authorized(header string) bool {
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(p.user+":"+p.password))
	return subtle.ConstantTimeCompare([]byte(header), []byte(want)) == 1
}

// cappedReader reads a tunnel's downstream, counting it against the proxy's limit.
type cappedReader struct {
	r io.Reader
	p *gitProxy
}

// Read reads from the tunnel, failing once the proxy has received more than its limit.
func (c *cappedReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	if c.p.received.Add(int64(n)) > c.p.max {
		c.p.over.Store(true)
		return 0, errGitTooBig
	}
	return n, err
}

// --- one clone per workspace, and per user, at a time

// gitCloneSlots limits Git clones: one per workspace and one per user, so one account
// can't hold the others back however many workspaces it has, and gitClonesAtOnce in all.
var gitCloneSlots = &cloneSlots{max: gitClonesAtOnce, busy: map[string]bool{}}

// cloneSlots counts the clones running, and who and where they run for.
type cloneSlots struct {
	mu      sync.Mutex
	max     int
	running int
	busy    map[string]bool // the "ws:" and "user:" keys of the clones running
}

// take reserves a slot for userID's clone in workspace wsID; release frees it, once.
func (s *cloneSlots) take(wsID, userID string) (release func(), err error) {
	ws, user := "ws:"+wsID, "user:"+userID
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.busy[ws]:
		return nil, &apiError{http.StatusTooManyRequests, "a Git deploy is already running in this workspace; try again when it's done"}
	case s.busy[user]:
		return nil, &apiError{http.StatusTooManyRequests, "you already have a Git deploy running; try again when it's done"}
	case s.running >= s.max:
		return nil, &apiError{http.StatusTooManyRequests, "too many Git deploys are running; try again in a minute"}
	}
	s.busy[ws], s.busy[user] = true, true
	s.running++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.busy, ws)
			delete(s.busy, user)
			s.running--
			s.mu.Unlock()
		})
	}, nil
}
