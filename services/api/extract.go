// Unpacking source tarballs safely, for uploads and source archives.

package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"os"
	"path"
	"strings"
)

// The longest path a source file may have, in bytes and in directories deep, and how
// many path components one archive's entries may have in all. Real projects stay far
// inside all three; every component costs a lookup when the entry is made, so deep
// paths repeated over many entries would make one small archive slow to unpack.
const (
	sourceMaxPath  = 1024
	sourceMaxDepth = 32
	sourceMaxWork  = 2_000_000
)

// extractLimits are how much one archive may unpack to: bytes in all, bytes in one file,
// and entries (files and directories, including the directories files are put in).
type extractLimits struct{ total, file, entries int64 }

// sourceLimits are the limits for source archives (runtime_caps.go).
func sourceLimits() extractLimits {
	return extractLimits{total: sourceMaxSize(), file: sourceMaxFileSize(), entries: sourceMaxFiles()}
}

// checkSourceName refuses an archive entry's cleaned path when it's longer than
// sourceMaxPath bytes or more than sourceMaxDepth directories deep.
func checkSourceName(name string) error {
	if len(name) > sourceMaxPath {
		return fmt.Errorf("the source has a path longer than %d characters", sourceMaxPath)
	}
	if strings.Count(name, "/") >= sourceMaxDepth {
		return fmt.Errorf("the source has a path more than %d directories deep", sourceMaxDepth)
	}
	return nil
}

// extractTarGz unpacks an uploaded source tarball into dst. Every path goes through
// os.Root, so entries can't escape dst; symlinks and special files are skipped. Past the
// source limits it fails, leaving what it wrote for the caller to remove.
func extractTarGz(r io.Reader, dst string) error {
	return extractTarGzLimited(r, dst, sourceLimits())
}

// extractTarGzLimited is extractTarGz with the given limits. Paths are checked
// (checkSourceName) and sizes against each entry's header before anything is made, and
// the copy never goes past that size. Every directory made counts as an entry, whether
// the archive lists it or a file's path implies it.
func extractTarGzLimited(r io.Reader, dst string, lim extractLimits) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()

	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	x := &extraction{root: root, lim: lim, dirs: map[uint64]bool{}, made: map[uint64]bool{}, seed: maphash.MakeSeed()}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := x.entry(h, tr); err != nil {
			return err
		}
	}
}

// extraction is one archive being unpacked: where to, its limits, and what it has
// made so far.
type extraction struct {
	root             *os.Root
	lim              extractLimits
	entries, written int64
	work             int64           // path components of the entries so far (sourceMaxWork)
	dirs             map[uint64]bool // hashes of the directories counted
	made             map[uint64]bool // hashes of the directories made on disk
	seed             maphash.Seed
}

// entry unpacks the archive entry h, whose content r reads, if it's a directory or a
// regular file. It fails past the limits, before making anything.
func (x *extraction) entry(h *tar.Header, r io.Reader) error {
	name := path.Clean(h.Name)
	if err := x.count(1); err != nil {
		return err
	}
	if err := checkSourceName(name); err != nil {
		return err
	}
	if x.work += int64(strings.Count(name, "/") + 1); x.work > sourceMaxWork {
		return fmt.Errorf("the source's paths are too deep in all; flatten some directories")
	}
	switch h.Typeflag {
	case tar.TypeDir:
		x.dirs[maphash.String(x.seed, name)] = true // counted as this entry
		if err := x.countDirs(path.Dir(name)); err != nil {
			return err
		}
		return x.mkdir(name)
	case tar.TypeReg:
		if h.Size > x.lim.file {
			return fmt.Errorf("%s is larger than %s; the source can't hold files that big", name, humanBytes(x.lim.file))
		}
		if x.written+h.Size > x.lim.total {
			return fmt.Errorf("the source unpacks to more than %s", humanBytes(x.lim.total))
		}
		if err := x.countDirs(path.Dir(name)); err != nil {
			return err
		}
		if dir := path.Dir(name); dir != "." {
			if err := x.mkdir(dir); err != nil {
				return err
			}
		}
		n, err := extractFile(x.root, name, h, r)
		x.written += n
		return err
	}
	return nil
}

// count adds n to the entries made, failing past the limit.
func (x *extraction) count(n int64) error {
	if x.entries += n; x.entries > x.lim.entries {
		return fmt.Errorf("the source has more than %d files and directories", x.lim.entries)
	}
	return nil
}

// countDirs counts dir and those of its parents not counted yet as entries.
func (x *extraction) countDirs(dir string) error {
	for ; dir != "." && dir != "/"; dir = path.Dir(dir) {
		h := maphash.String(x.seed, dir)
		if x.dirs[h] {
			return nil // and so were its parents
		}
		x.dirs[h] = true
		if err := x.count(1); err != nil {
			return err
		}
	}
	return nil
}

// mkdir makes dir and its parents under the root, once: a directory made before (by
// any entry) isn't walked again, so many files in one deep directory cost one walk.
func (x *extraction) mkdir(dir string) error {
	h := maphash.String(x.seed, dir)
	if x.made[h] {
		return nil
	}
	if err := x.root.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for d := dir; d != "." && d != "/"; d = path.Dir(d) {
		x.made[maphash.String(x.seed, d)] = true
	}
	return nil
}

// extractFile writes the regular file entry h, read from r, to name under root, whose
// directory exists, and returns how many bytes it wrote: never more than the entry's
// stated size.
func extractFile(root *os.Root, name string, h *tar.Header, r io.Reader) (int64, error) {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, h.FileInfo().Mode().Perm()|0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(r, h.Size))
	return n, errors.Join(err, f.Close())
}
