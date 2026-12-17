package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/serve"
	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/testnet"
	"github.com/stubbedev/laraveld/version"
)

const (
	firstRunLine  = "first run"
	lastLine      = "last"
	rotatingLines = 200_000
)

func rotatingOutput(t *testing.T) []string {
	t.Helper()

	lines := make([]string, 0, rotatingLines+1)
	for line := 1; line <= rotatingLines; line++ {
		lines = append(lines, strconv.Itoa(line))
	}

	lines = append(lines, lastLine)

	written := len(firstRunLine) + 1
	for _, line := range lines {
		written += len(line) + 1
	}

	if written <= rundir.LogSize/2 || written >= rundir.LogSize {
		t.Fatalf("the child writes %d bytes, want more than one of the log's two halves and less than both: %d",
			written, rundir.LogSize)
	}

	return lines
}

func requireLines(t *testing.T, live *liveRun, want []string) {
	t.Helper()

	for _, line := range want {
		if got := live.line(); got != line {
			t.Fatalf("printed %q, want %q; stderr: %s", got, line, live.stderr)
		}
	}
}

func requireLogOutput(t *testing.T, got runResult, want ...string) {
	t.Helper()

	if got.exit != exitOK {
		t.Fatalf("logs exit = %d, want %d; stderr: %s", got.exit, exitOK, got.stderr)
	}

	for _, line := range want {
		if !strings.Contains(got.stdout, line+"\n") {
			t.Fatalf("logs stdout = %q, want a line %q", got.stdout, line)
		}
	}
}

func TestLogsSelectsEveryPartOfAPrefix(t *testing.T) {
	t.Parallel()

	app := newFakePHPApp(t, plainLockJSON)
	part := func(name string) string {
		command, err := json.Marshal(devconfig.Command{"sh", "-c", "echo out-" + name + "; exec sleep 300"})
		if err != nil {
			t.Fatal(err)
		}

		return "  " + name + ":\n    run: " + string(command) + "\n"
	}

	app.touch(t, devconfig.FileName, "processes:\n"+part("workers:big")+part("workers:small")+part("other"))
	app.environ[rundir.StateHomeEnv] = t.TempDir()
	app.environ[serve.PortVar] = strconv.Itoa(testnet.FreePort(t))

	live := app.up(t, jsonArg, "--"+onlyFlag, "workers:big,workers:small,other")
	awaitEvents(t, live, supervise.Started, "workers:big", "workers:small", "other")

	for _, name := range []string{"workers:big", "workers:small", "other"} {
		awaitStderr(t, live, "out-"+name)
	}

	got := app.run(t, logsName, "workers")
	requireLogOutput(t, got,
		stack.Prefixed("workers:big", "out-workers:big"),
		stack.Prefixed("workers:small", "out-workers:small"),
	)

	if strings.Contains(got.stdout, "other") {
		t.Fatalf("logs workers stdout = %q, want no part outside the prefix", got.stdout)
	}

	requireLogOutput(t, app.run(t, logsName, "workers:big"), "out-workers:big")

	if got := app.run(t, logsName, "workers:missing"); got.exit != exitNotFound {
		t.Fatalf("logs of an unknown prefix exit = %d, want %d; stderr: %s", got.exit, exitNotFound, got.stderr)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}
}

func TestLogsShowWhatAStoppedCommandPrinted(t *testing.T) {
	t.Parallel()

	app := stackApp(t, plainLockJSON)
	live := app.up(t, jsonArg, "--"+onlyFlag, partA+","+partB)
	awaitEvents(t, live, supervise.Started, partA, partB)

	for _, name := range []string{partA, partB} {
		awaitStderr(t, live, name+strings.Repeat(" ", len(version.Name)-len(name))+" | "+partOutput)
	}

	if exit := live.stop(); exit != exitOK {
		t.Fatalf("exit = %d, want %d; stderr: %s", exit, exitOK, live.stderr)
	}

	if got := app.run(t, statusName); got.exit != exitNotFound {
		t.Fatalf("status exit = %d after a clean exit, want %d; stderr: %s", got.exit, exitNotFound, got.stderr)
	}

	requireLogOutput(t, app.run(t, logsName), stack.Prefixed(partA, partOutput), stack.Prefixed(partB, partOutput))

	running := startRunWith(t, app.environ, "-C", app.root, jsonArg, runName, "--"+noWatchFlag,
		"--"+nameFlag, partA, testGrace, "--", "sh", "-c", "echo "+firstRunLine+"; exec sleep 300")
	requireStarted(t, running, partA)
	awaitStderr(t, running, firstRunLine)

	if exit := running.stop(); exit != exitOK {
		t.Fatalf("run exit = %d, want %d; stderr: %s", exit, exitOK, running.stderr)
	}

	got := app.run(t, logsName, partA)
	if got.exit != exitOK || got.stdout != firstRunLine+"\n" {
		t.Fatalf("logs %s exit = %d, stdout = %q; want only the last run's output", partA, got.exit, got.stdout)
	}
}

func TestLogsFollowsAcrossARestartAndARotation(t *testing.T) {
	t.Parallel()

	app := fakeApp{
		root: watchedApp(t),
		log:  "",
		environ: map[string]string{
			pathVar:             os.Getenv(pathVar),
			rundir.StateHomeEnv: t.TempDir(),
		},
	}
	ran := filepath.Join(t.TempDir(), "ran")
	script := `if [ -e '` + ran + `' ]; then seq 1 ` + strconv.Itoa(rotatingLines) + `; echo ` + lastLine +
		`; else : > '` + ran + `'; echo '` + firstRunLine + `'; fi; exec sleep 300`
	afterRestart := rotatingOutput(t)

	running := startRunWith(t, app.environ, "-C", app.root, jsonArg, runName, "--"+noWatchFlag,
		"--"+nameFlag, partA, testGrace, "--", "sh", "-c", script)
	requireStarted(t, running, partA)

	following := startRunWith(t, app.environ, "-C", app.root, logsName, partA, "-f")
	requireLines(t, following, []string{firstRunLine})

	app.restart(t, partA)
	requireLines(t, following, afterRestart)

	if exit := following.stop(); exit != exitOK {
		t.Fatalf("logs -f exit = %d, want %d; stderr: %s", exit, exitOK, following.stderr)
	}

	if event := nextEvent(t, running); event.Event != supervise.Restarted || event.Why != supervise.ReasonRequest {
		t.Fatalf("run event %+v, want a requested restart", event)
	}

	if exit := running.stop(); exit != exitOK {
		t.Fatalf("run exit = %d, want %d; stderr: %s", exit, exitOK, running.stderr)
	}
}
