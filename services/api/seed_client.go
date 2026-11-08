// The seed's HTTP client: it talks to the running API as each demo account, with that
// account's seed token and a workspace, and uploads example folders the way `tarmac
// deploy` does (cli/deploy.go): a .tar.gz of the folder's files, honoring .gitignore.

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// seedClient calls the API as one account (its token) in one workspace (a slug; empty
// for the account's first).
type seedClient struct {
	base, token, workspace string
	http                   *http.Client
}

// as is the client acting in workspace slug.
func (c seedClient) as(slug string) seedClient {
	c.workspace = slug
	return c
}

// call sends a JSON request (body nil for none) and decodes a JSON answer into out (nil
// to ignore it). An answer outside 2xx is an error carrying the API's message.
func (c seedClient) call(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	return c.send(method, path, "application/json", r, out)
}

// send sends a request with a body of contentType and decodes the answer into out.
func (c seedClient) send(method, path, contentType string, body io.Reader, out any) error {
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", "tarmac-seed/1")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	if c.workspace != "" {
		req.Header.Set("X-Tarmac-Workspace", c.workspace)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if json.Unmarshal(b, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(b))
		}
		return &seedHTTPError{Status: resp.StatusCode, Message: e.Error}
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// seedHTTPError is an API answer outside 2xx.
type seedHTTPError struct {
	Status  int
	Message string
}

func (e *seedHTTPError) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Message) }

// hasStatus reports whether err is an API answer with this status.
func hasStatus(err error, status int) bool {
	var he *seedHTTPError
	return errors.As(err, &he) && he.Status == status
}

// projectPath, envPath and servicePath are the API paths of a project, one of its
// environments, and one of that environment's services.
func projectPath(project string) string { return "/v1/projects/" + url.PathEscape(project) }

func envPath(project, env string) string {
	return projectPath(project) + "/environments/" + url.PathEscape(env)
}

func servicePath(project, env, service string) string {
	return envPath(project, env) + "/services/" + url.PathEscape(service)
}

// upload deploys the folder dir to a service from its source, as `tarmac deploy` does,
// and returns the deployment.
func (c seedClient) upload(dir, project, env, service string) (Deployment, error) {
	files, err := seedSourceFiles(dir)
	if err != nil {
		return Deployment{}, err
	}
	if len(files) == 0 {
		return Deployment{}, fmt.Errorf("no files to deploy in %s", dir)
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(seedTarGz(pw, dir, files)) }()
	var d Deployment
	err = c.send(http.MethodPost, servicePath(project, env, service)+"/deployments", "application/gzip", pr, &d)
	pr.Close()
	return d, err
}

// seedSourceFiles lists the files to upload, relative to dir, like the CLI: in a git
// checkout the ones git doesn't ignore; otherwise everything but VCS and dependency
// folders.
func seedSourceFiles(dir string) ([]string, error) {
	var files []string
	out, err := exec.Command("git", "-C", dir, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err == nil {
		for _, f := range strings.Split(string(out), "\x00") {
			if info, err := os.Lstat(filepath.Join(dir, f)); f != "" && err == nil && info.Mode().IsRegular() {
				files = append(files, f)
			}
		}
		if len(files) > 0 {
			return files, nil
		}
	}
	skip := map[string]bool{".git": true, "node_modules": true, "vendor": true, ".venv": true, "__pycache__": true, ".DS_Store": true, ".env": true}
	err = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != dir && skip[e.Name()] {
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if e.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, p)
			files = append(files, rel)
		}
		return nil
	})
	return files, err
}

// seedTarGz writes files, relative to dir, to w as a gzipped tar archive.
func seedTarGz(w io.Writer, dir string, files []string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, name := range files {
		if err := seedTarFile(tw, dir, name); err != nil {
			return err
		}
	}
	return errors.Join(tw.Close(), gz.Close())
}

// seedTarFile writes one file, name relative to dir, to the archive.
func seedTarFile(tw *tar.Writer, dir, name string) error {
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	h, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	h.Name = filepath.ToSlash(name)
	if err := tw.WriteHeader(h); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// seedAPIURL is where the API is: TARMAC_API_URL, else DASHBOARD_URL (the API serves
// both), without a trailing slash.
func seedAPIURL() string {
	return strings.TrimRight(env("TARMAC_API_URL", env("DASHBOARD_URL", defaultDashboardURL)), "/")
}

// newSeedHTTP is the seed's HTTP client: generous for uploads, never hanging for ever.
func newSeedHTTP() *http.Client { return &http.Client{Timeout: 5 * time.Minute} }
