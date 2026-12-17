package cli

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stubbedev/laraveld/internal/rundir"
	"github.com/stubbedev/laraveld/internal/supervise"
	"github.com/stubbedev/laraveld/internal/testfs"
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

func TestLogsFollowsAcrossARestartAndARotation(t *testing.T) {
	t.Parallel()

	app := fakeApp{
		root: watchedApp(t),
		log:  "",
		environ: map[string]string{
			pathVar:             os.Getenv(pathVar),
			rundir.StateHomeEnv: testfs.ShortTempDir(t),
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
