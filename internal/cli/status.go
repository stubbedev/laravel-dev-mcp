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
	errNotAllRunning      = errors.New("not every part is running")
)

type statusFlags struct {
	wait    bool
	timeout time.Duration
}

func newStatusCmd(env *Env) *cobra.Command {
	var flags statusFlags

	cmd := new(cobra.Command)
	cmd.Use = statusName + " [--" + waitFlag + " [--" + timeoutFlag + " 60s]]"
	cmd.Short = "Show what runs for the app and in which state"
	cmd.Long = "Show every part that " + upName + ", " + serveName + ", " + queueName + ", " + wsName + " or " +
		runName + " runs for the app, from another shell: its state, pid or workers (with a queue group's pending " +
		"jobs, or " + strconv.Quote(string(scaling.Fixed)) + " where laraveld has no probe), port, restarts, reloads " +
		"and the reason of the last restart or reload. With --" + jsonFlag + ", the state of every running command.\n\n" +
		"Exits 0 when every part is running, 1 when a part is not, and 4 when nothing runs for the app.\n" +
		"--" + waitFlag + " first waits until every part is running and every listening part accepts " +
		"connections, and exits 5 after --" + timeoutFlag + "."
	cmd.Example = "  " + version.Name + " " + statusName + "\n" +
		"  " + version.Name + " " + statusName + " --" + jsonFlag + "\n" +
		"  " + version.Name + " " + upName + " & " + version.Name + " " + statusName + " --" + waitFlag +
		" && php artisan dusk"
	cmd.Args = noArgs
	cmd.RunE = func(cmd *cobra.Command, _ []string) error { return flags.run(cmd, env) }

	flags.register(cmd.Flags())

	return cmd
}

func (f *statusFlags) register(flags *pflag.FlagSet) {
	flags.BoolVar(&f.wait, waitFlag, false, "wait until every part runs and accepts connections")
	flags.DurationVar(&f.timeout, timeoutFlag, defaultWaitTimeout, "how long --"+waitFlag+" waits")
}

func (f *statusFlags) run(cmd *cobra.Command, env *Env) error {
	if cmd.Flags().Changed(timeoutFlag) && !f.wait {
		return usageError(cmd, errTimeoutWithoutWait)
	}

	if f.timeout <= 0 {
		return usageError(cmd, errTimeoutNotPositive)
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

	if !status.Running {
		return notRunning(app.root)
	}

	err = env.Output().Result(status, func(w io.Writer) { writeStatus(w, status) })
	if err != nil {
		return err
	}

	stopped := notRunningParts(status.Parts())
	if len(stopped) > 0 {
		return fmt.Errorf("%w: %s", errNotAllRunning, strings.Join(stopped, ", "))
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

	ticker := time.NewTicker(waitEvery)
	defer ticker.Stop()

	for {
		status, err := readStatus(app)
		if err != nil {
			return rundir.Status{}, err
		}

		if status.Running && ready(ctx, status.Parts()) {
			return status, nil
		}

		select {
		case <-ctx.Done():
			return rundir.Status{}, &TimeoutError{
				Advice: noAdvice(),
				Err:    fmt.Errorf("wait %v for %s to run: %w", timeout, app.root, ctx.Err()),
			}
		case <-ticker.C:
		}
	}
}

func ready(ctx context.Context, parts []rundir.Part) bool {
	if !allRunning(parts) {
		return false
	}

	for _, part := range parts {
		address := part.Address()
		if address == "" {
			continue
		}

		dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
		conn, err := new(net.Dialer).DialContext(dialCtx, "tcp", address)

		cancel()

		if err != nil {
			return false
		}

		_ = conn.Close()
	}

	return true
}

func notRunningParts(parts []rundir.Part) []string {
	var names []string

	for _, part := range parts {
		if !isRunning(part) {
			names = append(names, part.Name+" ("+string(part.State)+")")
		}
	}

	return names
}

func allRunning(parts []rundir.Part) bool {
	return !slices.ContainsFunc(parts, func(part rundir.Part) bool { return !isRunning(part) })
}

func isRunning(part rundir.Part) bool {
	return part.State == rundir.PhaseRunning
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
