package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/version"
)

const (
	statusName         = "status"
	waitFlag           = "wait"
	timeoutFlag        = "timeout"
	defaultWaitTimeout = time.Minute
	waitEvery          = 100 * time.Millisecond
	dialTimeout        = time.Second
	tableGap           = 2
	noValue            = "-"
)

var (
	errTimeoutWithoutWait = errors.New("--" + timeoutFlag + " needs --" + waitFlag)
	errTimeoutNotPositive = errors.New("--" + timeoutFlag + " must be positive")
	errNotAllUp           = errors.New("not every part is running or idle")
)

type statusFlags struct {
	wait    bool
	timeout time.Duration
	busy    bool
}

func newStatusCmd(env *Env) *cobra.Command {
	var flags statusFlags

	cmd := new(cobra.Command)
	cmd.Use = statusName + " [--" + waitFlag + " [--" + timeoutFlag + " 60s] | --" + busyFlag + "]"
	cmd.Short = "Show what runs for the app and in which state"
	cmd.Long = "Show every part that " + upName + ", " + serveName + ", " + queueName + ", " + wsName + " or " +
		runName + " runs for the app, from another shell: its state, pid or workers (with a queue group's pending " +
		"jobs, or " + strconv.Quote(string(scaling.Fixed)) + " where laraveld has no probe), port, restarts, reloads " +
		"and the reason of the last restart or reload. With --" + jsonFlag + ", the state of every running command.\n\n" +
		"A lazy part is " + strconv.Quote(string(rundir.PhaseIdle)) + " while it waits for a connection on its port, " +
		"which starts it.\n\n" +
		"Exits 0 when every part is running or idle, 1 when a part is not, and 4 when nothing runs for the app.\n" +
		"--" + waitFlag + " first waits until every part is running or idle and every running listening part " +
		"accepts connections, and exits 5 after --" + timeoutFlag + "; an idle part is not dialled, which would " +
		"start it.\n\n" +
		"--" + busyFlag + " is a quiet predicate for a process manager that stops " + queueName + " when idle: it " +
		"exits 0 when a queue group has work and 1 when none has, also when nothing runs for the app. A group has " +
		"work while it has workers or its last backlog has pending, reserved or delayed jobs; delayed ones count " +
		"because nothing wakes a stopped " + queueName + " when they fall due. A group whose backlog laraveld " +
		"cannot read (no read yet, a failed probe, or fixed workers) has work while it runs; a failed probe is " +
		"reported on stderr. With --" + jsonFlag + ", the verdict of every group."
	cmd.Example = "  " + version.Name + " " + statusName + "\n" +
		"  " + version.Name + " " + statusName + " --" + jsonFlag + "\n" +
		"  " + version.Name + " " + upName + " & " + version.Name + " " + statusName + " --" + waitFlag +
		" && php artisan dusk\n" +
		"  " + version.Name + " " + statusName + " --" + busyFlag + " || echo idle"
	cmd.Args = noArgs
	cmd.RunE = func(cmd *cobra.Command, _ []string) error { return flags.run(cmd, env) }

	flags.register(cmd.Flags())

	return cmd
}

func (f *statusFlags) register(flags *pflag.FlagSet) {
	flags.BoolVar(&f.wait, waitFlag, false, "wait until every part runs or is idle and accepts connections")
	flags.DurationVar(&f.timeout, timeoutFlag, defaultWaitTimeout, "how long --"+waitFlag+" waits")
	flags.BoolVar(&f.busy, busyFlag, false, "exit 0 when a queue group has work, 1 when none has")
}

func (f *statusFlags) validate(cmd *cobra.Command) error {
	switch {
	case f.busy && f.wait:
		return usageError(cmd, errBusyWithWait)
	case cmd.Flags().Changed(timeoutFlag) && !f.wait:
		return usageError(cmd, errTimeoutWithoutWait)
	case f.timeout <= 0:
		return usageError(cmd, errTimeoutNotPositive)
	}

	return nil
}

func (f *statusFlags) run(cmd *cobra.Command, env *Env) error {
	err := f.validate(cmd)
	if err != nil {
		return err
	}

	app, err := env.appRuntime()
	if err != nil {
		return err
	}

	read := readStatus
	if f.wait {
		read = func(app appRuntime) (rundir.Status, error) { return awaitReady(cmd.Context(), app, f.timeout) }
	}

	status, err := read(app)
	if err != nil {
		return err
	}

	if f.busy {
		return writeBusy(env, status)
	}

	if !status.Running {
		return notRunning(app.root)
	}

	err = env.Output().Result(status, func(w io.Writer) { writeStatus(w, status) })
	if err != nil {
		return err
	}

	down := downParts(status.Parts())
	if len(down) > 0 {
		return fmt.Errorf("%w: %s", errNotAllUp, strings.Join(down, ", "))
	}

	return nil
}

func readStatus(app appRuntime) (rundir.Status, error) {
	status, err := rundir.ReadStatus(app.dir, app.root)
	if err != nil {
		return rundir.Status{}, fmt.Errorf("read the state of %s: %w", app.root, err)
	}

	return status, nil
}

func notRunning(root string) error {
	return &NotFoundError{
		Alternatives: nil, Hints: []string{"run `" + version.Name + " " + upName + "` to start it"},
		Err: fmt.Errorf("%s: %w", root, rundir.ErrNotRunning),
	}
}

func awaitReady(ctx context.Context, app appRuntime, timeout time.Duration) (rundir.Status, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		status  rundir.Status
		readErr error
	)

	reached := pollUntil(ctx, func(ctx context.Context) bool {
		status, readErr = readStatus(app)

		return readErr != nil || status.Running && ready(ctx, status.Parts())
	})

	switch {
	case readErr != nil:
		return rundir.Status{}, readErr
	case !reached:
		return rundir.Status{}, &TimeoutError{
			Advice: noAdvice(),
			Err:    fmt.Errorf("wait %v for %s to run: %w", timeout, app.root, ctx.Err()),
		}
	}

	return status, nil
}

// pollUntil checks done every waitEvery until it holds, and reports whether
// it did before ctx ended.
func pollUntil(ctx context.Context, done func(context.Context) bool) bool {
	ticker := time.NewTicker(waitEvery)
	defer ticker.Stop()

	for !done(ctx) {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}

	return true
}

func ready(ctx context.Context, parts []rundir.Part) bool {
	return !slices.ContainsFunc(parts, func(part rundir.Part) bool { return !partReady(ctx, part) })
}

// partReady says whether part is running or idle and, when it runs and
// listens, accepts connections; an idle part is not dialled, which would
// start it.
func partReady(ctx context.Context, part rundir.Part) bool {
	address := part.Address()
	if part.State != rundir.PhaseRunning || address == "" {
		return part.State.Up()
	}

	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	conn, err := new(net.Dialer).DialContext(dialCtx, "tcp", address)
	if err != nil {
		return false
	}

	_ = conn.Close()

	return true
}

func downParts(parts []rundir.Part) []string {
	var names []string

	for _, part := range parts {
		if !part.State.Up() {
			names = append(names, part.Name+" ("+string(part.State)+")")
		}
	}

	return names
}

func allUp(parts []rundir.Part) bool {
	return !slices.ContainsFunc(parts, func(part rundir.Part) bool { return !part.State.Up() })
}

func writeStatus(w io.Writer, status rundir.Status) {
	for _, state := range status.Commands {
		_, _ = fmt.Fprintf(w, "%s, pid %d, since %s\n", state.Command, state.PID, state.StartedAt.Format(time.RFC3339))
	}

	writeParts(w, status.Parts())
}

func writeParts(w io.Writer, parts []rundir.Part) {
	table := tabwriter.NewWriter(w, 0, 0, tableGap, ' ', 0)

	_, _ = fmt.Fprintln(table, "NAME\tSTATE\tPID\tPORT\tRESTARTS\tRELOADS\tLAST")

	for _, part := range parts {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
			part.Name, part.State, processColumn(part), orNone(part.Port), part.Restarts, part.Reloads,
			lastColumn(part))
	}

	_ = table.Flush()
}

func processColumn(part rundir.Part) string {
	switch {
	case part.QueueCounts == nil:
	case part.QueueBacklog == nil:
		return workerCount(part.Workers) + ", " + string(part.Scaling)
	default:
		return workerCount(part.Workers) + ", " + strconv.FormatInt(part.Pending, 10) + " pending"
	}

	return orNone(part.PID)
}

func workerCount(n int) string {
	if n == 1 {
		return "1 worker"
	}

	return strconv.Itoa(n) + " workers"
}

func lastColumn(part rundir.Part) string {
	switch {
	case part.Error != "":
		return part.Error
	case part.QueueCounts != nil && part.ProbeError != "":
		return probeFailedFor + part.ProbeError
	case !part.NextStartAt.IsZero():
		return "next start " + part.NextStartAt.Format(time.RFC3339)
	case part.LastReloadAt.After(part.LastRestartAt):
		return reloadColumn(part)
	case part.LastRestartReason != "":
		return part.LastRestartReason
	}

	return noValue
}

func reloadColumn(part rundir.Part) string {
	if part.LastReloadError != "" {
		return "reload failed: " + part.LastReloadError
	}

	return "reloaded: " + part.LastReloadReason
}

func orNone(n int) string {
	if n == 0 {
		return noValue
	}

	return strconv.Itoa(n)
}
