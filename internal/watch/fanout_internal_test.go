package watch

import (
	"errors"
	"slices"
	"testing"

	"github.com/stubbedev/laraveld/internal/testwait"
)

var errWatchFailed = errors.New("watch failed")

func TestFanoutMergesForABusyConsumerOnly(t *testing.T) {
	t.Parallel()

	in := make(chan Batch)
	outs := Fanout(in, 2)
	busy, ready := outs[0], outs[1]

	for _, path := range []string{"b.php", "a.php"} {
		in <- Batch{Paths: []string{path}, Err: nil}

		got, _ := testwait.Receive(t, ready)
		if !slices.Equal(got.Paths, []string{path}) {
			t.Fatalf("the ready consumer got %q, want %q", got.Paths, path)
		}
	}

	got, _ := testwait.Receive(t, busy)
	if !slices.Equal(got.Paths, []string{"a.php", "b.php"}) {
		t.Fatalf("the busy consumer got %q, want both paths merged", got.Paths)
	}
}

func TestFanoutPassesTheErrorAndClosesEveryConsumer(t *testing.T) {
	t.Parallel()

	in := make(chan Batch, 1)
	outs := Fanout(in, 3)

	in <- Batch{Paths: nil, Err: errWatchFailed}

	close(in)

	for consumer, out := range outs {
		got, ok := testwait.Receive(t, out)
		if !ok || !errors.Is(got.Err, errWatchFailed) {
			t.Fatalf("consumer %d got %+v (open %v), want the error", consumer, got, ok)
		}

		_, open := testwait.Receive(t, out)
		if open {
			t.Fatalf("consumer %d is still open", consumer)
		}
	}
}
