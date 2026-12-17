// Package watch reports changes below an app root as debounced batches,
// watching included directories recursively through the platform's native
// notification API (inotify, kqueue).
package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/stubbedev/laraveld/internal/laravel"
)

const defaultDebounce = 150 * time.Millisecond

var (
	errEventsClosed     = errors.New("watch: event stream closed")
	errNegativeDebounce = errors.New("watch: negative debounce")
	errNoNotify         = errors.New("watch: no notice receiver")
	errNoRoot           = errors.New("watch: no root")
	errRootNotDir       = errors.New("watch: root is not a directory")
)

// Options selects what Start watches.
type Options struct {
	// Root is the app root that Include and Exclude are relative to.
	Root string
	// Include lists paths relative to Root; directories are watched
	// recursively. A path that does not exist yet is picked up once it appears.
	Include []string
	// Exclude lists path prefixes relative to Root and "*suffix" patterns such
	// as "*.log". An excluded directory holds no watch.
	Exclude []string
	// Debounce is the quiet period that ends a batch; zero means 150ms.
	Debounce time.Duration
	// Notify receives a Notice once when watching goes over its descriptor
	// budget and falls back to rescanning directories. It is required.
	Notify func(Notice)
}

// LaravelDefaults holds the include and exclude lists for a Laravel app; set
// Root and Notify before passing it to Start.
//
//nolint:gochecknoglobals // the one shared definition of the Laravel watch set, shown in help
var LaravelDefaults = Options{
	Root: "",
	Include: []string{
		"app",
		"bootstrap",
		"config",
		"database",
		"lang",
		"resources/views",
		"routes",
		laravel.ComposerLockFile,
		laravel.DotEnv,
	},
	Exclude: []string{
		"bootstrap/cache", "storage", "vendor", "node_modules", "public", ".git", "*.log", "*.swp", "*~",
	},
	Debounce: defaultDebounce,
	Notify:   nil,
}

// Batch is the set of paths that changed until Debounce passed without
// another change.
type Batch struct {
	// Paths are relative to Root, slash separated, sorted and deduplicated.
	Paths []string
	// Err is set on the last batch when watching failed; the channel is
	// closed after it.
	Err error
}

func (batch Batch) merge(next Batch) Batch {
	paths := slices.Concat(batch.Paths, next.Paths)
	slices.Sort(paths)

	return Batch{Paths: slices.Compact(paths), Err: next.Err}
}

type settings struct {
	root     string
	rules    rules
	debounce time.Duration
}

type watcher struct {
	settings

	fs   notifier
	dirs map[string]struct{}
	out  chan Batch
}

// pending collects the paths changed since the last batch and times the
// quiet period that closes it.
type pending struct {
	paths map[string]struct{}
	delay time.Duration
	timer *time.Timer
	fire  <-chan time.Time
}

// Start watches opts.Root until ctx is done and sends a Batch for every burst
// of changes. A batch the consumer has not received yet absorbs later
// changes, so no change is lost while the consumer is busy. The channel is
// closed when ctx is done or after a batch carrying Err.
func Start(ctx context.Context, opts Options) (<-chan Batch, error) {
	started, err := newWatcher(ctx, opts)
	if err != nil {
		return nil, err
	}

	return started.out, nil
}

func newWatcher(ctx context.Context, opts Options) (*watcher, error) {
	parsed, err := parseOptions(opts)
	if err != nil {
		return nil, err
	}

	notices, err := newNotifier(opts.Notify)
	if err != nil {
		return nil, watchError("start watching", parsed.root, err)
	}

	return startWatching(ctx, parsed, notices)
}

func parseOptions(opts Options) (settings, error) {
	parsed, err := parseRules(opts.Include, opts.Exclude)
	if err != nil {
		return settings{}, err
	}

	debounce, err := debounceOf(opts.Debounce)
	if err != nil {
		return settings{}, err
	}

	root, err := rootOf(opts.Root)
	if err != nil {
		return settings{}, err
	}

	if opts.Notify == nil {
		return settings{}, errNoNotify
	}

	return settings{root: root, rules: parsed, debounce: debounce}, nil
}

func startWatching(ctx context.Context, parsed settings, notices notifier) (*watcher, error) {
	started := &watcher{
		settings: parsed,
		fs:       notices,
		dirs:     make(map[string]struct{}),
		out:      make(chan Batch, 1),
	}

	_, err := started.watchTree(parsed.root)
	if err != nil {
		return nil, errors.Join(err, notices.Close())
	}

	go started.run(ctx)

	return started, nil
}

func debounceOf(debounce time.Duration) (time.Duration, error) {
	switch {
	case debounce < 0:
		return 0, fmt.Errorf("%w: %s", errNegativeDebounce, debounce)
	case debounce == 0:
		return defaultDebounce, nil
	default:
		return debounce, nil
	}
}

func rootOf(root string) (string, error) {
	if root == "" {
		return "", errNoRoot
	}

	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("watch: resolve root %q: %w", root, err)
	}

	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("watch: root: %w", err)
	}

	if !info.IsDir() {
		return "", fmt.Errorf("%w: %s", errRootNotDir, abs)
	}

	return abs, nil
}

func (w *watcher) run(ctx context.Context) {
	defer close(w.out)

	paths, err := w.watchEvents(ctx)

	err = errors.Join(err, w.fs.Close())
	if err != nil {
		deliver(w.out, Batch{Paths: paths, Err: err})
	}
}

func (w *watcher) watchEvents(ctx context.Context) ([]string, error) {
	changed := newPending(w.debounce)
	defer changed.stop()

	for {
		select {
		case <-ctx.Done():
			return nil, nil
		case event, ok := <-w.fs.Events():
			if !ok {
				return changed.sorted(), errEventsClosed
			}

			paths, err := w.handle(event)
			if err != nil {
				return changed.sorted(), err
			}

			changed.add(paths)
		case err, ok := <-w.fs.Errors():
			if !ok {
				return changed.sorted(), errEventsClosed
			}

			return changed.sorted(), watchError("read events for", w.root, err)
		case <-changed.fire:
			deliver(w.out, changed.take())
		}
	}
}

func newPending(delay time.Duration) *pending {
	return &pending{paths: make(map[string]struct{}), delay: delay, timer: nil, fire: nil}
}

func (p *pending) add(paths []string) {
	if len(paths) == 0 {
		return
	}

	for _, changed := range paths {
		p.paths[changed] = struct{}{}
	}

	if p.timer == nil {
		p.timer = time.NewTimer(p.delay)
		p.fire = p.timer.C

		return
	}

	p.timer.Reset(p.delay)
}

func (p *pending) sorted() []string {
	return slices.Sorted(maps.Keys(p.paths))
}

func (p *pending) take() Batch {
	batch := Batch{Paths: p.sorted(), Err: nil}
	clear(p.paths)
	p.timer, p.fire = nil, nil

	return batch
}

func (p *pending) stop() {
	if p.timer != nil {
		p.timer.Stop()
	}
}

func deliver(out chan Batch, batch Batch) {
	select {
	case out <- batch:
		return
	default:
	}

	select {
	case prev := <-out:
		batch = prev.merge(batch)
	default:
	}

	out <- batch
}

func (w *watcher) handle(event fsnotify.Event) ([]string, error) {
	if event.Op == fsnotify.Chmod {
		return nil, nil
	}

	rel, err := w.rel(event.Name)
	if err != nil {
		return nil, err
	}

	var paths []string
	if w.rules.reported(rel) {
		paths = append(paths, rel)
	}

	err = w.forget(event)
	if err != nil {
		return nil, err
	}

	if !event.Has(fsnotify.Create) || !w.rules.watchedDir(rel) {
		return paths, nil
	}

	found, err := w.watchCreated(event.Name)
	if err != nil {
		return nil, err
	}

	return append(paths, found...), nil
}

func (w *watcher) forget(event fsnotify.Event) error {
	switch {
	case event.Has(fsnotify.Rename):
		return w.unwatch(event.Name)
	case event.Has(fsnotify.Remove):
		w.untrack(event.Name)
	default:
	}

	return nil
}

func (w *watcher) watchCreated(name string) ([]string, error) {
	info, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("watch: inspect created %s: %w", name, err)
	}

	if !info.IsDir() {
		return nil, nil
	}

	return w.watchTree(name)
}

func (w *watcher) rel(name string) (string, error) {
	rel, err := filepath.Rel(w.root, name)
	if err != nil {
		return "", fmt.Errorf("watch: relate %s to root %s: %w", name, w.root, err)
	}

	return filepath.ToSlash(rel), nil
}

func (w *watcher) watchTree(dir string) ([]string, error) {
	var found []string

	err := filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("watch: scan %s: %w", name, err)
		}

		rel, err := w.rel(name)
		if err != nil {
			return err
		}

		if entry.IsDir() {
			if !w.rules.watchedDir(rel) {
				return filepath.SkipDir
			}

			err = w.add(name)
			if err != nil {
				return err
			}
		}

		if name != dir && w.rules.reported(rel) {
			found = append(found, rel)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("watch: walk %s: %w", dir, err)
	}

	return found, nil
}

func (w *watcher) add(dir string) error {
	err := w.fs.Add(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return watchError("add watch on", dir, err)
	}

	w.dirs[dir] = struct{}{}

	return nil
}

func (w *watcher) untrack(name string) []string {
	if _, ok := w.dirs[name]; !ok {
		return nil
	}

	prefix := name + string(filepath.Separator)

	var gone []string

	for dir := range w.dirs {
		if dir == name || strings.HasPrefix(dir, prefix) {
			gone = append(gone, dir)
		}
	}

	for _, dir := range gone {
		delete(w.dirs, dir)
	}

	return gone
}

func (w *watcher) unwatch(name string) error {
	for _, dir := range w.untrack(name) {
		err := w.fs.Remove(dir)
		if err != nil && !errors.Is(err, fsnotify.ErrNonExistentWatch) {
			return watchError("remove watch on", dir, err)
		}
	}

	return nil
}
