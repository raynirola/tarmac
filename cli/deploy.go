// tarmac deploy: uploading a folder (or naming an image) to deploy, and
// following a deployment's log until it settles. Commands on existing
// deployments are in deployments.go; the WebSocket stream is in stream.go.

package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// deployment is one deployment of a service, as the API reports it.
type deployment struct {
	ID          string   `json:"id"`
	Status      string   `json:"status"`
	Trigger     string   `json:"trigger"`
	RollbackOf  string   `json:"rollback_of"`
	Error       string   `json:"error"`
	Project     string   `json:"project"`
	Environment string   `json:"environment"`
	Service     string   `json:"service"`
	ServiceType string   `json:"service_type"`
	URL         string   `json:"url"`
	CreatedAt   string   `json:"created_at"`
	ConfigVars  []string `json:"config_variables"`
}

// inProgress reports whether a deployment with this status hasn't settled yet.
func inProgress(status string) bool {
	return status == "queued" || status == "building" || status == "deploying"
}

// deploy uploads a folder's source (or with --image names a prebuilt image),
// creating the project, environment and service if they're new, and follows
// the deployment.
func deploy(args []string) error {
	flags := flag.NewFlagSet("deploy", flag.ExitOnError)
	tf := addTargetFlags(flags)
	worker := flags.Bool("worker", false, "create the service as a worker (no HTTP) if it doesn't exist")
	image := flags.String("image", "", "deploy a prebuilt image from a registry instead of a folder, e.g. nginx:1.27")
	pos := parseFlags(flags, args)
	typ := "app"
	if *worker {
		typ = "worker"
	}
	if *image != "" {
		if len(pos) > 0 {
			return errors.New("usage: tarmac deploy --image <image> [-p project] [-s service]   (no folder)")
		}
		t := tf.resolve(".")
		fmt.Printf("Deploying image %s to %s\n", *image, t)
		var d deployment
		if err := sendJSON(http.MethodPost, t.servicePath()+"/deploy-image?create=1&type="+typ, map[string]string{"image": *image}, &d); err != nil {
			return err
		}
		return follow(d)
	}
	dir := "."
	if len(pos) > 0 {
		dir = pos[0]
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	t := tf.resolve(abs)

	files, err := sourceFiles(abs)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no files to deploy in %s", abs)
	}
	fmt.Printf("Deploying %s to %s (%d files)\n", abs, t, len(files))

	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeTarGz(pw, abs, files)) }()
	resp, err := http.Post(apiURL+t.servicePath()+"/deployments?create=1&type="+typ, "application/gzip", pr)
	if err != nil {
		return unreachable(err)
	}
	var d deployment
	if err := decode(resp, &d); err != nil {
		return err
	}
	return follow(d)
}

// follow streams a deployment's log until it's live or done for: over the platform's
// WebSocket stream, or by polling if that can't connect.
func follow(d deployment) error {
	fmt.Printf("Deployment %s (%s): %s/deployments/%s\n\n", d.ID, d.Service, apiURL, d.ID)
	var printed int64
	if settled, err := followStream(d, &printed); err == nil {
		return report(settled)
	}
	offset := fmt.Sprint(printed)
	for {
		resp, err := http.Get(fmt.Sprintf("%s/v1/deployments/%s/logs?offset=%s", apiURL, d.ID, offset))
		if err != nil {
			return unreachable(err)
		}
		if resp.StatusCode != http.StatusOK {
			return decode(resp, nil)
		}
		io.Copy(os.Stdout, resp.Body)
		resp.Body.Close()
		offset = resp.Header.Get("X-Next-Offset")
		if resp.Header.Get("X-More-Log") == "true" { // the log comes a page at a time
			continue
		}
		if status := resp.Header.Get("X-Deployment-Status"); !inProgress(status) {
			d.Status = status
			return report(d)
		}
		time.Sleep(700 * time.Millisecond)
	}
}

// report says how a settled deployment ended.
func report(d deployment) error {
	switch d.Status {
	case "live":
		switch {
		case d.URL != "" && d.ServiceType == "app":
			fmt.Printf("\n✓ %s is live at %s\n", d.Service, d.URL)
		case d.ServiceType == "cron":
			fmt.Printf("\n✓ %s is deployed and runs on its schedule (`tarmac run -s %s` to run it now)\n", d.Service, d.Service)
		default:
			fmt.Printf("\n✓ %s is running\n", d.Service)
		}
		return nil
	case "superseded":
		fmt.Printf("\n✓ deployed, and already replaced by a newer deployment\n")
		return nil
	case "failed":
		return fmt.Errorf("deployment failed; full log at %s/deployments/%s", apiURL, d.ID)
	case "cancelled":
		return fmt.Errorf("deployment %s was cancelled", d.ID)
	case "rejected":
		return fmt.Errorf("deployment %s was rejected", d.ID)
	case "awaiting_approval":
		fmt.Printf("\n⏸ %s/%s is protected; %s waits for approval: tarmac approve %s (or the dashboard)\n", d.Project, d.Environment, d.ID, d.ID)
		return nil
	}
	return fmt.Errorf("deployment %s is %s", d.ID, d.Status)
}

// followAll follows the redeploys a config change triggered, one after another.
func followAll(ds []deployment, what string) error {
	if len(ds) == 0 {
		fmt.Printf("Nothing live is affected; the change applies to %s's next deploy.\n", what)
		return nil
	}
	for _, d := range ds {
		if err := follow(d); err != nil {
			return err
		}
	}
	return nil
}

// sourceFiles lists the files to upload, relative to dir. In a git checkout it
// honors .gitignore; otherwise (or if git lists nothing, e.g. inside an ignored
// folder) it skips VCS and dependency folders.
func sourceFiles(dir string) ([]string, error) {
	var files []string
	out, err := exec.Command("git", "-C", dir, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err == nil {
		for _, f := range strings.Split(string(out), "\x00") {
			// ls-files also lists tracked files that were deleted from disk.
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

// writeTarGz writes files, relative to dir, to w as a gzipped tar archive.
func writeTarGz(w io.Writer, dir string, files []string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, name := range files {
		if err := addFile(tw, dir, name); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// addFile writes one file, name relative to dir, to the archive.
func addFile(tw *tar.Writer, dir, name string) error {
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
