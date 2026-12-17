package serve

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stubbedev/laraveld/internal/procgroup"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/watch"
)

// reloadTimeout bounds one run of a reload command.
const reloadTimeout = 30 * time.Second

var (
	errReloadExit    = errors.New("exited with code")
	errNoReloadArgv  = errors.New("no reload command")
	errChangesClosed = errors.New("serve: change stream closed")
)

// Reloader reloads a running server in place on the changes that ask for it.
type Reloader struct {
	// React is the reaction to a batch of changes of the given kind.
	React func(watch.Kind) Reaction
	// Argv is the reload command; nil when the server has none.
	Argv []string
	// Run runs a command to completion and returns an error unless it
	// succeeded.
	Run func(ctx context.Context, argv []string) error
	// Name names the server in events.
	Name string
	// Now is the time events are stamped with.
	Now func() time.Time
	// Events receives the outcome of every reload: a supervise.Reloaded or
	// supervise.ReloadFailed event with its cause.
	Events func(supervise.Event)
}

// OnChange is the supervise.Process OnChange of a server reloaded by
// reloader: a batch reloader.React answers with Nothing is ignored, Restart
// restarts the group, and Reload runs the reloader, falling back to a restart
// when the reload fails.
func OnChange(reloader Reloader) func(context.Context, watch.Batch, *procgroup.Group) supervise.Action {
	return func(ctx context.Context, batch watch.Batch, _ *procgroup.Group) supervise.Action {
		switch reloader.React(watch.Classify(batch.Paths)) {
		case Nothing:
			return supervise.Ignore
		case Reload:
			if reloader.reload(ctx, supervise.ReasonChange, batch.Paths) != nil {
				return supervise.Restart
			}

			return supervise.Ignore
		case Restart:
			return supervise.Restart
		}

		return supervise.Restart
	}
}

// WatchReload runs the reloader for every batch on changes that
// reloader.React does not answer with Nothing, and for every request on
// restarts, which it closes once the reload ran; for a server serve does not
// run itself. A failed reload is reported and watching goes on. It returns
// nil once ctx ends, and an error when watching fails.
func WatchReload(
	ctx context.Context, changes <-chan watch.Batch, restarts <-chan chan<- struct{}, reloader Reloader,
) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case done := <-restarts:
			_ = reloader.reload(ctx, supervise.ReasonRequest, nil)

			close(done)
		case batch, open := <-changes:
			if !open {
				return closedChanges(ctx)
			}

			err := reloader.onBatch(ctx, batch)
			if err != nil {
				return err
			}
		}
	}
}

func closedChanges(ctx context.Context) error {
	if ctx.Err() == nil {
		return errChangesClosed
	}

	return nil
}

func (r Reloader) onBatch(ctx context.Context, batch watch.Batch) error {
	if batch.Err != nil {
		return fmt.Errorf("serve: watching: %w", batch.Err)
	}

	if r.React(watch.Classify(batch.Paths)) != Nothing {
		_ = r.reload(ctx, supervise.ReasonChange, batch.Paths)
	}

	return nil
}

func (r Reloader) reload(ctx context.Context, reason supervise.Reason, paths []string) error {
	err := r.run(ctx)
	if err != nil {
		failed := supervise.NewEvent(r.Now(), supervise.ReloadFailed, r.Name).Because(reason, paths)
		failed.ReloadError = err.Error()
		r.Events(failed)

		return err
	}

	r.Events(supervise.NewEvent(r.Now(), supervise.Reloaded, r.Name).Because(reason, paths))

	return nil
}

func (r Reloader) run(ctx context.Context) error {
	if r.Argv == nil {
		return errNoReloadArgv
	}

	ctx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()

	err := r.Run(ctx, r.Argv)
	if err != nil {
		return fmt.Errorf("reload with a %s limit: %w", reloadTimeout, err)
	}

	return nil
}

// GroupRunner returns a Reloader.Run that starts argv with start, as its own
// process group with spec's directory, environment and output. When ctx ends
// first it stops the group, waiting grace after SIGTERM, and returns ctx's
// error.
func GroupRunner(
	start func(procgroup.Spec) (*procgroup.Group, error), spec procgroup.Spec, grace time.Duration,
) func(context.Context, []string) error {
	return func(ctx context.Context, argv []string) error {
		spec.Argv = argv

		group, err := start(spec)
		if err != nil {
			return fmt.Errorf("run %q: %w", argv, err)
		}

		select {
		case <-group.Done():
		case <-ctx.Done():
			return errors.Join(fmt.Errorf("run %q: %w", argv, ctx.Err()),
				group.Stop(context.WithoutCancel(ctx), grace))
		}

		err = group.Stop(ctx, 0)
		if err != nil {
			return fmt.Errorf("stop what %q left running: %w", argv, err)
		}

		if code := group.ExitCode(); code != 0 {
			return fmt.Errorf("%q %w %d", argv, errReloadExit, code)
		}

		return group.Err()
	}
}
