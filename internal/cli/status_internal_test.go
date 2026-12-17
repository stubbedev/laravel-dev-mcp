package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
)

func TestStatusLastColumnShowsTheNewerOfRestartAndReload(t *testing.T) {
	t.Parallel()

	restartedAt := time.Date(2026, time.December, 17, 12, 0, 0, 0, time.UTC)
	restarted := rundir.Starting(serveName).Start(1).Restart(2, restartedAt, laravel.DotEnv)

	cases := []struct {
		part rundir.Part
		want string
	}{
		{part: restarted, want: laravel.DotEnv},
		{part: restarted.Reload(restartedAt.Add(time.Second), changedPath), want: "reloaded: " + changedPath},
		{
			part: restarted.FailReload(restartedAt.Add(time.Second), changedPath, "exit 1"),
			want: "reload failed: exit 1",
		},
		{part: restarted.Reload(restartedAt.Add(-time.Second), changedPath), want: laravel.DotEnv},
	}

	for _, test := range cases {
		if got := lastColumn(test.part); got != test.want {
			t.Errorf("last column of %+v = %q, want %q", test.part, got, test.want)
		}
	}

	var table strings.Builder

	writeParts(&table, []rundir.Part{cases[1].part})

	if got := strings.Fields(strings.Split(table.String(), "\n")[1]); got[4] != "1" || got[5] != "1" {
		t.Fatalf("status row %q, want one restart and one reload", got)
	}
}

func TestStatusProcessColumnShowsTheQueueGroupsScaling(t *testing.T) {
	t.Parallel()

	part := rundir.Starting(stack.QueuePartName(adHocGroup))

	cases := []struct {
		counts rundir.QueueCounts
		want   string
	}{
		{
			counts: rundir.QueueCounts{
				QueueBacklog: &rundir.QueueBacklog{Pending: 7, Reserved: 1, Delayed: 0},
				Connection:   testRedisConfig, Scaling: scaling.Auto, Workers: 2, Draining: 0, ProbeError: "",
			},
			want: "2 workers, 7 pending",
		},
		{
			counts: rundir.QueueCounts{
				QueueBacklog: nil,
				Connection:   "rabbit",
				Scaling:      scaling.Fixed,
				Workers:      1,
				Draining:     0,
				ProbeError:   "",
			},
			want: "1 worker, fixed",
		},
		{
			counts: rundir.QueueCounts{
				QueueBacklog: &rundir.QueueBacklog{Pending: 1, Reserved: 0, Delayed: 0},
				Connection:   testRedisConfig, Scaling: scaling.Auto, Workers: 0, Draining: 0, ProbeError: "",
			},
			want: "0 workers, 1 pending",
		},
	}

	for _, test := range cases {
		if got := processColumn(part.Measure(test.counts)); got != test.want {
			t.Errorf("process column of %+v = %q, want %q", test.counts, got, test.want)
		}
	}
}
