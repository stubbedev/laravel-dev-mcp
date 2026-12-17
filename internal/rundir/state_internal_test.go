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

func TestALazyPartIsUpWhileIdle(t *testing.T) {
	t.Parallel()

	part := Starting("serve").Idle("")
	if part.State != PhaseIdle || !part.State.Up() {
		t.Fatalf("idle part %+v, want phase idle and up", part)
	}

	part = part.Wake()
	if part.State.Up() {
		t.Fatalf("waking part %+v is up before it runs", part)
	}

	part = part.Start(7).Stop().Idle("crashed")
	if part.State != PhaseIdle || part.PID != 0 || part.Error != "crashed" {
		t.Fatalf("part idle again %+v, want phase idle, no pid and the error", part)
	}

	if started := part.Start(8); started.Error != "" || !started.State.Up() {
		t.Fatal("a started part keeps its error or is not up")
	}
}

func TestOnlyRunningAndIdlePartsAreUp(t *testing.T) {
	t.Parallel()

	for _, phase := range []Phase{PhaseStarting, PhaseBackoff, PhaseGaveUp, PhaseStopped} {
		if phase.Up() {
			t.Errorf("%s is up", phase)
		}
	}
}
