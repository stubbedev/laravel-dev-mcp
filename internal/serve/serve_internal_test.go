package serve

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/watch"
	"github.com/stubbedev/laraveld/internal/watch/watchtest"
)

const (
	codePath  = "app/Http/Controllers/HomeController.php"
	testWait  = 5 * time.Second
	trueCmd   = "true"
	envChange = ".env"
)

var (
	errReloadFailed = errors.New("reload failed")
	errNoDeadline   = errors.New("reload ran without a deadline")
)

type fakeReload struct {
	runs    [][]string
	reports []error
	err     error
}

func (f *fakeReload) reloader(react func(watch.Kind) Reaction, argv []string) Reloader {
	return Reloader{
		React: react,
		Argv:  argv,
		Run: func(ctx context.Context, argv []string) error {
			if _, ok := ctx.Deadline(); !ok {
				return errNoDeadline
			}

			f.runs = append(f.runs, argv)

			return f.err
		},
		Report: func(_ []string, err error) { f.reports = append(f.reports, err) },
	}
}

func TestOnChange(t *testing.T) {
	t.Parallel()

	options := testOptions()
	cases := []struct {
		name    string
		profile Profile
		paths   []string
		fail    error
		want    supervise.Action
		reloads int
	}{
		{"swoole reloads a code change", octaneProfile(swoole), []string{codePath}, nil, supervise.Ignore, 1},
		{"swoole restarts on .env", octaneProfile(swoole), []string{codePath, envChange}, nil, supervise.Restart, 0},
		{
			"swoole restarts on composer.lock",
			octaneProfile(swoole),
			[]string{laravel.ComposerLockFile},
			nil,
			supervise.Restart,
			0,
		},
		{"a failed reload restarts", octaneProfile(swoole), []string{codePath}, errReloadFailed, supervise.Restart, 1},
		{"frankenphp restarts a code change", octaneProfile(frankenPHP), []string{codePath}, nil, supervise.Restart, 0},
		{"frankenphp restarts on .env", octaneProfile(frankenPHP), []string{envChange}, nil, supervise.Restart, 0},
		{"artisan ignores a code change", artisanProfile(), []string{codePath}, nil, supervise.Ignore, 0},
	}

	for _, test := range cases {
		fake := &fakeReload{runs: nil, reports: nil, err: test.fail}

		var argv []string
		if test.profile.Reload != nil {
			argv = test.profile.Reload(options)
		}

		got := OnChange(fake.reloader(test.profile.OnChange, argv))(t.Context(), watchtest.Batch(test.paths...), nil)
		if got != test.want || len(fake.runs) != test.reloads || len(fake.reports) != test.reloads {
			t.Errorf("%s: action %d after %d reloads (%d reports), want %d after %d",
				test.name, got, len(fake.runs), len(fake.reports), test.want, test.reloads)

			continue
		}

		for run, ran := range fake.runs {
			if !slices.Equal(ran, argv) {
				t.Errorf("%s: reload ran %q, want %q", test.name, ran, argv)
			}

			if !errors.Is(fake.reports[run], test.fail) {
				t.Errorf("%s: reported %v, want %v", test.name, fake.reports[run], test.fail)
			}
		}
	}
}

func TestOnChangeWithoutReloadCommandRestarts(t *testing.T) {
	t.Parallel()

	fake := &fakeReload{runs: nil, reports: nil, err: nil}
	react := func(watch.Kind) Reaction { return Reload }

	got := OnChange(fake.reloader(react, nil))(t.Context(), watchtest.Batch(codePath), nil)
	if got != supervise.Restart || len(fake.runs) != 0 || len(fake.reports) != 1 || fake.reports[0] == nil {
		t.Fatalf("action %d, runs %q, reports %v; want a reported failure and a restart", got, fake.runs, fake.reports)
	}
}

func TestWatchReload(t *testing.T) {
	t.Parallel()

	profile, err := externalReloadProfile(devconfig.Command{"reload-fpm"}).WithOnChange(devconfig.OnChangeNone)
	if err != nil {
		t.Fatal(err)
	}

	fake := &fakeReload{runs: nil, reports: nil, err: errReloadFailed}
	changes := batches(codePath, envChange, laravel.ComposerLockFile)

	err = WatchReload(t.Context(), changes, nil, fake.reloader(profile.OnChange, profile.Reload(testOptions())))
	if !errors.Is(err, errChangesClosed) {
		t.Fatalf("err = %v, want the closed change stream", err)
	}

	if len(fake.runs) != 2 || len(fake.reports) != 2 {
		t.Fatalf("ran %q with reports %v, want two reloads that kept watching after failing", fake.runs, fake.reports)
	}
}

func TestWatchReloadReloadsOnARestartRequest(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	fake := &fakeReload{runs: nil, reports: nil, err: nil}
	restarts := make(chan chan<- struct{})
	finished := make(chan error, 1)

	go func() {
		finished <- WatchReload(ctx, nil, restarts, fake.reloader(codeOr(Reload, Reload), []string{trueCmd}))
	}()

	done := make(chan struct{})
	restarts <- done

	<-done

	cancel()

	err := <-finished
	if err != nil || len(fake.runs) != 1 {
		t.Fatalf("err = %v, runs %q; want one reload", err, fake.runs)
	}
}

func TestWatchReloadStopsOnWatchError(t *testing.T) {
	t.Parallel()

	fake := &fakeReload{runs: nil, reports: nil, err: nil}
	changes := make(chan watch.Batch, 1)

	changes <- watch.Batch{Paths: nil, At: time.Time{}, Err: errReloadFailed}

	err := WatchReload(t.Context(), changes, nil, fake.reloader(codeOr(Reload, Reload), []string{trueCmd}))
	if !errors.Is(err, errReloadFailed) {
		t.Fatalf("err = %v, want the watch error", err)
	}
}

func TestGroupRunner(t *testing.T) {
	t.Parallel()

	var stderr strings.Builder

	run := GroupRunner(procgroup.Start,
		procgroup.Spec{Argv: nil, Dir: t.TempDir(), Env: nil, Stdout: nil, Stderr: &stderr}, time.Second)

	err := run(t.Context(), []string{"sh", "-c", "exit 0"})
	if err != nil {
		t.Fatalf("a successful command: %v", err)
	}

	err = run(t.Context(), []string{"sh", "-c", "echo broken >&2; exit 3"})
	if !errors.Is(err, errReloadExit) || !strings.Contains(err.Error(), "3") {
		t.Fatalf("a failing command: err = %v, want its exit code", err)
	}

	if stderr.String() != "broken\n" {
		t.Fatalf("stderr = %q, want the command's", stderr.String())
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()

	err = run(ctx, []string{"sleep", "300"})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > testWait {
		t.Fatalf("a command past its deadline: err = %v after %v, want the deadline", err, time.Since(start))
	}
}

func batches(paths ...string) <-chan watch.Batch {
	changes := make(chan watch.Batch, len(paths))

	for _, path := range paths {
		changes <- watchtest.Batch(path)
	}

	close(changes)

	return changes
}
