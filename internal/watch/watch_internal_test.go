package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	testDebounce = 50 * time.Millisecond
	burstSize    = 500
	appDir       = "app"
	viewsDir     = "resources/views"
	firstFile    = "app/a.php"
)

func writeFile(t *testing.T, root, rel string) string {
	t.Helper()

	testfs.WriteTree(t, root, map[string]string{rel: rel})

	return filepath.Join(root, filepath.FromSlash(rel))
}

func mkdir(t *testing.T, root, rel string) string {
	t.Helper()

	name := filepath.Join(root, filepath.FromSlash(rel))
	testfs.Mkdir(t, name)

	return name
}

func startWatcher(t *testing.T, opts Options) *watcher {
	t.Helper()

	started, err := newWatcher(t.Context(), opts)
	if err != nil {
		t.Fatalf("newWatcher(%+v) = %v", opts, err)
	}

	return started
}

func unexpectedNotice(t *testing.T) func(Notice) {
	t.Helper()

	return func(notice Notice) { t.Errorf("unexpected notice: %s", notice) }
}

func appOptions(t *testing.T, root string, debounce time.Duration, exclude ...string) Options {
	t.Helper()

	return Options{
		Root:     root,
		Include:  []string{appDir},
		Exclude:  exclude,
		Debounce: debounce,
		Notify:   unexpectedNotice(t),
	}
}

func receive(t *testing.T, batches <-chan Batch) Batch {
	t.Helper()

	batch, ok := testwait.Receive(t, batches)
	if !ok {
		t.Fatal("batch channel closed")
	}

	if batch.Err != nil {
		t.Fatalf("watch failed: %v", batch.Err)
	}

	return batch
}

func receiveAll(t *testing.T, batches <-chan Batch, want ...string) []string {
	t.Helper()

	var seen []string

	for !containsAll(seen, want) {
		seen = append(seen, receive(t, batches).Paths...)
	}

	return seen
}

func containsAll(paths, want []string) bool {
	return !slices.ContainsFunc(want, func(path string) bool { return !slices.Contains(paths, path) })
}

func assertQuiet(t *testing.T, batches <-chan Batch, wait time.Duration) {
	t.Helper()

	select {
	case batch := <-batches:
		t.Errorf("unexpected batch %q (err %v)", batch.Paths, batch.Err)
	case <-time.After(wait):
	}
}

func watchesUnder(watched *watcher, dir string) []string {
	return slices.DeleteFunc(watched.fs.WatchList(), func(name string) bool {
		return name != dir && !strings.HasPrefix(name, dir+string(filepath.Separator))
	})
}

func TestFileLifecycleIsReported(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	mkdir(t, root, appDir)
	watched := startWatcher(t, appOptions(t, root, testDebounce))

	original := filepath.Join(root, filepath.FromSlash(firstFile))
	renamed := filepath.Join(root, appDir, "b.php")

	steps := []struct {
		name string
		act  func() error
		want []string
	}{
		{
			name: "create",
			act:  func() error { return os.WriteFile(original, []byte("a"), 0o600) },
			want: []string{firstFile},
		},
		{
			name: "modify",
			act:  func() error { return os.WriteFile(original, []byte("b"), 0o600) },
			want: []string{firstFile},
		},
		{
			name: "rename",
			act:  func() error { return os.Rename(original, renamed) },
			want: []string{firstFile, "app/b.php"},
		},
		{name: "delete", act: func() error { return os.Remove(renamed) }, want: []string{"app/b.php"}},
	}

	for _, step := range steps {
		err := step.act()
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}

		receiveAll(t, watched.out, step.want...)
	}
}

func TestBurstIsOneBatch(t *testing.T) {
	t.Parallel()

	const debounce = 300 * time.Millisecond

	root := t.TempDir()
	mkdir(t, root, appDir)
	watched := startWatcher(t, appOptions(t, root, debounce))

	want := make([]string, 0, burstSize)
	for i := range burstSize {
		rel := fmt.Sprintf("app/f%03d.php", i)
		writeFile(t, root, rel)
		want = append(want, rel)
	}

	got := receive(t, watched.out)
	if !slices.Equal(got.Paths, want) {
		t.Errorf("burst batch has %d paths, want the %d written", len(got.Paths), len(want))
	}

	assertQuiet(t, watched.out, 3*debounce)
}

func TestNewDirectoriesAreWatchedAndExcludesAreNot(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	mkdir(t, root, "app/cache/sub")
	excluded := filepath.Join(root, appDir, "cache")
	watched := startWatcher(t, appOptions(t, root, testDebounce, "app/cache", "*.log"))

	if got := watchesUnder(watched, excluded); len(got) != 0 {
		t.Fatalf("excluded directory holds watches at start: %q", got)
	}

	writeFile(t, root, "app/new/deep/x.php")
	writeFile(t, root, "app/new/debug.log")
	writeFile(t, root, "app/cache/y.php")
	writeFile(t, root, "app/cache/later/z.php")
	writeFile(t, root, "app/sentinel.php")

	seen := receiveAll(t, watched.out, "app/new/deep/x.php", "app/sentinel.php")
	for _, path := range seen {
		if strings.HasPrefix(path, "app/cache") || strings.HasSuffix(path, ".log") {
			t.Errorf("excluded path %q reported", path)
		}
	}

	if got := watchesUnder(watched, excluded); len(got) != 0 {
		t.Errorf("excluded directory holds watches: %q", got)
	}

	deep := filepath.Join(root, appDir, "new", "deep")
	if !slices.Contains(watched.fs.WatchList(), deep) {
		t.Errorf("new directory %s holds no watch; watches: %q", deep, watched.fs.WatchList())
	}
}

func TestRemovedDirectoriesDropTheirWatches(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	deleted := mkdir(t, root, "app/deleted/sub")
	moved := mkdir(t, root, "app/moved/sub")
	watched := startWatcher(t, appOptions(t, root, testDebounce))

	for _, dir := range []string{deleted, moved} {
		if !slices.Contains(watched.fs.WatchList(), dir) {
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

	for _, dir := range []string{filepath.Dir(deleted), filepath.Dir(moved), filepath.Join(root, "outside")} {
		if got := watchesUnder(watched, dir); len(got) != 0 {
			t.Errorf("%s still holds watches: %q", dir, got)
		}
	}
}

func TestMissingIncludesArePickedUp(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	watched := startWatcher(t, Options{
		Root:     root,
		Include:  []string{"lang", viewsDir, laravel.DotEnv},
		Exclude:  nil,
		Debounce: testDebounce,
		Notify:   unexpectedNotice(t),
	})

	writeFile(t, root, "README.md")
	writeFile(t, root, "resources/js/app.js")
	writeFile(t, root, "resources/views/emails/welcome.blade.php")
	writeFile(t, root, "lang/en/auth.php")
	writeFile(t, root, laravel.DotEnv)

	seen := receiveAll(t, watched.out, "resources/views/emails/welcome.blade.php", "lang/en/auth.php", laravel.DotEnv)
	for _, path := range seen {
		if path == "README.md" || strings.HasPrefix(path, "resources/js") {
			t.Errorf("path outside the includes reported: %q", path)
		}
	}
}

func TestBusyConsumerGetsOneMergedBatch(t *testing.T) {
	t.Parallel()

	const bursts = 3

	root := t.TempDir()
	mkdir(t, root, appDir)
	watched := startWatcher(t, appOptions(t, root, testDebounce))

	want := make([]string, 0, bursts)
	for i := range bursts {
		rel := fmt.Sprintf("app/burst%d.php", i)
		writeFile(t, root, rel)
		want = append(want, rel)

		time.Sleep(4 * testDebounce)
	}

	got := receive(t, watched.out)
	if !slices.Equal(got.Paths, want) {
		t.Errorf("merged batch = %q, want %q", got.Paths, want)
	}

	assertQuiet(t, watched.out, 4*testDebounce)
}

func TestStartPublicChannel(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	mkdir(t, root, appDir)

	batches, err := Start(t.Context(), appOptions(t, root, testDebounce))
	if err != nil {
		t.Fatalf("Start = %v", err)
	}

	writeFile(t, root, firstFile)

	got := receive(t, batches)
	if !slices.Equal(got.Paths, []string{firstFile}) || got.Err != nil {
		t.Errorf("batch = %+v, want app/a.php", got)
	}
}
