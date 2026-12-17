package watch

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/stubbedev/laraveld/internal/clock/clocktest"
	"github.com/stubbedev/laraveld/internal/testfs"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	roomyOpenFiles = 100
	tightOpenFiles = 4
	sixOpenFiles   = 6
)

var errUnknownVnode = errors.New("unknown vnode")

type fakeVnodes struct {
	mu      sync.Mutex
	next    vnode
	watched map[vnode]string
	fired   chan []vnode
	woken   chan struct{}
}

func newFakeVnodes() *fakeVnodes {
	return &fakeVnodes{
		mu:      sync.Mutex{},
		next:    0,
		watched: make(map[vnode]string),
		fired:   make(chan []vnode),
		woken:   make(chan struct{}),
	}
}

func (f *fakeVnodes) watch(name string) (vnode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.next++
	f.watched[f.next] = name

	return f.next, nil
}

func (f *fakeVnodes) unwatch(node vnode) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if _, ok := f.watched[node]; !ok {
		return fmt.Errorf("%w: %d", errUnknownVnode, node)
	}

	delete(f.watched, node)

	return nil
}

func (f *fakeVnodes) read() ([]vnode, error) {
	select {
	case fired := <-f.fired:
		return fired, nil
	case <-f.woken:
		return nil, errWoken
	}
}

func (f *fakeVnodes) wake() error {
	close(f.woken)

	return nil
}

func (*fakeVnodes) close() error { return nil }

func (f *fakeVnodes) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Sorted(maps.Values(f.watched))
}

func (f *fakeVnodes) fire(t *testing.T, name string) {
	t.Helper()

	f.mu.Lock()

	var fired []vnode

	for id, watched := range f.watched {
		if watched == name {
			fired = append(fired, id)
		}
	}
	f.mu.Unlock()

	if len(fired) == 0 {
		t.Fatalf("fire %s: not watched; watched: %q", name, f.names())
	}

	f.fired <- fired
}

type budgetRig struct {
	vnodes  *fakeVnodes
	clock   *clocktest.Fake
	notices chan Notice
	n       *budgetNotifier
}

func newBudgetRig(t *testing.T, openFiles uint64) *budgetRig {
	t.Helper()

	rig := &budgetRig{
		vnodes:  newFakeVnodes(),
		clock:   clocktest.New(time.Unix(0, 0).UTC()),
		notices: make(chan Notice, 1),
		n:       nil,
	}
	rig.n = newBudgetNotifier(budgetNotifierConfig{
		vnodes:    rig.vnodes,
		openFiles: openFiles,
		clock:     rig.clock,
		notify:    func(notice Notice) { rig.notices <- notice },
	})

	t.Cleanup(func() {
		err := rig.n.Close()
		if err != nil {
			t.Errorf("Close = %v", err)
		}

		if left := rig.vnodes.names(); len(left) != 0 {
			t.Errorf("vnodes left open after Close: %q", left)
		}
	})

	return rig
}

func (r *budgetRig) add(t *testing.T, dir string) {
	t.Helper()

	err := r.n.Add(dir)
	if err != nil {
		t.Fatalf("Add(%s) = %v", dir, err)
	}
}

func (r *budgetRig) expect(t *testing.T, want ...fsnotify.Event) {
	t.Helper()

	for _, event := range want {
		got, ok := testwait.Receive(t, r.n.Events())
		if !ok {
			t.Fatal("event channel closed")
		}

		if got != event {
			t.Fatalf("event = %v, want %v", got, event)
		}
	}
}

func overwrite(t *testing.T, name, content string) {
	t.Helper()

	err := os.WriteFile(name, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func threeFiles(t *testing.T) (string, []string) {
	t.Helper()

	dir := t.TempDir()
	files := []string{filepath.Join(dir, "a.php"), filepath.Join(dir, "b.php"), filepath.Join(dir, "c.php")}

	for _, name := range files {
		testfs.Write(t, name, "x")
	}

	return dir, files
}

func TestWithinTheBudgetEveryFileIsWatched(t *testing.T) {
	t.Parallel()

	dir, files := threeFiles(t)
	rig := newBudgetRig(t, roomyOpenFiles)
	rig.add(t, dir)

	if got, want := rig.vnodes.names(), slices.Concat([]string{dir}, files); !slices.Equal(got, want) {
		t.Fatalf("watched = %q, want %q", got, want)
	}

	overwrite(t, files[1], "x")
	rig.vnodes.fire(t, files[1])
	rig.expect(t, fsnotify.Event{Name: files[1], Op: fsnotify.Write})

	select {
	case notice := <-rig.notices:
		t.Errorf("unexpected notice within the budget: %s", notice)
	default:
	}
}

func TestOverTheBudgetUnwatchedFilesAreRescanned(t *testing.T) {
	t.Parallel()

	dir, files := threeFiles(t)
	rig := newBudgetRig(t, tightOpenFiles)
	rig.add(t, dir)

	if got, want := rig.vnodes.names(), []string{dir, files[0]}; !slices.Equal(got, want) {
		t.Fatalf("watched = %q, want the directory and one file within a budget of 2: %q", got, want)
	}

	notice, _ := testwait.Receive(t, rig.notices)
	if want := (Notice{OpenFiles: tightOpenFiles, Budget: 2, Interval: rescanInterval}); notice != want {
		t.Errorf("notice = %+v, want %+v", notice, want)
	}

	overwrite(t, files[2], "longer")
	rig.clock.Next(t, rescanInterval).Fire()
	rig.expect(t, fsnotify.Event{Name: files[2], Op: fsnotify.Write})

	rig.add(t, t.TempDir())

	select {
	case again := <-rig.notices:
		t.Errorf("notice repeated: %s", again)
	default:
	}
}

func TestDirectoriesTakeTheBudgetFromFiles(t *testing.T) {
	t.Parallel()

	dir, files := threeFiles(t)
	empty := t.TempDir()
	rig := newBudgetRig(t, sixOpenFiles)
	rig.add(t, dir)

	if got, want := rig.vnodes.names(), []string{dir, files[0], files[1]}; !slices.Equal(got, want) {
		t.Fatalf("watched = %q, want the directory and two files within a budget of 3: %q", got, want)
	}

	rig.add(t, empty)

	got := rig.vnodes.names()
	if want := []string{dir, files[0], empty}; !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("watched = %q, want the new directory in place of the last file: %q", got, want)
	}
}

func TestDirectoryEventsReportEntryChanges(t *testing.T) {
	t.Parallel()

	dir, files := threeFiles(t)
	sub := filepath.Join(dir, "sub")
	testfs.Mkdir(t, sub)

	rig := newBudgetRig(t, roomyOpenFiles)
	rig.add(t, dir)
	rig.add(t, sub)

	created := filepath.Join(dir, "d.php")
	testfs.Write(t, created, "x")
	rig.vnodes.fire(t, dir)
	rig.expect(t, fsnotify.Event{Name: created, Op: fsnotify.Create})

	if !slices.Contains(rig.vnodes.names(), created) {
		t.Errorf("created file holds no vnode; watched: %q", rig.vnodes.names())
	}

	replacement := filepath.Join(dir, "a.php.tmp")
	testfs.Write(t, replacement, "saved")

	err := os.Rename(replacement, files[0])
	if err != nil {
		t.Fatalf("rename: %v", err)
	}

	err = os.RemoveAll(sub)
	if err != nil {
		t.Fatalf("remove %s: %v", sub, err)
	}

	rig.vnodes.fire(t, dir)
	rig.expect(t,
		fsnotify.Event{Name: files[0], Op: fsnotify.Remove},
		fsnotify.Event{Name: files[0], Op: fsnotify.Create},
		fsnotify.Event{Name: sub, Op: fsnotify.Remove},
	)

	if slices.Contains(rig.n.WatchList(), sub) || slices.Contains(rig.vnodes.names(), sub) {
		t.Errorf("removed directory %s is still watched: %q", sub, rig.vnodes.names())
	}
}

func TestRemoveUnknownDirectory(t *testing.T) {
	t.Parallel()

	rig := newBudgetRig(t, roomyOpenFiles)

	err := rig.n.Remove(t.TempDir())
	if !errors.Is(err, fsnotify.ErrNonExistentWatch) {
		t.Errorf("Remove(unwatched) = %v, want %v", err, fsnotify.ErrNonExistentWatch)
	}
}

func TestEntryChange(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stat := func(rel, content string) os.FileInfo {
		t.Helper()

		name := filepath.Join(dir, rel)
		testfs.Write(t, name, content)

		info, err := os.Lstat(name)
		if err != nil {
			t.Fatalf("lstat %s: %v", name, err)
		}

		return info
	}

	original := stat("a.php", "x")
	grown := stat("a.php", "xy")
	other := stat("b.php", "xy")
	folder := filepath.Join(dir, "sub")
	testfs.Mkdir(t, folder)

	folderInfo, err := os.Lstat(folder)
	if err != nil {
		t.Fatalf("lstat %s: %v", folder, err)
	}

	stat("sub/inner.php", "x")

	folderLater, err := os.Lstat(folder)
	if err != nil {
		t.Fatalf("lstat %s: %v", folder, err)
	}

	cases := []struct {
		name        string
		before, now os.FileInfo
		want        []fsnotify.Op
	}{
		{name: "absent", before: nil, now: nil, want: nil},
		{name: "created", before: nil, now: original, want: []fsnotify.Op{fsnotify.Create}},
		{name: "removed", before: original, now: nil, want: []fsnotify.Op{fsnotify.Remove}},
		{name: "unchanged", before: original, now: original, want: nil},
		{name: "written", before: original, now: grown, want: []fsnotify.Op{fsnotify.Write}},
		{name: "replaced", before: original, now: other, want: []fsnotify.Op{fsnotify.Remove, fsnotify.Create}},
		{name: "directory entries changed", before: folderInfo, now: folderLater, want: nil},
	}

	for _, test := range cases {
		if got := entryChange(test.before, test.now); !slices.Equal(got, test.want) {
			t.Errorf("%s: entryChange = %v, want %v", test.name, got, test.want)
		}
	}
}

func TestRescanFailureEndsTheBatchesWithItsError(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	app := mkdir(t, root, appDir)
	writeFile(t, root, firstFile)

	parsed, err := parseOptions(appOptions(t, root, testDebounce))
	if err != nil {
		t.Fatalf("parseOptions = %v", err)
	}

	rig := newBudgetRig(t, tightOpenFiles)

	started, err := startWatching(t.Context(), parsed, rig.n)
	if err != nil {
		t.Fatalf("startWatching = %v", err)
	}

	testwait.Receive(t, rig.notices)

	err = os.RemoveAll(app)
	if err != nil {
		t.Fatalf("remove %s: %v", app, err)
	}

	testfs.Write(t, app, "no longer a directory")
	rig.clock.Next(t, rescanInterval).Fire()

	batch, open := testwait.Receive(t, started.out)
	if !open || !errors.Is(batch.Err, syscall.ENOTDIR) {
		t.Fatalf("batch = %+v (open %t), want one carrying the rescan's ENOTDIR", batch, open)
	}

	if _, open = testwait.Receive(t, started.out); open {
		t.Error("batch channel still open after the batch carrying Err")
	}
}
