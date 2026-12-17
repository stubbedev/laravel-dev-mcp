package cli

import (
	"errors"
	"io"
	"strconv"

	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
)

const (
	busyFlag       = "busy"
	probeFailedFor = "probe failed: "
)

var (
	errNotBusy      = errors.New("no queue part has work")
	errBusyWithWait = errors.New("--" + busyFlag + " and --" + waitFlag + " cannot be combined")
)

// busyReport is the verdict of status --busy: whether any queue part of the
// app has work, and why each one has or has not.
type busyReport struct {
	Busy  bool          `json:"busy"`
	Parts []partVerdict `json:"parts"`
}

// partVerdict is whether one queue part has work, and why.
type partVerdict struct {
	Name   string `json:"name"`
	Busy   bool   `json:"busy"`
	Reason string `json:"reason"`
	failed bool
}

func busyOf(parts []rundir.Part) busyReport {
	report := busyReport{Busy: false, Parts: []partVerdict{}}

	for _, part := range parts {
		if !stack.IsQueuePart(part.Name) {
			continue
		}

		verdict := verdictOf(part)
		report.Busy = report.Busy || verdict.Busy
		report.Parts = append(report.Parts, verdict)
	}

	return report
}

// verdictOf says whether the queue part has work: running workers, or jobs
// pending, reserved or delayed in its last backlog. A part laraveld cannot
// tell about, because it has no reading yet, its last probe failed or it has
// no probe, has work while it runs, so that no job is cut off.
func verdictOf(part rundir.Part) partVerdict {
	verdict := partVerdict{Name: part.Name, Busy: true, Reason: "", failed: false}
	counts := part.QueueCounts

	switch {
	case part.State == rundir.PhaseStopped:
		verdict.Busy, verdict.Reason = false, string(part.State)
	case counts == nil:
		verdict.Reason = "no backlog read yet"
	case counts.ProbeError != "":
		verdict.Reason, verdict.failed = probeFailedFor+counts.ProbeError, true
	case counts.Workers > 0:
		verdict.Reason = workerCount(counts.Workers)
	case counts.QueueBacklog == nil:
		verdict.Reason = "no workers, backlog unknown (" + string(counts.Scaling) + ")"
	case counts.Pending > 0 || counts.Reserved > 0 || counts.Delayed > 0:
		verdict.Reason = strconv.FormatInt(counts.Pending, 10) + " pending, " +
			strconv.FormatInt(counts.Reserved, 10) + " reserved, " +
			strconv.FormatInt(counts.Delayed, 10) + " delayed"
	default:
		verdict.Busy, verdict.Reason = false, "no workers and no jobs"
	}

	return verdict
}

func writeBusy(env *Env, status rundir.Status) error {
	report := busyOf(status.Parts())
	out := env.Output()

	for _, verdict := range report.Parts {
		if verdict.failed {
			out.Statusf("%s: %s", verdict.Name, verdict.Reason)
		}
	}

	err := out.Result(report, func(io.Writer) {})
	if err != nil {
		return err
	}

	if !report.Busy {
		return &quietError{Err: errNotBusy}
	}

	return nil
}
