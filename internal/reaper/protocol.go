//go:build unix

// Package reaper ends laraveld's process groups when laraveld itself ends
// without stopping them, even by SIGKILL: a watchdog process reads the groups
// laraveld starts and releases from a pipe only laraveld writes, and on its
// end of file stops every group still recorded.
package reaper

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/stubbedev/laraveld/internal/procgroup/procstate"
)

const (
	watchVerb   = "watch"
	releaseVerb = "release"

	watchFields   = 3
	releaseFields = 2
)

var errMalformedLine = errors.New("reaper: malformed line")

// Group is a process group the watchdog stops, named by its ID and told apart
// from a later one that reuses it by when its leader started.
type Group struct {
	PGID   int
	Leader procstate.StartTime
}

type recorded map[int]Group

func (r recorded) sorted() []Group {
	return slices.SortedFunc(maps.Values(r), func(a, b Group) int { return cmp.Compare(a.PGID, b.PGID) })
}

func watchLine(group Group) string {
	return fmt.Sprintf("%s %d %d\n", watchVerb, group.PGID, group.Leader)
}

func releaseLine(pgid int) string {
	return fmt.Sprintf("%s %d\n", releaseVerb, pgid)
}

func (r recorded) apply(line string) error {
	fields := strings.Fields(line)

	switch {
	case len(fields) == watchFields && fields[0] == watchVerb:
		return r.watch(line, fields)
	case len(fields) == releaseFields && fields[0] == releaseVerb:
		return r.release(line, fields)
	default:
		return fmt.Errorf("%w: %q", errMalformedLine, line)
	}
}

func (r recorded) release(line string, fields []string) error {
	pgid, err := parsePGID(line, fields[1])
	if err != nil {
		return err
	}

	delete(r, pgid)

	return nil
}

func (r recorded) watch(line string, fields []string) error {
	pgid, err := parsePGID(line, fields[1])
	if err != nil {
		return err
	}

	start, err := strconv.ParseUint(fields[2], 10, 64)
	if err != nil {
		return fmt.Errorf("%w: leader start time in %q: %w", errMalformedLine, line, err)
	}

	r[pgid] = Group{PGID: pgid, Leader: procstate.StartTime(start)}

	return nil
}

func parsePGID(line, field string) (int, error) {
	pgid, err := strconv.Atoi(field)
	if err != nil {
		return 0, fmt.Errorf("%w: process group in %q: %w", errMalformedLine, line, err)
	}

	if pgid <= 0 {
		return 0, fmt.Errorf("%w: process group %d in %q is not positive", errMalformedLine, pgid, line)
	}

	return pgid, nil
}
