package serve

import (
	"context"
	"errors"
	"reflect"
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
	codePath   = "app/Http/Controllers/HomeController.php"
	testWait   = 5 * time.Second
	trueCmd    = "true"
	envChange  = ".env"
	serverName = "serve"
)

//nolint:gochecknoglobals // a fixed time; Go has no time constants
var reloadedAt = time.Date(2026, time.December, 17, 12, 0, 0, 0, time.UTC)

var (
	errReloadFailed = errors.New("reload failed")
	errNoDeadline   = errors.New("reload ran without a deadline")
)

type fakeReload struct {
	runs   [][]string
	events []supervise.Event
	err    error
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
		Name:   serverName,
		Now:    func() time.Time { return reloadedAt },
		Events: func(event supervise.Event) { f.events = append(f.events, event) },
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
		fake := &fakeReload{runs: nil, events: nil, err: test.fail}

		var argv []string
		if test.profile.Reload != nil {
			argv = test.profile.Reload(options)
		}

		got := OnChange(fake.reloader(test.profile.OnChange, argv))(t.Context(), watchtest.Batch(test.paths...), nil)
		if got != test.want || len(fake.runs) != test.reloads || len(fake.events) != test.reloads {
			t.Errorf("%s: action %d after %d reloads (%d events), want %d after %d",
				test.name, got, len(fake.runs), len(fake.events), test.want, test.reloads)

			continue
		}

		for run, ran := range fake.runs {
			if !slices.Equal(ran, argv) {
				t.Errorf("%s: reload ran %q, want %q", test.name, ran, argv)
			}

			if want := reloadEvent(test.paths, test.fail); !reflect.DeepEqual(fake.events[run], want) {
				t.Errorf("%s: event %+v, want %+v", test.name, fake.events[run], want)
			}
		}
	}
}

func TestOnChangeWithoutReloadCommandRestarts(t *testing.T) {
	t.Parallel()

	fake := &fakeReload{runs: nil, events: nil, err: nil}
	react := func(watch.Kind) Reaction { return Reload }

	got := OnChange(fake.reloader(react, nil))(t.Context(), watchtest.Batch(codePath), nil)
	if got != supervise.Restart || len(fake.runs) != 0 || len(fake.events) != 1 ||
		fake.events[0].Kind != supervise.ReloadFailed {
		t.Fatalf("action %d, runs %q, events %+v; want a failed reload and a restart", got, fake.runs, fake.events)
	}
}

func TestWatchReload(t *testing.T) {
	t.Parallel()

	profile, err := externalReloadProfile(devconfig.Command{"reload-fpm"}).WithOnChange(devconfig.OnChangeNone)
	if err != nil {
		t.Fatal(err)
	}

	fake := &fakeReload{runs: nil, events: nil, err: errReloadFailed}
	changes := batches(codePath, envChange, laravel.ComposerLockFile)

	err = WatchReload(t.Context(), changes, nil, fake.reloader(profile.OnChange, profile.Reload(testOptions())))
	if err != nil {
		t.Fatalf("err = %v, want nil once the change stream ends", err)
	}

	if len(fake.runs) != 2 || len(fake.events) != 2 {
		t.Fatalf("ran %q with events %+v, want two reloads that kept watching after failing", fake.runs, fake.events)
	}
}

func TestWatchReloadEndsWithoutErrorWhenTheStreamEndsBeforeItsContext(t *testing.T) {
	t.Parallel()

	changes := make(chan watch.Batch)
	close(changes)

	fake := &fakeReload{runs: nil, events: nil, err: nil}

	err := WatchReload(t.Context(), changes, nil, fake.reloader(codeOr(Reload, Reload), []string{trueCmd}))
	if err != nil || len(fake.runs) != 0 {
		t.Fatalf("err = %v, runs %q; want nil and no reload when watching ends while ctx lasts", err, fake.runs)
	}
}

func TestWatchReloadReloadsOnARestartRequest(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	fake := &fakeReload{runs: nil, events: nil, err: nil}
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
	if err != nil || len(fake.runs) != 1 || len(fake.events) != 1 || fake.events[0].Reason != supervise.ReasonRequest {
		t.Fatalf("err = %v, runs %q, events %+v; want one reload on request", err, fake.runs, fake.events)
	}
}

func TestWatchReloadStopsOnWatchError(t *testing.T) {
	t.Parallel()

	fake := &fakeReload{runs: nil, events: nil, err: nil}
	changes := make(chan watch.Batch, 1)

	changes <- watch.Batch{Paths: nil, Err: errReloadFailed}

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

func reloadEvent(paths []string, err error) supervise.Event {
	if err == nil {
		return supervise.NewEvent(reloadedAt, supervise.Reloaded, serverName).Because(supervise.ReasonChange, paths)
	}

	failed := supervise.NewEvent(reloadedAt, supervise.ReloadFailed, serverName).
		Because(supervise.ReasonChange, paths)
	failed.ReloadError = "reload with a " + reloadTimeout.String() + " limit: " + err.Error()

	return failed
}

func batches(paths ...string) <-chan watch.Batch {
	changes := make(chan watch.Batch, len(paths))

	for _, path := range paths {
		changes <- watchtest.Batch(path)
	}

	close(changes)

	return changes
}
