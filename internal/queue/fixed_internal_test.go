//go:build unix

package queue

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/queue/scaling"
)

func newFixedHarness(t *testing.T, edits ...func(*devconfig.Group)) (*harness, *Fixed) {
	t.Helper()

	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis)))
	conn := testConnection(testUnprobed)
	workers := Workers{Command: testCommand(), Connection: conn, EnvName: ""}

	return rig, NewFixed(newTestGroup(t, conn, edits...), workers, rig.deps())
}

func (h *harness) fill(fixed *Fixed) {
	h.t.Helper()

	err := fixed.fill()
	if err != nil {
		h.t.Fatalf("fill: %v", err)
	}
}

func (h *harness) lastStatus() Status {
	h.t.Helper()

	for _, event := range slices.Backward(h.events) {
		if event.Status != nil {
			return *event.Status
		}
	}

	h.t.Fatalf("events %v have no status", h.kinds())

	return Status{Backlog: nil, Connection: "", Scaling: "", Workers: 0, Draining: 0, ProbeError: ""}
}

func TestFixedRunsMinWorkersAndAtLeastOne(t *testing.T) {
	t.Parallel()

	for minimum, want := range map[int]int{0: 1, 1: 1, 2: 2} {
		rig, fixed := newFixedHarness(t, func(g *devconfig.Group) { g.Min, g.Max = minimum, max(minimum, 1) })

		rig.fill(fixed)
		rig.fill(fixed)
		rig.requireStarted(want)

		status := rig.lastStatus()
		if status.Scaling != scaling.Fixed || status.Backlog != nil || status.Workers != want {
			t.Errorf("min %d: status %+v, want %d fixed workers and no backlog", minimum, status, want)
		}
	}
}

func TestFixedWorkersListenOnEveryQueueWithoutMaxTime(t *testing.T) {
	t.Parallel()

	rig, fixed := newFixedHarness(t, func(g *devconfig.Group) { g.Queues = []string{testHighQueue, testQueue} })
	rig.fill(fixed)

	argv := strings.Join(rig.argvs[0], " ")
	if !strings.Contains(argv, "queue:work "+testConnName+" --queue="+testHighQueue+","+testQueue+" ") ||
		strings.Contains(argv, "--max-time") {
		t.Fatalf("argv %q, want every queue of the group and no --max-time", argv)
	}
}

func TestFixedReplacesDrainedWorkersAtOnce(t *testing.T) {
	t.Parallel()

	rig, fixed := newFixedHarness(t, func(g *devconfig.Group) { g.Min, g.Max = 2, 2 })
	rig.fill(fixed)

	err := fixed.drainAll()
	if err != nil {
		t.Fatalf("drainAll: %v", err)
	}

	rig.requireSignalled(1, 2)
	rig.fill(fixed)
	rig.requireStarted(4)

	if status := rig.lastStatus(); status.Workers != 4 || status.Draining != 2 {
		t.Fatalf("status %+v, want 4 workers, 2 of them draining", status)
	}
}

func TestFixedPausesAfterThreeCrashesThenResumes(t *testing.T) {
	t.Parallel()

	rig, fixed := newFixedHarness(t)
	rig.fill(fixed)

	for crash := range crashLimit {
		rig.advance(time.Second)
		rig.procs[crash].exit(1)
		fixed.reap()
		rig.fill(fixed)
	}

	rig.requireStarted(crashLimit)

	if !slices.Contains(rig.kinds(), EventPaused) {
		t.Fatalf("events %v, want a pause", rig.kinds())
	}

	resumed, stop := fixed.resumeTimer()
	defer stop()

	rig.clock.Next(t, crashPause)
	rig.advance(crashPause)
	<-resumed

	rig.fill(fixed)
	rig.requireStarted(crashLimit + 1)
}

func TestFixedRunStartsWorkersAndDrainsOnRequest(t *testing.T) {
	t.Parallel()

	statuses := make(chan Status, 16)
	rig := newHarness(t, newTestGroup(t, testConnection(DriverRedis)))
	conn := testConnection(testUnprobed)
	deps := rig.deps()
	deps.Emit = func(event Event) {
		if event.Status != nil {
			statuses <- *event.Status
		}
	}
	fixed := NewFixed(newTestGroup(t, conn), Workers{Command: testCommand(), Connection: conn, EnvName: ""}, deps)

	ctx, cancel := context.WithCancel(t.Context())
	drains := make(chan struct{})
	ended := make(chan error, 1)

	go func() { ended <- fixed.Run(ctx, drains) }()

	if status := <-statuses; status.Workers != 1 || status.Scaling != scaling.Fixed {
		t.Fatalf("first status %+v, want one fixed worker", status)
	}

	drains <- struct{}{}

	for status := range statuses {
		if status.Workers == 2 && status.Draining == 1 {
			break
		}
	}

	cancel()

	err := <-ended
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestNewGroupNamesTheAutoscalingSettingsAFixedGroupIgnores(t *testing.T) {
	t.Parallel()

	scaled := func(g *devconfig.Group) { g.Max, g.JobsPerWorker, g.Memory = 4, 3, 512 }

	if got := newTestGroup(t, testConnection(testUnprobed), scaled).Ignored(); !slices.Equal(
		got, []string{"max", "jobs_per_worker"}) {
		t.Errorf("fixed group ignores %v, want max and jobs_per_worker", got)
	}

	if got := newTestGroup(t, testConnection(DriverRedis), scaled).Ignored(); got != nil {
		t.Errorf("autoscaled group ignores %v, want nothing", got)
	}
}
