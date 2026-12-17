package stack

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/stubbedev/laraveld/internal/clock"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/watch"
)

// Restart asks the part named Name to restart. Done is closed once the part
// has started again, or has stopped trying.
type Restart struct {
	Name string
	Done chan<- struct{}
}

// Feed is what a running unit reacts to besides its context.
type Feed struct {
	// Changes are the app's file changes, nil for a unit that does not
	// watch them.
	Changes <-chan watch.Batch
	// Restarts are requests to restart parts of the unit.
	Restarts <-chan Restart
}

// Runner runs a unit until ctx ends.
type Runner func(ctx context.Context, feed Feed) error

// Unit is planned parts that run as one, as Bundle sets them, and what runs
// them.
type Unit struct {
	Parts []Part
	Run   Runner
}

// watches says whether any of the unit's parts reacts to file changes.
func (u Unit) watches() bool {
	return slices.ContainsFunc(u.Parts, func(part Part) bool { return part.Watch })
}

// Bundle splits parts into the sets that run as one unit, in the order of
// their first parts: every Queue part together, since they share the app's
// one queue connection and so one probe and one subscription, and every
// other part alone.
func Bundle(parts []Part) [][]Part {
	var (
		bundles [][]Part
		queues  = -1
	)

	for _, part := range parts {
		switch {
		case part.Kind != Queue:
			bundles = append(bundles, []Part{part})
		case queues < 0:
			queues = len(bundles)
			bundles = append(bundles, []Part{part})
		default:
			bundles[queues] = append(bundles[queues], part)
		}
	}

	return bundles
}

// EventKind names a lifecycle event of the stack.
type EventKind string

// Down is emitted for each part of a unit whose Runner returned while the
// stack runs: the parts stay down until the next change batch.
const Down EventKind = "down"

// Event is one lifecycle event of the stack.
type Event struct {
	At    time.Time `json:"at"`
	Kind  EventKind `json:"event"`
	Name  string    `json:"name"`
	Error string    `json:"error,omitempty"`
}

// String renders e as a status line.
func (e Event) String() string {
	line := e.Name + ": " + string(e.Kind)
	if e.Error != "" {
		line += " error=" + e.Error
	}

	return line
}

// Deps are what a stack run reacts to and reports through.
type Deps struct {
	// Feed is the app's changes and the requests to restart a part.
	// Feed.Changes are fanned out to the units that watch; they must be
	// closed once ctx ends, and nil runs no unit watching. Feed.Restarts are
	// routed to the unit of the part they name; a request for a part of no
	// unit is closed at once.
	Feed Feed
	// Report receives every lifecycle event.
	Report func(Event)
	// Clock stamps the events.
	Clock clock.Clock
}

// Run runs every unit at once until ctx ends, and returns once all have
// stopped. A unit whose Runner returns while ctx lasts is reported as Down
// and run again on the next batch of changes it watches, or on a request to
// restart one of its parts; the others keep running. A unit watches when any
// of its parts does. Run returns the errors of the units' last runs.
func Run(ctx context.Context, units []Unit, deps Deps) error {
	feeds, routes := feedsOf(units, deps.Feed.Changes)
	errs := make([]error, len(units))

	var running sync.WaitGroup

	for i, unit := range units {
		running.Go(func() { errs[i] = keep(ctx, unit, feeds[i], deps) })
	}

	running.Go(func() { route(ctx, units, deps.Feed.Restarts, routes) })
	running.Wait()

	return errors.Join(errs...)
}

func feedsOf(units []Unit, changes <-chan watch.Batch) ([]Feed, []chan<- Restart) {
	feeds := make([]Feed, len(units))
	routes := make([]chan<- Restart, len(units))

	for i := range units {
		restarts := make(chan Restart)
		feeds[i].Restarts, routes[i] = restarts, restarts
	}

	if changes == nil {
		return feeds, routes
	}

	watching := 0

	for _, unit := range units {
		if unit.watches() {
			watching++
		}
	}

	fanned := watch.Fanout(changes, watching)

	for i, unit := range units {
		if unit.watches() {
			feeds[i].Changes, fanned = fanned[0], fanned[1:]
		}
	}

	return feeds, routes
}

func route(ctx context.Context, units []Unit, restarts <-chan Restart, routes []chan<- Restart) {
	for {
		var restart Restart

		select {
		case <-ctx.Done():
			return
		case restart = <-restarts:
		}

		owner := slices.IndexFunc(units, func(unit Unit) bool {
			return slices.ContainsFunc(unit.Parts, func(part Part) bool { return part.Name == restart.Name })
		})
		if owner < 0 {
			close(restart.Done)

			continue
		}

		select {
		case <-ctx.Done():
			close(restart.Done)

			return
		case routes[owner] <- restart:
		}
	}
}

func keep(ctx context.Context, unit Unit, feed Feed, deps Deps) error {
	for {
		err := unit.Run(ctx, feed)
		if ctx.Err() != nil {
			return err
		}

		at := deps.Clock.Now().UTC()
		for _, part := range unit.Parts {
			deps.Report(Event{At: at, Kind: Down, Name: part.Name, Error: supervise.ErrorText(err)})
		}

		if !nextRun(ctx, feed) {
			return nil
		}
	}
}

func nextRun(ctx context.Context, feed Feed) bool {
	changes := feed.Changes

	for {
		select {
		case <-ctx.Done():
			return false
		case restart := <-feed.Restarts:
			close(restart.Done)

			return true
		case batch, ok := <-changes:
			if ok && batch.Err == nil {
				return true
			}

			changes = nil
		}
	}
}
