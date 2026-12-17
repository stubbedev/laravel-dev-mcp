//go:build linux

package watch

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func watchesUnder(watched *watcher, dir string) []string {
	inotify, ok := watched.source.(*inotifySource)
	if !ok {
		return nil
	}

	return slices.DeleteFunc(inotify.watched(), func(name string) bool { return !within(name, dir) })
}

func TestExcludedDirectoriesHoldNoWatch(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	mkdir(t, root, "app/cache/sub")
	excluded := filepath.Join(root, appDir, "cache")
	watched := startWatcher(t, appOptions(t, root, testDebounce, "app/cache"))

	writeFile(t, root, "app/cache/later/z.php")
	writeFile(t, root, "app/new/deep/x.php")
	receiveAll(t, watched.out, "app/new/deep/x.php")

	if got := watchesUnder(watched, excluded); len(got) != 0 {
		t.Errorf("excluded directory holds watches: %q", got)
	}

	deep := filepath.Join(root, appDir, "new", "deep")
	if got := watchesUnder(watched, deep); !slices.Equal(got, []string{deep}) {
		t.Errorf("new directory %s holds watches %q, want its own", deep, got)
	}
}

func TestRemovedAndMovedDirectoriesDropTheirWatches(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	deleted := mkdir(t, root, "app/deleted/sub")
	moved := mkdir(t, root, "app/moved/sub")
	watched := startWatcher(t, appOptions(t, root, testDebounce))

	for _, dir := range []string{deleted, moved} {
		if len(watchesUnder(watched, dir)) == 0 {
			t.Fatalf("%s holds no watch at start", dir)
		}
	}

	err := os.RemoveAll(filepath.Dir(deleted))
	if err != nil {
		t.Fatalf("remove %s: %v", deleted, err)
	}

	err = os.Rename(filepath.Dir(moved), filepath.Join(root, "outside"))
	if err != nil {
		t.Fatalf("move %s: %v", moved, err)
	}

	receiveAll(t, watched.out, "app/deleted", "app/moved")
	writeFile(t, root, "app/sentinel.php")
	receiveAll(t, watched.out, "app/sentinel.php")

	for _, dir := range []string{filepath.Dir(deleted), filepath.Dir(moved)} {
		if got := watchesUnder(watched, dir); len(got) != 0 {
			t.Errorf("%s still holds watches: %q", dir, got)
		}
	}
}

func TestAWriteInChunksIsOneChange(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	mkdir(t, root, appDir)
	name := writeFile(t, root, firstFile)
	watched := startWatcher(t, appOptions(t, root, testDebounce))

	file, err := os.OpenFile(name, os.O_WRONLY|os.O_TRUNC, 0) //nolint:gosec // a file of the test's own temp dir
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}

	for range 100 {
		_, err = file.WriteString("chunk\n")
		if err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	assertQuiet(t, watched.out, 4*testDebounce)

	err = file.Close()
	if err != nil {
		t.Fatalf("close %s: %v", name, err)
	}

	receiveAll(t, watched.out, firstFile)
}
