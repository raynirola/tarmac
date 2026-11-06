// A commit's source for a build: downloaded from GitHub, kept as the deployment's
// source archive (so it can be rebuilt and promoted), and unpacked for the build.

package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// prepareSource downloads a commit, keeps it as the deployment's source archive and
// unpacks rootDir of it for the build. It returns the build directory and archive key.
func (s *server) prepareSource(ctx context.Context, wsID string, c GitCommit, rootDir string) (src, key string, err error) {
	builds := filepath.Join(s.dataDir, "builds")
	download := filepath.Join(builds, "github-"+newID()+".tar.gz")
	defer os.Remove(download)
	if err := s.github.tarball(ctx, c.Installation, c.Repo, c.SHA, download); err != nil {
		return "", "", fmt.Errorf("downloading %s at %s: %w", c.Repo, c.Short(), err)
	}
	tmp := filepath.Join(builds, "github-"+newID())
	defer os.RemoveAll(tmp)
	if err := extractArchive(download, tmp); err != nil {
		return "", "", fmt.Errorf("unpacking %s: %w", c.Repo, err)
	}
	// GitHub's tarballs hold one directory, owner-repo-sha/.
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return "", "", fmt.Errorf("unexpected tarball layout from GitHub")
	}
	dir := filepath.Join(tmp, entries[0].Name())
	if rootDir != "" {
		dir = filepath.Join(dir, filepath.FromSlash(rootDir)) // rootDir is checked by cleanRootDir
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			return "", "", fmt.Errorf("%s has no directory %s at %s", c.Repo, rootDir, c.Short())
		}
	}
	archive := filepath.Join(builds, "source-"+newID()+".tar.gz")
	defer os.Remove(archive)
	if err := archiveDir(dir, archive); err != nil {
		return "", "", err
	}
	src = filepath.Join(builds, newID())
	if err := os.Rename(dir, src); err != nil {
		return "", "", err
	}
	key = "sources/" + newID() + ".tar.gz"
	if _, err := s.putSealed(ctx, wsID, sourcesBucket, key, archive); err != nil {
		slog.Warn("keeping source archive; this deployment can't be rebuilt or promoted", "err", err)
		key = ""
	}
	return src, key, nil
}

// cleanRootDir validates a subdirectory to build from: relative, inside the repository.
func cleanRootDir(dir string) (string, error) {
	dir = strings.Trim(strings.TrimSpace(dir), "/")
	if dir == "" || dir == "." {
		return "", nil
	}
	clean := path.Clean(dir)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(dir, "\\") {
		return "", badRequestf("the directory must be inside the repository, e.g. apps/web")
	}
	return clean, nil
}

// archiveDir writes dir as a gzipped tarball with paths relative to it, the format
// uploads use, so the deployment can be rebuilt and promoted. Symlinks are skipped, as
// the extractor skips them.
func archiveDir(dir, dst string) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			h.Name += "/"
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, in)
		return errors.Join(err, in.Close())
	})
	return errors.Join(err, tw.Close(), gz.Close(), f.Close())
}
