package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/stubbedev/laraveld/internal/lazy"
	"github.com/stubbedev/laraveld/internal/queue"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/version"
)

const restartTimeout = time.Minute

var errUnknownOp = errors.New("unknown operation")

type devOwner struct {
	root    string
	command string
	parts   []rundir.Part
}

type devSession struct {
	session  *rundir.Session
	restarts chan stack.Restart
}

type partChange struct {
	name  string
	apply func(rundir.Part) rundir.Part
}

type appRuntime struct {
	root string
	dir  string
}

func runtimeDir(env *Env, root string) (string, error) {
	home, err := rundir.StateHome(env.process.getenv)
	if err != nil {
		return "", fmt.Errorf("find the runtime directory of %s: %w", root, err)
	}

	dir, err := rundir.Dir(home, root)
	if err != nil {
		return "", fmt.Errorf("find the runtime directory of %s: %w", root, err)
	}

	return dir, nil
}

// withDevSession runs work as the command that owns owner's parts in the
// runtime directory of its app, answering control requests while it runs,
// and removes what it wrote there once work returns. A stop request ends the
// ctx work gets, while requests are answered until work returns.
func withDevSession(
	ctx context.Context,
	env *Env,
	owner devOwner,
	work func(context.Context, *devSession) error,
) error {
	dir, err := runtimeDir(env, owner.root)
	if err != nil {
		return err
	}

	session, err := rundir.Open(ctx, dir, rundir.State{
		Root:      owner.root,
		PID:       os.Getpid(),
		Command:   owner.command,
		StartedAt: env.process.clock.Now().UTC(),
		Parts:     owner.parts,
	})
	if errors.Is(err, rundir.ErrLocked) {
		return &ConflictError{
			Alternatives: nil,
			Hints:        []string{"run `" + version.Name + " " + statusName + "` to see it"},
			Err:          fmt.Errorf("a part of %s: %w", owner.root, err),
		}
	}

	if err != nil {
		return fmt.Errorf("open the runtime directory of %s: %w", owner.root, err)
	}

	dev := &devSession{session: session, restarts: make(chan stack.Restart)}
	workCtx, stop := context.WithCancel(ctx)

	defer stop()

	session.Serve(ctx, dev.handler(stop))

	return errors.Join(work(workCtx, dev), session.Close())
}

func (d *devSession) partOutputs(base func(name string) Output) partOutputs {
	logs := d.session.Logs()
	outputs := make(map[string]Output, len(logs))

	for name, log := range logs {
		outputs[name] = base(name).observedBy(d.observe).teeingChildren(log)
	}

	return func(name string) Output { return outputs[name] }
}

func (d *devSession) observe(event fmt.Stringer) error {
	change, ok := changeOf(event)
	if !ok {
		return nil
	}

	err := d.session.State().Update(change.name, change.apply)
	if err != nil {
		return fmt.Errorf("record the state of %s: %w", change.name, err)
	}

	return nil
}

func (d *devSession) handler(stop context.CancelFunc) rundir.Handler {
	return func(ctx context.Context, req rundir.Request) rundir.Response {
		switch req.Op {
		case rundir.OpStop:
			stop()

			return rundir.Response{OK: true, Parts: nil, Error: nil}
		case rundir.OpRestart:
			return d.restart(ctx, req.Names)
		}

		return rundir.Failed(fmt.Errorf("%w: %w %q", rundir.ErrBadRequest, errUnknownOp, req.Op))
	}
}

func (d *devSession) restart(ctx context.Context, names []string) rundir.Response {
	state := d.session.State().State()
	if len(names) == 0 {
		names = state.Names()
	}

	err := state.Missing(names)
	if err != nil {
		return rundir.Failed(err)
	}

	ctx, cancel := context.WithTimeout(ctx, restartTimeout)
	defer cancel()

	err = d.requestRestarts(ctx, names)
	if err != nil {
		return rundir.Failed(err)
	}

	state, err = d.session.State().Await(ctx, func(state rundir.State) bool {
		return allUp(partsNamed(state, names))
	})
	if err != nil {
		return rundir.Failed(fmt.Errorf("restart %s: %w", strings.Join(names, ", "), err))
	}

	return rundir.Response{OK: true, Parts: partsNamed(state, names), Error: nil}
}

func (d *devSession) requestRestarts(ctx context.Context, names []string) error {
	answers := make([]chan struct{}, len(names))

	for i, name := range names {
		answers[i] = make(chan struct{})

		select {
		case d.restarts <- stack.Restart{Name: name, Done: answers[i]}:
		case <-ctx.Done():
			return fmt.Errorf("ask %s to restart: %w", name, ctx.Err())
		}
	}

	for i, answer := range answers {
		select {
		case <-answer:
		case <-ctx.Done():
			return fmt.Errorf("wait for %s to restart: %w", names[i], ctx.Err())
		}
	}

	return nil
}

func partsNamed(state rundir.State, names []string) []rundir.Part {
	parts := make([]rundir.Part, 0, len(names))

	for _, name := range names {
		if part, ok := state.Find(name); ok {
			parts = append(parts, part)
		}
	}

	return parts
}

func changeOf(event fmt.Stringer) (partChange, bool) {
	switch event := event.(type) {
	case supervise.Event:
		return partChange{name: event.Name, apply: supervisedChange(event)}, true
	case groupEvent:
		return queueChange(event)
	case stack.Event:
		return partChange{name: event.Name, apply: func(part rundir.Part) rundir.Part {
			return part.GiveUp(event.Error)
		}}, true
	case lazy.Event:
		return lazyChange(event)
	}

	return partChange{name: "", apply: nil}, false
}

func supervisedChange(event supervise.Event) func(rundir.Part) rundir.Part {
	switch event.Kind {
	case supervise.Started:
		return func(part rundir.Part) rundir.Part { return part.Start(event.PID) }
	case supervise.Restarted:
		return func(part rundir.Part) rundir.Part {
			return part.Restart(event.PID, event.At, event.Cause())
		}
	case supervise.Exited:
		return func(part rundir.Part) rundir.Part { return part.Exit(event.Code) }
	case supervise.Backoff:
		return func(part rundir.Part) rundir.Part {
			return part.Backoff(event.At.Add(time.Duration(event.Delay)))
		}
	case supervise.GaveUp:
		return func(part rundir.Part) rundir.Part {
			return part.GiveUp(fmt.Sprintf("crashed %d times in a row", event.Crashes))
		}
	case supervise.Stopped:
		return rundir.Part.Stop
	case supervise.Reloaded:
		return func(part rundir.Part) rundir.Part { return part.Reload(event.At, event.Cause()) }
	case supervise.ReloadFailed:
		return func(part rundir.Part) rundir.Part {
			return part.FailReload(event.At, event.Cause(), event.ReloadError)
		}
	}

	return func(part rundir.Part) rundir.Part { return part }
}

func lazyChange(event lazy.Event) (partChange, bool) {
	switch event.Kind {
	case lazy.Idle:
		return partChange{name: event.Name, apply: func(part rundir.Part) rundir.Part {
			return part.Idle(event.Error)
		}}, true
	case lazy.Waking:
		return partChange{name: event.Name, apply: rundir.Part.Wake}, true
	case lazy.Unreachable:
		return partChange{name: "", apply: nil}, false
	default:
	}

	return partChange{name: "", apply: nil}, false
}

func queueChange(event groupEvent) (partChange, bool) {
	switch {
	case event.Status != nil:
		counts := rundir.QueueCounts{
			QueueBacklog: nil,
			Connection:   event.Connection,
			Scaling:      event.Scaling,
			Workers:      event.Workers,
			Draining:     event.Draining,
			ProbeError:   event.ProbeError,
		}

		if event.Backlog != nil {
			counts.QueueBacklog = &rundir.QueueBacklog{
				Pending:  event.Pending,
				Reserved: event.Running,
				Delayed:  event.Delayed,
			}
		}

		return partChange{
			name:  event.Name,
			apply: func(part rundir.Part) rundir.Part { return part.Measure(counts) },
		}, true
	case event.Kind == queue.EventPaused:
		until := event.At.Add(time.Duration(event.Delay))

		return partChange{
			name:  event.Name,
			apply: func(part rundir.Part) rundir.Part { return part.Backoff(until) },
		}, true
	}

	return partChange{name: "", apply: nil}, false
}
