// Command neo is the neocloud CLI.
package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"
)

const usageText = `neo: deploy apps to neocloud

usage:
  neo deploy [--name app] [dir]   build and deploy a folder (default: the current one)
  neo apps                        list apps
  neo logs [-f] <app>             show an app's output (-f to follow)
  neo destroy <app>               stop an app and delete it
  neo status                      platform health
`

var apiURL = func() string {
	if v := os.Getenv("NEO_API_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:8080"
}()

type deployment struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Status  string `json:"status"`
	URL     string `json:"url"`
	Error   string `json:"error"`
}

type project struct {
	Name        string       `json:"name"`
	URL         string       `json:"url"`
	Live        *deployment  `json:"live"`
	Deployments []deployment `json:"deployments"`
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "deploy":
		err = deploy(args)
	case "apps":
		err = apps()
	case "logs":
		err = logs(args)
	case "destroy":
		err = destroy(args)
	case "status":
		err = status()
	case "help", "-h", "--help":
		fmt.Print(usageText)
	default:
		fmt.Fprint(os.Stderr, usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func deploy(args []string) error {
	flags := flag.NewFlagSet("deploy", flag.ExitOnError)
	name := flags.String("name", "", "app name (default: the folder name)")
	flags.Parse(args)
	dir := "."
	if flags.NArg() > 0 {
		dir = flags.Arg(0)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if *name == "" {
		*name = slugify(filepath.Base(abs))
	}

	files, err := sourceFiles(abs)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no files to deploy in %s", abs)
	}
	fmt.Printf("Deploying %s from %s (%d files)\n", *name, abs, len(files))

	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeTarGz(pw, abs, files)) }()
	resp, err := http.Post(apiURL+"/v1/projects/"+url.PathEscape(*name)+"/deployments", "application/gzip", pr)
	if err != nil {
		return unreachable(err)
	}
	var d deployment
	if err := decode(resp, &d); err != nil {
		return err
	}
	fmt.Printf("Deployment %s: %s/deployments/%s\n\n", d.ID, apiURL, d.ID)

	offset := "0"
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

		switch resp.Header.Get("X-Deployment-Status") {
		case "live":
			fmt.Printf("\n✓ %s is live at %s\n", *name, d.URL)
			return nil
		case "superseded":
			fmt.Printf("\n✓ deployed, and already replaced by a newer deployment\n")
			return nil
		case "failed":
			return fmt.Errorf("deployment failed; full log at %s/deployments/%s", apiURL, d.ID)
		}
		time.Sleep(700 * time.Millisecond)
	}
}

func apps() error {
	var projects []project
	if err := getJSON("/v1/projects", &projects); err != nil {
		return err
	}
	if len(projects) == 0 {
		fmt.Println("No apps yet. Run `neo deploy` in a project folder.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "APP\tSTATUS\tURL")
	for _, p := range projects {
		status, link := "-", "-"
		if len(p.Deployments) > 0 {
			status = p.Deployments[0].Status
		}
		if p.Live != nil {
			link = p.URL
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", p.Name, status, link)
	}
	return tw.Flush()
}

func logs(args []string) error {
	flags := flag.NewFlagSet("logs", flag.ExitOnError)
	follow := flags.Bool("f", false, "follow the output")
	flags.Parse(args)
	if flags.NArg() != 1 {
		return errors.New("usage: neo logs [-f] <app>")
	}
	u := apiURL + "/v1/projects/" + url.PathEscape(flags.Arg(0)) + "/logs"
	if *follow {
		u += "?follow=1"
	}
	resp, err := http.Get(u)
	if err != nil {
		return unreachable(err)
	}
	if resp.StatusCode != http.StatusOK {
		return decode(resp, nil)
	}
	defer resp.Body.Close()
	_, err = io.Copy(os.Stdout, resp.Body)
	return err
}

func destroy(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: neo destroy <app>")
	}
	req, _ := http.NewRequest(http.MethodDelete, apiURL+"/v1/projects/"+url.PathEscape(args[0]), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return unreachable(err)
	}
	if err := decode(resp, nil); err != nil {
		return err
	}
	fmt.Printf("Destroyed %s\n", args[0])
	return nil
}

func status() error {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(apiURL + "/healthz")
	if err != nil {
		return unreachable(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	fmt.Printf("%s %s", resp.Status, body)
	if resp.StatusCode != http.StatusOK {
		return errors.New("platform unhealthy")
	}
	return nil
}

// sourceFiles lists the files to upload, relative to dir. In a git checkout it
// honors .gitignore; otherwise it skips VCS and dependency folders.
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
		return files, nil
	}

	skip := map[string]bool{".git": true, "node_modules": true, "vendor": true, ".venv": true, "__pycache__": true, ".DS_Store": true}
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

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	return s
}

func getJSON(path string, v any) error {
	resp, err := http.Get(apiURL + path)
	if err != nil {
		return unreachable(err)
	}
	return decode(resp, v)
}

// decode reads a JSON response into v (if non-nil), turning API errors into Go errors.
func decode(resp *http.Response, v any) error {
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.NewDecoder(resp.Body).Decode(&e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("API returned %s", resp.Status)
	}
	if v == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func unreachable(err error) error {
	return fmt.Errorf("can't reach the neocloud API at %s (is `just dev` running?): %w", apiURL, err)
}
