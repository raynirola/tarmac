// Tests for the path limits of source extraction and for counting the directories it
// makes (extract.go). The size and entry limits are in runtime_caps_test.go.

package main

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestExtractDeepPaths checks a path too deep or too long is refused quickly and before
// anything is made, whatever the limits on size and entries.
func TestExtractDeepPaths(t *testing.T) {
	lim := extractLimits{total: 1 << 20, file: 1 << 20, entries: 10}
	for name, path := range map[string]string{
		"deep":      strings.Repeat("a/", 50_000) + "f",
		"just deep": strings.Repeat("a/", sourceMaxDepth) + "f",
		"long":      strings.Repeat(strings.Repeat("b", 100)+"/", 11) + "f",
	} {
		dst := t.TempDir()
		start := time.Now()
		err := extractTarGzLimited(tarGz(t, map[string]int{path: 1}), dst, lim)
		if err == nil {
			t.Errorf("%s: extracted", name)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: took %s", name, d)
		}
		if entries, _ := os.ReadDir(dst); len(entries) != 0 {
			t.Errorf("%s: made %d entries before refusing", name, len(entries))
		}
	}
	ok := strings.Repeat("a/", sourceMaxDepth-1) + "f"
	if err := extractTarGzLimited(tarGz(t, map[string]int{ok: 1}), t.TempDir(), extractLimits{total: 10, file: 10, entries: 100}); err != nil {
		t.Errorf("a path %d deep: %v", sourceMaxDepth, err)
	}
}

// TestExtractCountsDirectories checks the directories a file's path implies count
// toward the entry limit, once each.
func TestExtractCountsDirectories(t *testing.T) {
	lim := extractLimits{total: 100, file: 100, entries: 5}
	// x, x/y, and three files: five entries.
	dst := t.TempDir()
	if err := extractTarGzLimited(tarGz(t, map[string]int{"x/1": 1, "x/y/2": 1, "x/y/3": 1}), dst, lim); err != nil {
		t.Fatalf("within the limit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "x", "y", "3")); err != nil {
		t.Error(err)
	}
	// One file five directories deep: six entries.
	if err := extractTarGzLimited(tarGz(t, map[string]int{"a/b/c/d/e/f": 1}), t.TempDir(), lim); err == nil {
		t.Error("a file whose directories go past the limit was extracted")
	}
}

// TestPackGitArchivePaths checks a repository with a path the source limits would
// refuse is refused while packing.
func TestPackGitArchivePaths(t *testing.T) {
	deep := tar.Header{Typeflag: tar.TypeReg, Name: strings.Repeat("d/", 100) + "f", Size: 0, Mode: 0o644}
	if err := packGitArchive(tarOf(t, deep), io.Discard, 100); err == nil || !strings.Contains(err.Error(), "directories deep") {
		t.Errorf("deep path: %v", err)
	}
	t.Setenv("SOURCE_MAX_FILE_SIZE", "10")
	big := tar.Header{Typeflag: tar.TypeReg, Name: "big", Size: 11, Mode: 0o644}
	if err := packGitArchive(tarOf(t, big), io.Discard, 100); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("big file: %v", err)
	}
}

// TestExtractManyFilesInDeepDirectory checks many files sharing one deep directory are
// unpacked with one walk of it, not one per file, and that an archive whose paths add
// up to more than sourceMaxWork components is refused.
func TestExtractManyFilesInDeepDirectory(t *testing.T) {
	dir := strings.Repeat("d/", sourceMaxDepth-1)
	files := map[string]int{}
	for i := range 5000 {
		files[dir+strconv.Itoa(i)] = 0
	}
	start := time.Now()
	if err := extractTarGzLimited(tarGz(t, files), t.TempDir(), extractLimits{total: 1 << 20, file: 1 << 20, entries: 10_000}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("5000 files in one directory %d deep took %s", sourceMaxDepth, d)
	}

	x := &extraction{lim: extractLimits{total: 1, file: 1, entries: 1 << 40}, dirs: map[uint64]bool{}, made: map[uint64]bool{}, work: sourceMaxWork}
	if err := x.entry(&tar.Header{Name: "a", Typeflag: tar.TypeReg}, strings.NewReader("")); err == nil || !strings.Contains(err.Error(), "too deep in all") {
		t.Errorf("past the work budget: %v", err)
	}
}
