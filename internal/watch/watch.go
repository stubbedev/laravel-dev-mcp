// Package watch reports changes below an app root as debounced batches,
// watching included directories recursively through the platform's native
// notification API: one inotify watch per directory on Linux, one FSEvents
// stream for the whole root on macOS.
package watch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
)

const defaultDebounce = 150 * time.Millisecond

var (
	errEventsClosed     = errors.New("watch: event stream closed")
	errNegativeDebounce = errors.New("watch: negative debounce")
	errNoRoot           = errors.New("watch: no root")
	errRootNotDir       = errors.New("watch: root is not a directory")
)

// Options selects what Start watches.
type Options struct {
	// Root is the app root that Include and Exclude are relative to.
	Root string `json:"root"`
	// Include lists paths relative to Root; directories are watched
	// recursively. A path that does not exist yet is picked up once it appears.
	Include []string `json:"include"`
	// Exclude lists path prefixes relative to Root and "*suffix" patterns such
	// as "*.log". An excluded directory holds no watch.
	Exclude []string `json:"exclude"`
	// Debounce is the quiet period that ends a batch; zero means 150ms.
	Debounce time.Duration `json:"debounce"`
}

// LaravelDefaults holds the include and exclude lists for a Laravel app; set
// Root before passing it to Start.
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

// source reports the changes below the root through the platform's
// notification API.
type source interface {
	// Changes delivers the changed paths the rules report, relative to the
	// root and slash separated. It is closed once the source fails or is
	// closed.
	Changes() <-chan []string
	// Err is why Changes closed: nil after Close.
	Err() error
	Close() error
}

type watcher struct {
	settings

	source source
	out    chan Batch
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
// closed when ctx is done or after a batch carrying Err. Every directory is
// watched once Start returns.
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

	changes, err := openSource(parsed)
	if err != nil {
		return nil, err
	}

	started := &watcher{settings: parsed, source: changes, out: make(chan Batch, 1)}

	go started.run(ctx)

	return started, nil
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

	return settings{root: root, rules: parsed, debounce: debounce}, nil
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

	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("watch: root: %w", err)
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

	err = errors.Join(err, w.source.Close())
	if err != nil {
		Deliver(w.out, Batch{Paths: paths, Err: err})
	}
}

func (w *watcher) watchEvents(ctx context.Context) ([]string, error) {
	changed := newPending(w.debounce)
	defer changed.stop()

	for {
		select {
		case <-ctx.Done():
			return nil, nil
		case paths, ok := <-w.source.Changes():
			if !ok {
				return changed.sorted(), cmp.Or(w.source.Err(), errEventsClosed)
			}

			changed.add(paths)
		case <-changed.fire:
			Deliver(w.out, changed.take())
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

// Deliver sends batch on out, a channel of capacity one with this caller as
// its only sender, without waiting: a batch the receiver has not taken yet
// absorbs it.
func Deliver(out chan Batch, batch Batch) {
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

func (s settings) rel(name string) (string, error) {
	rel, err := filepath.Rel(s.root, name)
	if err != nil {
		return "", fmt.Errorf("watch: relate %s to root %s: %w", name, s.root, err)
	}

	return filepath.ToSlash(rel), nil
}
