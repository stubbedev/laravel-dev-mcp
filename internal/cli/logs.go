package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/version"
)

const (
	logsName        = "logs"
	followFlag      = "follow"
	linesFlag       = "lines"
	defaultLogLines = 100
	followEvery     = 200 * time.Millisecond
)

const bytesPerMiB = 1 << 20

var errNoLogs = errors.New("no logs: nothing ran for this app")

type logsFlags struct {
	follow bool
	lines  int
}

type logLine struct {
	Name     string `json:"name"`
	Line     string `json:"line"`
	prefixed bool
}

type partTail struct {
	name string
	tail *rundir.Tail
}

type logWriter struct {
	out      Output
	prefixed bool
}

func newLogWriter(out Output, names []string) logWriter {
	return logWriter{out: out, prefixed: len(names) > 1}
}

func (w logWriter) write(name, line string) error {
	return w.out.Line(logLine{Name: name, Line: line, prefixed: w.prefixed})
}

func (l logLine) String() string {
	if !l.prefixed {
		return l.Line
	}

	return stack.Prefixed(l.Name, l.Line)
}

func newLogsCmd(env *Env) *cobra.Command {
	var flags logsFlags

	cmd := new(cobra.Command)
	cmd.Use = logsName + " [name]"
	cmd.Short = "Show the output of the app's running parts"
	cmd.Long = "Show the last output of the selected parts, or of every part, with each line prefixed " +
		"by the part's name when more than one is shown. NAME is a part's name, or a prefix such as " +
		"queue, which selects every part whose name starts with it and a colon: all queue groups, " +
		"or one group's connections. Each part keeps its newest " + strconv.Itoa(rundir.LogSize/bytesPerMiB) + " MiB.\n\n" +
		"The output a command left, whether it exited cleanly or was killed, stays until the part runs again; " +
		"when nothing ever ran " + logsName + " exits 4.\n-f keeps printing new output until interrupted, also " +
		"of a part that is not running: it prints the output of the part's next run. With " +
		"--" + jsonFlag + ", each line is a JSON object with the part's name."
	cmd.Example = "  " + version.Name + " " + logsName + "\n" +
		"  " + version.Name + " " + logsName + " " + serveName + " -f\n" +
		"  " + version.Name + " " + logsName + " " + queueName + " -f\n" +
		"  " + version.Name + " " + logsName + " " + stack.QueuePartName(adHocGroup) + " -n 20"
	cmd.Args = maxOneArg
	cmd.RunE = func(cmd *cobra.Command, args []string) error { return flags.run(cmd.Context(), env, args) }

	flags.register(cmd.Flags())

	return cmd
}

func (f *logsFlags) register(flags *pflag.FlagSet) {
	flags.BoolVarP(&f.follow, followFlag, "f", false, "keep printing new output")
	flags.IntVarP(&f.lines, linesFlag, "n", defaultLogLines, "how many of the last lines to show per part")
}

func maxOneArg(cmd *cobra.Command, args []string) error {
	err := cobra.MaximumNArgs(1)(cmd, args)
	if err != nil {
		return usageError(cmd, err)
	}

	return nil
}

func (f *logsFlags) run(ctx context.Context, env *Env, args []string) error {
	app, err := env.appRuntime()
	if err != nil {
		return err
	}

	names, err := rundir.LogNames(app.dir)
	if err != nil {
		return fmt.Errorf("list the logs of %s: %w", app.root, err)
	}

	if len(names) == 0 {
		return notFound(fmt.Errorf("%s: %w", app.root, errNoLogs))
	}

	if len(args) > 0 {
		selected := make([]string, 0, len(names))
		for _, name := range names {
			if stack.PartMatches(name, args[0]) {
				selected = append(selected, name)
			}
		}

		if len(selected) == 0 {
			return &NotFoundError{
				Alternatives: names, Hints: nil,
				Err: fmt.Errorf(
					"%w %q; parts with logs: %s",
					rundir.ErrUnknownPart,
					args[0],
					strings.Join(names, ", "),
				),
			}
		}

		names = selected
	}

	logs := newLogWriter(env.Output(), names)

	tails, err := f.print(logs, app.dir, names)
	if err != nil {
		return err
	}

	if f.follow {
		err = follow(ctx, logs, tails)
	}

	return errors.Join(err, closeTails(tails))
}

func (f *logsFlags) print(logs logWriter, dir string, names []string) ([]partTail, error) {
	tails := make([]partTail, 0, len(names))

	for _, name := range names {
		tail, lines, err := rundir.OpenTail(dir, name, f.lines)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, errors.Join(err, closeTails(tails))
		}

		tails = append(tails, partTail{name: name, tail: tail})

		for _, line := range lines {
			err = logs.write(name, line)
			if err != nil {
				return nil, errors.Join(err, closeTails(tails))
			}
		}
	}

	return tails, nil
}

func follow(ctx context.Context, logs logWriter, tails []partTail) error {
	var (
		writing   sync.Mutex
		following sync.WaitGroup
	)

	errs := make([]error, len(tails))

	for i, tail := range tails {
		following.Go(func() {
			errs[i] = tail.tail.Follow(ctx, followEvery, func(line string) error {
				writing.Lock()
				defer writing.Unlock()

				return logs.write(tail.name, line)
			})
		})
	}

	following.Wait()

	return errors.Join(errs...)
}

func closeTails(tails []partTail) error {
	errs := make([]error, len(tails))
	for i, tail := range tails {
		errs[i] = tail.tail.Close()
	}

	return errors.Join(errs...)
}
