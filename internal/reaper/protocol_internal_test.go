//go:build unix

package reaper

import (
	"errors"
	"testing"

	"github.com/stubbedev/laraveld/internal/procgroup/procstate"
)

func TestLinesRoundTripThroughParse(t *testing.T) {
	t.Parallel()

	group := Group{PGID: 4242, Leader: procstate.StartTime(987654321)}
	groups := recorded{}

	for _, line := range []string{watchLine(group), watchLine(Group{PGID: 7, Leader: 1}), releaseLine(7)} {
		err := groups.apply(line)
		if err != nil {
			t.Fatalf("apply %q: %v", line, err)
		}
	}

	if got := groups.sorted(); len(got) != 1 || got[0] != group {
		t.Fatalf("recorded %v, want only %v", got, group)
	}
}

func TestParseRejectsMalformedLines(t *testing.T) {
	t.Parallel()

	for _, line := range []string{
		"", "watch", "watch 1", "watch 1 2 3", "watch x 2", "watch 1 -2", "watch 0 2", "watch -1 2",
		"release", "release 1 2", "release y", "release 0", "stop 1",
	} {
		err := recorded{}.apply(line)
		if !errors.Is(err, errMalformedLine) {
			t.Errorf("apply %q = %v, want %v", line, err, errMalformedLine)
		}
	}
}
