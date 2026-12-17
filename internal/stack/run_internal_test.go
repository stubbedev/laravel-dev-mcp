package stack

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/testwait"
	"github.com/stubbedev/laraveld/internal/watch"
)

const (
	flakyName  = "flaky"
	steadyName = "steady"
)

var errCrashed = errors.New("crashed")

type recorder struct {
	mu     sync.Mutex
	events []Event
	seen   chan Event
}

func newRecorder() *recorder {
	return &recorder{mu: sync.Mutex{}, events: nil, seen: make(chan Event, 16)}
}

func (r *recorder) report(event Event) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()

	r.seen <- event
}

func (r *recorder) next(t *testing.T) Event {
	t.Helper()

	event, _ := testwait.Receive(t, r.seen)

	return event
}

func (r *recorder) expectDown(t *testing.T, name string) {
	t.Helper()

	down := r.next(t)
	if down.Kind != Down || down.Name != name || down.Error != errCrashed.Error() {
		t.Fatalf("event %+v, want %s down with %q", down, name, errCrashed)
	}
}

func unit(name string, watching bool, run Runner) Unit {
	part := Part{Name: name, Kind: Process, Watch: watching, Group: "", Process: noProcess()}

	return Unit{Parts: []Part{part}, Run: run}
}

func crashing(name string, runs chan<- string) Runner {
	return func(context.Context, Feed) error {
		runs <- name

		return errCrashed
	}
}

func expectRunCounts(t *testing.T, runs chan string, flaky, steady int) {
	t.Helper()

	close(runs)

	counts := map[string]int{}
	for name := range runs {
		counts[name]++
	}

	if counts[flakyName] != flaky || counts[steadyName] != steady {
		t.Fatalf("runs %v, want %s %d times and %s %d times", counts, flakyName, flaky, steadyName, steady)
	}
}

func expectStopped(t *testing.T, done <-chan error) {
	t.Helper()

	err, _ := testwait.Receive(t, done)
	if err != nil {
		t.Fatalf("Run = %v, want nil once the stack stops", err)
	}
}

func TestRunRetriesAPartThatWentDownOnTheNextChangeOnly(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	changes := make(chan watch.Batch)
	runs := make(chan string, 16)

	flaky := unit(flakyName, true, crashing(flakyName, runs))
	steady := unit(steadyName, true, func(ctx context.Context, _ Feed) error {
		runs <- steadyName

		<-ctx.Done()

		return nil
	})
	silent := unit("silent", false, func(ctx context.Context, feed Feed) error {
		if feed.Changes != nil {
			t.Error("a part that does not watch got changes")
		}

		<-ctx.Done()

		return nil
	})

	events := newRecorder()
	done := make(chan error, 1)

	go func() { done <- Run(ctx, []Unit{flaky, steady, silent}, changes, nil, events.report) }()

	events.expectDown(t, flakyName)

	changes <- watch.Batch{Paths: []string{"app/A.php"}, At: time.Time{}, Err: nil}

	events.expectDown(t, flakyName)

	cancel()
	close(changes)
	expectStopped(t, done)
	expectRunCounts(t, runs, 2, 1)
}

func TestBundleRunsEveryQueuePartAsOneUnit(t *testing.T) {
	t.Parallel()

	part := func(name string, kind Kind) Part {
		return Part{Name: name, Kind: kind, Watch: true, Group: "", Process: noProcess()}
	}

	parts := []Part{
		part(
			ServeName,
			Serve,
		),
		part(QueuePartName("a"), Queue),
		part(WSName, WebSocket),
		part(QueuePartName("b"), Queue),
	}

	got := Bundle(parts)

	want := [][]string{{ServeName}, {QueuePartName("a"), QueuePartName("b")}, {WSName}}
	if len(got) != len(want) {
		t.Fatalf("Bundle = %v, want %v", got, want)
	}

	for i, bundle := range got {
		if !slices.Equal(Names(bundle), want[i]) {
			t.Fatalf("bundle %d = %v, want %v", i, Names(bundle), want[i])
		}
	}
}

func TestRunReportsEveryPartOfAUnitThatWentDown(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	both := unit("first", false, func(context.Context, Feed) error { return errCrashed })
	both.Parts = append(both.Parts, unit("second", false, nil).Parts...)

	events := newRecorder()
	done := make(chan error, 1)

	go func() { done <- Run(ctx, []Unit{both}, nil, nil, events.report) }()

	for _, name := range []string{"first", "second"} {
		events.expectDown(t, name)
	}

	cancel()
	expectStopped(t, done)
}

func TestRunRoutesRestartsToTheRunningUnitAndRerunsADownOne(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	asked := make(chan string, 1)
	runs := make(chan string, 4)

	steady := unit(steadyName, false, func(ctx context.Context, feed Feed) error {
		runs <- steadyName

		for {
			select {
			case <-ctx.Done():
				return nil
			case restart := <-feed.Restarts:
				asked <- restart.Name

				close(restart.Done)
			}
		}
	})
	flaky := unit(flakyName, false, crashing(flakyName, runs))

	restarts := make(chan Restart)
	events := newRecorder()
	done := make(chan error, 1)

	go func() { done <- Run(ctx, []Unit{steady, flaky}, nil, restarts, events.report) }()

	events.expectDown(t, flakyName)

	for _, name := range []string{steadyName, flakyName, unknownName} {
		answered := make(chan struct{})
		restarts <- Restart{Name: name, Done: answered}

		testwait.Closed(t, answered)
	}

	name, _ := testwait.Receive(t, asked)
	if name != steadyName {
		t.Fatalf("running unit asked to restart %s, want %s", name, steadyName)
	}

	events.expectDown(t, flakyName)

	cancel()
	expectStopped(t, done)
	expectRunCounts(t, runs, 2, 1)
}
