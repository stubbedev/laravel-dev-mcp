package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
)

func TestLaravelDefaultsRules(t *testing.T) {
	t.Parallel()

	parsed, err := parseRules(LaravelDefaults.Include, LaravelDefaults.Exclude)
	if err != nil {
		t.Fatalf("parseRules(LaravelDefaults) = %v", err)
	}

	reported := map[string]bool{
		"app/Models/User.php":               true,
		"appx/file.php":                     false,
		"bootstrap/app.php":                 true,
		"bootstrap/cache/packages.php":      false,
		"config/app.php":                    true,
		"resources/views/welcome.blade.php": true,
		"resources/js/app.js":               false,
		"storage/logs/laravel.log":          false,
		"vendor/autoload.php":               false,
		"node_modules/x/index.js":           false,
		laravel.DotEnv:                      true,
		laravel.ComposerLockFile:            true,
		"composer.json":                     false,
		"app/debug.log":                     false,
		"app/.User.php.swp":                 false,
		"app/User.php~":                     false,
	}
	for rel, want := range reported {
		if got := parsed.reported(rel); got != want {
			t.Errorf("reported(%q) = %t, want %t", rel, got, want)
		}
	}

	watched := map[string]bool{
		".":               true,
		appDir:            true,
		"app/Models":      true,
		"resources":       true,
		viewsDir:          true,
		"resources/js":    false,
		"bootstrap/cache": false,
		"vendor":          false,
		"storage":         false,
		".git":            false,
	}
	for rel, want := range watched {
		if got := parsed.watchedDir(rel); got != want {
			t.Errorf("watchedDir(%q) = %t, want %t", rel, got, want)
		}
	}
}

func TestStartRejectsInvalidOptions(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	file := writeFile(t, root, "file")
	include := func(paths ...string) Options {
		return Options{Root: root, Include: paths, Exclude: nil, Debounce: 0}
	}

	cases := []struct {
		name string
		opts Options
		want error
	}{
		{name: "no root", opts: appOptions(t, "", 0), want: errNoRoot},
		{name: "missing root", opts: appOptions(t, filepath.Join(root, "missing"), 0), want: fs.ErrNotExist},
		{name: "root is a file", opts: appOptions(t, file, 0), want: errRootNotDir},
		{name: "no include", opts: include(), want: errNoInclude},
		{name: "empty include", opts: include(""), want: errEmptyPath},
		{name: "absolute include", opts: include("/app"), want: errAbsolutePath},
		{name: "root include", opts: include("."), want: errOutsideRoot},
		{name: "escaping include", opts: include("../app"), want: errOutsideRoot},
		{name: "bare star", opts: appOptions(t, root, 0, "*"), want: errSuffixPattern},
		{name: "star path", opts: appOptions(t, root, 0, "*a/b"), want: errSuffixPattern},
		{name: "negative debounce", opts: appOptions(t, root, -time.Second), want: errNegativeDebounce},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			_, err := Start(t.Context(), test.opts)
			if !errors.Is(err, test.want) {
				t.Errorf("Start(%+v) = %v, want %v", test.opts, err, test.want)
			}
		})
	}
}

func TestWatchErrorNamesTheLimit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		cause error
		hint  string
	}{
		{cause: syscall.ENOSPC, hint: "fs.inotify.max_user_watches"},
		{cause: syscall.EMFILE, hint: "ulimit -n"},
		{cause: errQueueOverflow, hint: "fs.inotify.max_queued_events"},
	}

	for _, limit := range cases {
		err := watchError("add watch on", "/app", fmt.Errorf("inotify_add_watch: %w", limit.cause))
		if !errors.Is(err, limit.cause) {
			t.Errorf("watchError(%v) = %v, does not wrap the cause", limit.cause, err)
		}

		if !strings.Contains(err.Error(), limit.hint) || !strings.Contains(err.Error(), "/app") {
			t.Errorf("watchError(%v) = %q, want it to name %q and the path", limit.cause, err, limit.hint)
		}
	}
}

func TestBatchMerge(t *testing.T) {
	t.Parallel()

	first := Batch{Paths: []string{"a", "c"}, Err: nil}
	second := Batch{Paths: []string{"b", "c"}, Err: errWatchFailed}

	got := first.merge(second)
	if want := []string{"a", "b", "c"}; !slices.Equal(got.Paths, want) {
		t.Errorf("merge paths = %q, want %q", got.Paths, want)
	}

	if !errors.Is(got.Err, second.Err) {
		t.Errorf("merge Err = %v, want %v", got.Err, second.Err)
	}
}

func TestAffectedNamesTheReportedPathsBelowADirectory(t *testing.T) {
	t.Parallel()

	parsed, err := parseRules([]string{appDir, viewsDir, laravel.DotEnv}, []string{"app/cache"})
	if err != nil {
		t.Fatalf("parseRules = %v", err)
	}

	cases := []struct {
		rel  string
		want []string
	}{
		{rel: rootRel, want: []string{appDir, viewsDir, laravel.DotEnv}},
		{rel: "resources", want: []string{viewsDir}},
		{rel: "app/Http", want: []string{"app/Http"}},
		{rel: "app/cache", want: []string{}},
		{rel: "public", want: []string{}},
	}

	for _, test := range cases {
		if got := parsed.affected(test.rel); !slices.Equal(got, test.want) {
			t.Errorf("affected(%q) = %q, want %q", test.rel, got, test.want)
		}
	}
}
