//go:build unix

package rundir

import (
	"testing"
	"time"
)

type reloadCounts struct {
	restarts, reloads int
	reason, err       string
	lastReload        time.Time
}

func countsOf(part Part) reloadCounts {
	return reloadCounts{
		restarts:   part.Restarts,
		reloads:    part.Reloads,
		reason:     part.LastReloadReason,
		err:        part.LastReloadError,
		lastReload: part.LastReloadAt,
	}
}

func TestReloadsAreCountedApartFromRestarts(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, time.December, 17, 12, 0, 0, 0, time.UTC)
	part := Starting("serve").Start(1).Restart(2, start, "change").
		Reload(start.Add(time.Second), "app/A.php").
		FailReload(start.Add(2*time.Second), "app/B.php", "exited with code 1")

	want := reloadCounts{
		restarts: 1, reloads: 1, reason: "app/B.php", err: "exited with code 1", lastReload: start.Add(2 * time.Second),
	}
	if got := countsOf(part); got != want || part.PID != 2 || part.State != PhaseRunning {
		t.Fatalf("part %+v, want %+v and still running as pid 2", part, want)
	}

	part = part.Reload(start.Add(3*time.Second), "app/C.php")

	want = reloadCounts{restarts: 1, reloads: 2, reason: "app/C.php", err: "", lastReload: start.Add(3 * time.Second)}
	if got := countsOf(part); got != want {
		t.Fatalf("after a second reload %+v, want %+v", got, want)
	}
}
