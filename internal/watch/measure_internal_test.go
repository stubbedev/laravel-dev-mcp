package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	measureEnv       = "LARAVELD_MEASURE_WATCH"
	phpExt           = ".php"
	measureFdDir     = "/dev/fd"
	measureLowLimit  = 800
	measureIdle      = 3 * time.Second
	filesPerDir      = 20
	measureContent   = "<?php\n"
	measureFirstFile = "app/d000/f00000.php"
	measureLastFile  = "resources/views/d149/f02999.blade.php"
)

type measureSet struct {
	dir   string
	files int
	ext   string
}

func measureSets() []measureSet {
	return []measureSet{
		{dir: appDir, files: 5000, ext: phpExt},
		{dir: viewsDir, files: 3000, ext: ".blade" + phpExt},
		{dir: "routes", files: 10, ext: phpExt},
		{dir: "config", files: 40, ext: phpExt},
		{dir: "lang", files: 100, ext: phpExt},
		{dir: "database", files: 300, ext: phpExt},
		{dir: "vendor", files: 20000, ext: phpExt},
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

func openFileLimit(t *testing.T) syscall.Rlimit {
	t.Helper()

	var limit syscall.Rlimit

	err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit)
	if err != nil {
		t.Fatalf("getrlimit: %v", err)
	}

	return limit
}

func setOpenFileLimit(t *testing.T, limit syscall.Rlimit) {
	t.Helper()

	err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit)
	if err != nil {
		t.Fatalf("setrlimit %+v: %v", limit, err)
	}
}

func cpuTime(t *testing.T) time.Duration {
	t.Helper()

	var usage syscall.Rusage

	err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
	if err != nil {
		t.Fatalf("getrusage: %v", err)
	}

	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

//nolint:paralleltest // it lowers the process's open-file limit and counts the process's descriptors
func TestMeasureDescriptors(t *testing.T) {
	if os.Getenv(measureEnv) != "1" {
		t.Skipf("set %s=1 to measure descriptor use on a large synthetic app", measureEnv)
	}

	root := t.TempDir()
	files := writeMeasureTree(t, root)
	original := openFileLimit(t)

	for _, soft := range []uint64{original.Cur, measureLowLimit} {
		t.Run(fmt.Sprintf("soft limit %d", soft), func(t *testing.T) {
			setOpenFileLimit(t, syscall.Rlimit{Cur: soft, Max: original.Max})
			t.Cleanup(func() { setOpenFileLimit(t, original) })

			measureWatch(t, root, files)
		})
	}
}

func measureWatch(t *testing.T, root string, files map[string]string) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	opts := LaravelDefaults
	opts.Root = root
	opts.Notify = func(notice Notice) { t.Logf("notice: %s", notice) }

	before := openDescriptors(t)
	began := time.Now()

	started, err := newWatcher(ctx, opts)
	if err != nil {
		t.Fatalf("newWatcher = %v", err)
	}

	setup := time.Since(began)
	after := openDescriptors(t)
	included := 0

	for rel := range files {
		if started.rules.reported(rel) {
			included++
		}
	}

	t.Logf("tree: %d files, %d of them included; watched dirs: %d", len(files), included, len(started.dirs))
	t.Logf("descriptors: before %d, after %d, used %d; setup %s", before, after, after-before, setup)

	idleFrom := cpuTime(t)
	assertQuiet(t, started.out, measureIdle)
	t.Logf("idle cpu over %s: %s", measureIdle, cpuTime(t)-idleFrom)

	for _, rel := range []string{measureFirstFile, measureLastFile} {
		t.Logf("in-place write to %s reported after %s", rel, inPlaceLatency(t, started, root, rel))
	}

	cancel()

	for {
		_, open := testwait.Receive(t, started.out)
		if !open {
			return
		}
	}
}

func inPlaceLatency(t *testing.T, started *watcher, root, rel string) time.Duration {
	t.Helper()

	name := filepath.Join(root, filepath.FromSlash(rel))
	began := time.Now()

	err := os.WriteFile(name, []byte(measureContent+rel), 0o600)
	if err != nil {
		t.Fatalf("write %s: %v", name, err)
	}

	receiveAll(t, started.out, rel)

	return time.Since(began)
}
