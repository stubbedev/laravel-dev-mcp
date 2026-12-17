package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/stubbedev/laraveld/internal/clock"
)

const (
	rescanInterval = time.Second
	budgetDivisor  = 2
)

var errWoken = errors.New("watch: vnode reader woken to stop")

type vnode int

type vnodes interface {
	watch(name string) (vnode, error)
	unwatch(id vnode) error
	read() ([]vnode, error)
	wake() error
	close() error
}

// Notice says that watching went over its descriptor budget, and how it
// notices changes to the files it no longer watches one by one.
type Notice struct {
	// OpenFiles is the soft open-file limit the budget is half of.
	OpenFiles uint64
	// Budget is how many descriptors watching may hold.
	Budget int
	// Interval is how often directories with unwatched files are rescanned.
	Interval time.Duration
}

func (n Notice) String() string {
	return fmt.Sprintf("watch: over the budget of %d descriptors (half the open-file limit of %d); "+
		"changes to the files beyond it are noticed by rescanning their directories every %s "+
		"(raise ulimit -n to watch every file instantly)", n.Budget, n.OpenFiles, n.Interval)
}

type vnodeTarget struct {
	dir  string
	name string
}

type watchedDir struct {
	vnode   vnode
	entries map[string]fs.FileInfo
	files   map[string]vnode
}

func (d *watchedDir) unwatchedFiles() bool {
	for name, info := range d.entries {
		if _, watched := d.files[name]; !watched && !info.IsDir() {
			return true
		}
	}

	return false
}

type budgetNotifierConfig struct {
	vnodes    vnodes
	openFiles uint64
	clock     clock.Clock
	notify    func(Notice)
}

type budgetNotifier struct {
	vnodes  vnodes
	clock   clock.Clock
	notify  func(Notice)
	notice  Notice
	events  chan fsnotify.Event
	errors  chan error
	done    chan struct{}
	running sync.WaitGroup
	closing sync.Once
	closed  error

	mu       sync.Mutex
	dirs     map[string]*watchedDir
	targets  map[vnode]vnodeTarget
	notified bool
}

func descriptorBudget(openFiles uint64) int {
	return int(min(openFiles/budgetDivisor, math.MaxInt))
}

func newBudgetNotifier(config budgetNotifierConfig) *budgetNotifier {
	created := &budgetNotifier{
		vnodes: config.vnodes,
		clock:  config.clock,
		notify: config.notify,
		notice: Notice{
			OpenFiles: config.openFiles,
			Budget:    descriptorBudget(config.openFiles),
			Interval:  rescanInterval,
		},
		events:   make(chan fsnotify.Event),
		errors:   make(chan error),
		done:     make(chan struct{}),
		running:  sync.WaitGroup{},
		closing:  sync.Once{},
		closed:   nil,
		mu:       sync.Mutex{},
		dirs:     make(map[string]*watchedDir),
		targets:  make(map[vnode]vnodeTarget),
		notified: false,
	}

	created.running.Go(created.readVnodes)
	created.running.Go(created.rescanUnwatched)

	return created
}

func (n *budgetNotifier) Events() <-chan fsnotify.Event { return n.events }

func (n *budgetNotifier) Errors() <-chan error { return n.errors }

func (n *budgetNotifier) WatchList() []string {
	n.mu.Lock()
	defer n.mu.Unlock()

	return slices.Sorted(maps.Keys(n.dirs))
}

func (n *budgetNotifier) Add(dir string) error {
	entries, err := scanDir(dir)
	if err != nil {
		return err
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	if _, watched := n.dirs[dir]; watched {
		return nil
	}

	err = n.makeRoomForDir()
	if err != nil {
		return err
	}

	node, err := n.vnodes.watch(dir)
	if err != nil {
		return err
	}

	watched := &watchedDir{vnode: node, entries: entries, files: make(map[string]vnode)}
	n.dirs[dir] = watched
	n.targets[node] = vnodeTarget{dir: dir, name: ""}

	for _, name := range slices.Sorted(maps.Keys(entries)) {
		err = n.watchFile(dir, watched, name)
		if err != nil {
			return err
		}
	}

	return nil
}

func (n *budgetNotifier) Remove(dir string) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	watched, ok := n.dirs[dir]
	if !ok {
		return fmt.Errorf("%w: %s", fsnotify.ErrNonExistentWatch, dir)
	}

	return n.drop(dir, watched)
}

func (n *budgetNotifier) Close() error {
	n.closing.Do(func() { n.closed = n.stop() })

	return n.closed
}

func (n *budgetNotifier) stop() error {
	close(n.done)

	err := n.vnodes.wake()

	n.running.Wait()

	n.mu.Lock()
	for dir, watched := range n.dirs {
		err = errors.Join(err, n.drop(dir, watched))
	}
	n.mu.Unlock()

	close(n.events)
	close(n.errors)

	return errors.Join(err, n.vnodes.close())
}

func (n *budgetNotifier) drop(dir string, watched *watchedDir) error {
	delete(n.dirs, dir)
	delete(n.targets, watched.vnode)

	err := n.vnodes.unwatch(watched.vnode)

	for _, node := range watched.files {
		delete(n.targets, node)
		err = errors.Join(err, n.vnodes.unwatch(node))
	}

	return err
}

func (n *budgetNotifier) dropTree(dir string) error {
	var err error

	prefix := dir + string(filepath.Separator)

	for name, watched := range n.dirs {
		if name == dir || strings.HasPrefix(name, prefix) {
			err = errors.Join(err, n.drop(name, watched))
		}
	}

	return err
}

func (n *budgetNotifier) watchFile(dir string, watched *watchedDir, name string) error {
	if watched.entries[name].IsDir() {
		return nil
	}

	if _, ok := watched.files[name]; ok {
		return nil
	}

	if len(n.targets) >= n.notice.Budget {
		n.overBudget()

		return nil
	}

	node, err := n.vnodes.watch(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return nil
	}

	if err != nil {
		return err
	}

	watched.files[name] = node
	n.targets[node] = vnodeTarget{dir: dir, name: name}

	return nil
}

func (n *budgetNotifier) unwatchFile(watched *watchedDir, name string) error {
	node, ok := watched.files[name]
	if !ok {
		return nil
	}

	delete(watched.files, name)
	delete(n.targets, node)

	return n.vnodes.unwatch(node)
}

func (n *budgetNotifier) makeRoomForDir() error {
	if len(n.targets) < n.notice.Budget {
		return nil
	}

	n.overBudget()

	var (
		evictDir string
		evicted  *watchedDir
	)

	for dir, watched := range n.dirs {
		if len(watched.files) > 0 && dir > evictDir {
			evictDir, evicted = dir, watched
		}
	}

	if evicted == nil {
		return nil
	}

	return n.unwatchFile(evicted, slices.Max(slices.Collect(maps.Keys(evicted.files))))
}

func (n *budgetNotifier) overBudget() {
	if n.notified {
		return
	}

	n.notified = true
	n.notify(n.notice)
}

func (n *budgetNotifier) readVnodes() {
	for {
		fired, err := n.vnodes.read()
		if errors.Is(err, errWoken) {
			return
		}

		if err != nil {
			n.fail(err)

			return
		}

		for _, node := range fired {
			if !n.refreshTarget(node) {
				return
			}
		}
	}
}

func (n *budgetNotifier) rescanUnwatched() {
	for {
		fire, stop := n.clock.Timer(rescanInterval)

		select {
		case <-n.done:
			stop()

			return
		case <-fire:
		}

		for _, dir := range n.rescanned() {
			if !n.refreshDir(dir) {
				return
			}
		}
	}
}

func (n *budgetNotifier) rescanned() []string {
	n.mu.Lock()
	defer n.mu.Unlock()

	var dirs []string

	for dir, watched := range n.dirs {
		if watched.unwatchedFiles() {
			dirs = append(dirs, dir)
		}
	}

	slices.Sort(dirs)

	return dirs
}

func (n *budgetNotifier) refreshTarget(node vnode) bool {
	n.mu.Lock()
	target, ok := n.targets[node]
	n.mu.Unlock()

	switch {
	case !ok:
		return true
	case target.name == "":
		return n.refreshDir(target.dir)
	default:
		return n.refreshFile(target)
	}
}

func (n *budgetNotifier) refreshDir(dir string) bool {
	n.mu.Lock()
	events, err := n.rescan(dir)
	n.mu.Unlock()

	if err != nil {
		n.fail(err)

		return false
	}

	return n.send(events)
}

func (n *budgetNotifier) rescan(dir string) ([]fsnotify.Event, error) {
	watched, ok := n.dirs[dir]
	if !ok {
		return nil, nil
	}

	entries, err := scanDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	names := slices.Concat(slices.Collect(maps.Keys(watched.entries)), slices.Collect(maps.Keys(entries)))
	slices.Sort(names)

	var events []fsnotify.Event

	for _, name := range slices.Compact(names) {
		changed, err := n.update(dir, watched, name, entries[name])
		if err != nil {
			return nil, err
		}

		events = append(events, changed...)
	}

	return events, nil
}

func (n *budgetNotifier) refreshFile(target vnodeTarget) bool {
	n.mu.Lock()
	events, err := n.restat(target)
	n.mu.Unlock()

	if err != nil {
		n.fail(err)

		return false
	}

	return n.send(events)
}

func (n *budgetNotifier) restat(target vnodeTarget) ([]fsnotify.Event, error) {
	watched, ok := n.dirs[target.dir]
	if !ok {
		return nil, nil
	}

	name := filepath.Join(target.dir, target.name)

	info, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		info, err = nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("watch: inspect %s: %w", name, err)
	}

	events, err := n.update(target.dir, watched, target.name, info)
	if err != nil || len(events) > 0 || info == nil {
		return events, err
	}

	return []fsnotify.Event{{Name: name, Op: fsnotify.Write}}, nil
}

func (n *budgetNotifier) update(
	dir string,
	watched *watchedDir,
	name string,
	now fs.FileInfo,
) ([]fsnotify.Event, error) {
	ops := entryChange(watched.entries[name], now)
	path := filepath.Join(dir, name)

	if slices.Contains(ops, fsnotify.Remove) {
		err := errors.Join(n.unwatchFile(watched, name), n.dropTree(path))
		if err != nil {
			return nil, err
		}
	}

	if now == nil {
		delete(watched.entries, name)
	} else {
		watched.entries[name] = now

		err := n.watchFile(dir, watched, name)
		if err != nil {
			return nil, err
		}
	}

	events := make([]fsnotify.Event, 0, len(ops))
	for _, op := range ops {
		events = append(events, fsnotify.Event{Name: path, Op: op})
	}

	return events, nil
}

func (n *budgetNotifier) send(events []fsnotify.Event) bool {
	for _, event := range events {
		select {
		case n.events <- event:
		case <-n.done:
			return false
		}
	}

	return true
}

func (n *budgetNotifier) fail(err error) {
	select {
	case n.errors <- err:
	case <-n.done:
	}
}

func scanDir(dir string) (map[string]fs.FileInfo, error) {
	listed, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("watch: list %s: %w", dir, err)
	}

	entries := make(map[string]fs.FileInfo, len(listed))

	for _, entry := range listed {
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("watch: inspect %s: %w", filepath.Join(dir, entry.Name()), err)
		}

		entries[entry.Name()] = info
	}

	return entries, nil
}

func entryChange(before, now fs.FileInfo) []fsnotify.Op {
	switch {
	case before == nil && now == nil:
		return nil
	case before == nil:
		return []fsnotify.Op{fsnotify.Create}
	case now == nil:
		return []fsnotify.Op{fsnotify.Remove}
	default:
		return presentEntryChange(before, now)
	}
}

func presentEntryChange(before, now fs.FileInfo) []fsnotify.Op {
	switch {
	case !os.SameFile(before, now) || before.Mode().Type() != now.Mode().Type():
		return []fsnotify.Op{fsnotify.Remove, fsnotify.Create}
	case now.IsDir():
		return nil
	case before.Size() != now.Size() || !before.ModTime().Equal(now.ModTime()):
		return []fsnotify.Op{fsnotify.Write}
	default:
		return nil
	}
}
