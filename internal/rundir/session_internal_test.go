//go:build unix

package rundir

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/queue/scaling"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const (
	testServe   = "serve"
	testQueue   = "queue:default"
	testUpdates = 500
	testTimeout = 5 * time.Second
	// pidOfNoProcess is above every system's pid range.
	pidOfNoProcess = 1 << 30
)

func testState(pid int, names ...string) State {
	parts := make([]Part, len(names))
	for i, name := range names {
		parts[i] = Starting(name)
	}

	return State{Root: "/src/shop", PID: pid, Command: "up", StartedAt: time.Unix(1_800_000_000, 0).UTC(), Parts: parts}
}

func openSession(t *testing.T, dir string, state State) *Session {
	t.Helper()

	session, err := Open(t.Context(), dir, state)
	if err != nil {
		t.Fatal(err)
	}

	return session
}

func TestEveryStateFileReadIsComplete(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(testfs.ShortTempDir(t), "app")
	session := openSession(t, dir, testState(os.Getpid(), testServe, testQueue))

	var reader sync.WaitGroup

	done := make(chan struct{})

	reader.Go(func() { readWholeStates(t, statePath(dir, os.Getpid()), done) })

	for update := range testUpdates {
		counts := QueueCounts{
			QueueBacklog: &QueueBacklog{Pending: int64(update), Reserved: 0, Delayed: 0},
			Connection:   "redis",
			Scaling:      scaling.Auto,
			Workers:      0,
			Draining:     0,
		}

		err := session.State().Update(testQueue, func(p Part) Part { return p.Measure(counts) })
		if err != nil {
			t.Fatal(err)
		}
	}

	close(done)
	reader.Wait()

	part, _ := session.State().State().Find(testQueue)
	if part.State != PhaseRunning || part.Pending != testUpdates-1 {
		t.Fatalf("last state %+v, want running with %d pending", part, testUpdates-1)
	}

	err := session.Close()
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(dir)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtime directory after a clean close: %v, want it removed", err)
	}
}

func readWholeStates(t *testing.T, path string, done <-chan struct{}) {
	t.Helper()

	for {
		select {
		case <-done:
			return
		default:
		}

		raw, err := os.ReadFile(path) //nolint:gosec // G304: the test's own state file
		if err != nil {
			t.Errorf("read: %v", err)

			return
		}

		var state State

		err = json.Unmarshal(raw, &state)
		if err != nil || len(state.Parts) != 2 {
			t.Errorf("read %q: %v, want a whole state", raw, err)

			return
		}
	}
}

func TestWhatADeadCommandLeftIsNotRunningAndRemoved(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(testfs.ShortTempDir(t), "app")
	session := openSession(t, dir, testState(pidOfNoProcess, testServe))

	for _, file := range session.locks.files {
		err := file.Close()
		if err != nil {
			t.Fatal(err)
		}
	}

	states, err := commands(dir)
	if err != nil || len(states) != 0 {
		t.Fatalf("commands after the owner died: %v, %v; want none", states, err)
	}

	_, err = os.Stat(statePath(dir, session.State().State().PID))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file of the dead command: %v, want it removed", err)
	}

	_, err = os.Stat(session.socket)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control socket of the dead command: %v, want it removed", err)
	}

	next := openSession(t, dir, testState(os.Getpid(), testServe))

	err = next.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestALiveCommandWithADeadPIDButHeldLocksIsRunning(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(testfs.ShortTempDir(t), "app")
	session := openSession(t, dir, testState(pidOfNoProcess, testServe))

	states, err := commands(dir)
	if err != nil || len(states) != 1 {
		t.Fatalf("commands: %v, %v; want the one holding its locks", states, err)
	}

	err = session.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRestartRoutesNamesToTheirCommands(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(testfs.ShortTempDir(t), "app")
	asked := make(chan Request, 2)

	serveSession := openSession(t, dir, testState(os.Getpid(), testServe))
	serveSession.Serve(t.Context(), func(_ context.Context, req Request) Response {
		asked <- req

		return Response{OK: true, Parts: serveSession.State().State().Parts, Error: nil}
	})

	t.Cleanup(func() {
		err := serveSession.Close()
		if err != nil {
			t.Error(err)
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	parts, err := Restart(ctx, dir, []string{testServe})
	if err != nil || len(parts) != 1 || parts[0].Name != testServe {
		t.Fatalf("restart serve: %v, %v; want serve", parts, err)
	}

	if req := <-asked; req.Op != OpRestart || !slices.Equal(req.Names, []string{testServe}) {
		t.Fatalf("request %+v, want restart of serve", req)
	}

	_, err = Restart(ctx, dir, []string{"nope"})
	if !errors.Is(err, ErrUnknownPart) || !strings.Contains(err.Error(), testServe) {
		t.Fatalf("restart nope: %v, want ErrUnknownPart naming serve", err)
	}

	_, err = Restart(ctx, t.TempDir(), nil)
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("restart without a command: %v, want ErrNotRunning", err)
	}
}

func TestAFailedRequestCarriesItsCode(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(testfs.ShortTempDir(t), "app")
	session := openSession(t, dir, testState(os.Getpid(), testServe))
	session.Serve(t.Context(), func(context.Context, Request) Response {
		return Failed(fmt.Errorf("restart x: %w", ErrUnknownPart))
	})

	t.Cleanup(func() {
		err := session.Close()
		if err != nil {
			t.Error(err)
		}
	})

	_, err := call(t.Context(), dir, os.Getpid(), Request{Op: OpRestart, Names: []string{"x"}})

	var failure *RequestError
	if !errors.As(err, &failure) || failure.Code != CodeNotFound || !errors.Is(err, ErrUnknownPart) {
		t.Fatalf("call: %v, want a not_found failure", err)
	}
}

func TestTheRingLogKeepsTheNewestLinesWithinItsSize(t *testing.T) {
	t.Parallel()

	const limit = 1000

	dir := t.TempDir()

	log, err := openLog(dir, testQueue, limit)
	if err != nil {
		t.Fatal(err)
	}

	for line := range 1000 {
		_, err = log.Write([]byte("line " + strconv.Itoa(line) + "\n"))
		if err != nil {
			t.Fatal(err)
		}

		size := fileSize(t, logPath(dir, testQueue)) + fileSize(t, logPath(dir, testQueue)+rotatedSuffix)
		if size > 2*limit {
			t.Fatalf("log of %d bytes after line %d, want at most %d", size, line, 2*limit)
		}
	}

	tail, lines, err := OpenTail(dir, testQueue, 3)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"line 997", "line 998", "line 999"}; !slices.Equal(lines, want) {
		t.Fatalf("last lines %q, want %q", lines, want)
	}

	names, err := LogNames(dir)
	if err != nil || !slices.Equal(names, []string{testQueue}) {
		t.Fatalf("log names %v, %v; want %s", names, err, testQueue)
	}

	err = errors.Join(tail.Close(), log.remove())
	if err != nil {
		t.Fatal(err)
	}
}

func TestFollowSeesLinesAcrossARotation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	log, err := openLog(dir, testServe, 20)
	if err != nil {
		t.Fatal(err)
	}

	tail, _, err := OpenTail(dir, testServe, 0)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	want := []string{"first line", "second line", "third line"}
	got := make(chan string, len(want))

	go func() {
		_ = tail.Follow(ctx, time.Millisecond, func(line string) error {
			got <- line

			return nil
		})
	}()

	for _, line := range want {
		_, err = log.Write([]byte(line + "\n"))
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, line := range want {
		select {
		case seen := <-got:
			if seen != line {
				t.Fatalf("followed %q, want %q", seen, line)
			}
		case <-ctx.Done():
			t.Fatalf("no line %q followed", line)
		}
	}

	cancel()

	err = errors.Join(tail.Close(), log.remove())
	if err != nil {
		t.Fatal(err)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()

	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}

	if err != nil {
		t.Fatal(err)
	}

	return info.Size()
}
