package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const (
	measureEnv     = "LARAVELD_MEASURE_WATCH"
	measureFdDir   = "/dev/fd"
	filesPerDir    = 20
	measureContent = "<?php\n"
)

type measureSet struct {
	dir   string
	files int
	ext   string
}

func measureSets() []measureSet {
	return []measureSet{
		{dir: "app", files: 5000, ext: ".php"},
		{dir: "resources/views", files: 3000, ext: ".blade.php"},
		{dir: "routes", files: 10, ext: ".php"},
		{dir: "config", files: 40, ext: ".php"},
		{dir: "lang", files: 100, ext: ".php"},
		{dir: "database", files: 300, ext: ".php"},
		{dir: "vendor", files: 20000, ext: ".php"},
		{dir: "storage", files: 2000, ext: ".log"},
	}
}

func writeMeasureTree(t *testing.T, root string) map[string]string {
	t.Helper()

	files := map[string]string{laravel.DotEnv: "", laravel.ComposerLockFile: ""}

	for _, set := range measureSets() {
		for i := range set.files {
			files[fmt.Sprintf("%s/d%03d/f%05d%s", set.dir, i/filesPerDir, i, set.ext)] = measureContent
		}
	}

	testfs.WriteTree(t, root, files)

	return files
}

func openDescriptors(t *testing.T) int {
	t.Helper()

	entries, err := os.ReadDir(measureFdDir)
	if err != nil {
		t.Fatalf("read %s: %v", measureFdDir, err)
	}

	return len(entries)
}

func TestMeasureDescriptors(t *testing.T) {
	if os.Getenv(measureEnv) != "1" {
		t.Skipf("set %s=1 to measure descriptor use on a large synthetic app", measureEnv)
	}

	root := t.TempDir()
	files := writeMeasureTree(t, root)

	opts := LaravelDefaults
	opts.Root = root

	before := openDescriptors(t)
	began := time.Now()

	started, err := newWatcher(t.Context(), opts)
	if err != nil {
		t.Fatalf("newWatcher = %v", err)
	}

	setup := time.Since(began)
	after := openDescriptors(t)

	watchedFiles := 0
	for rel := range files {
		if started.rules.reported(rel) {
			watchedFiles++
		}
	}

	t.Logf("tree: %d files, %d of them included; watched dirs: %d", len(files), watchedFiles, len(started.dirs))
	t.Logf("descriptors: before %d, after %d, used %d; setup %s", before, after, after-before, setup)

	writeFile(t, root, filepath.ToSlash(filepath.Join("app", "d000", "measure.php")))
	receiveAll(t, started.out, "app/d000/measure.php")
}
