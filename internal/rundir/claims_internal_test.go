//go:build unix

package rundir

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/procgroup/procstate"
)

const (
	testServer   = "0123456789abcdef0123456789abcdef01234567"
	raisedSuffix = "+"
	testOriginal = "orig"
)

var errOverlap = errors.New("two claims touched the setting at once")

type memorySetting struct {
	mu      sync.Mutex
	value   string
	busy    bool
	overlap bool
}

func (s *memorySetting) Get(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.value, nil
}

func (s *memorySetting) Set(_ context.Context, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.value = value

	return nil
}

func (s *memorySetting) enter() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.overlap = s.overlap || s.busy
	s.busy = true
}

func (s *memorySetting) leave() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.busy = false
}

func (s *memorySetting) current() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.value
}

// lockedSetting reports when two claims read or change the setting at once.
type lockedSetting struct {
	*memorySetting
}

func (s lockedSetting) Get(ctx context.Context) (string, error) {
	s.enter()
	defer s.leave()

	time.Sleep(time.Millisecond)

	return s.memorySetting.Get(ctx)
}

func (s lockedSetting) Set(ctx context.Context, value string) error {
	s.enter()
	defer s.leave()

	time.Sleep(time.Millisecond)

	return s.memorySetting.Set(ctx, value)
}

func raiseOnce(current string) string {
	if len(current) > 0 && current[len(current)-1:] == raisedSuffix {
		return current
	}

	return current + raisedSuffix
}

func claimsOf(t *testing.T, home string, pid int) Claims {
	t.Helper()

	claims, err := NewClaims(home, pid)
	if err != nil {
		t.Fatal(err)
	}

	return claims
}

// claimsOfExited are the claims of a process pid that started at start and
// has exited since, though another process may have reused its pid.
func claimsOfExited(t *testing.T, home string, pid int, start procstate.StartTime) Claims {
	t.Helper()

	return Claims{root: claimsOf(t, home, os.Getpid()).root, pid: pid, start: start}
}

func startOf(t *testing.T, pid int) procstate.StartTime {
	t.Helper()

	start, live, err := procstate.Started(pid)
	if err != nil || !live {
		t.Fatalf("Started(%d) = %v, %v, %v; want live", pid, start, live, err)
	}

	return start
}

func raise(t *testing.T, claims Claims, setting Setting) {
	t.Helper()

	err := claims.Raise(t.Context(), testServer, setting, raiseOnce)
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
}

func release(t *testing.T, claims Claims, setting Setting) Release {
	t.Helper()

	rel, err := claims.Release(t.Context(), testServer, setting)
	if err != nil {
		t.Fatalf("Release: %v", err)
	}

	return rel
}

func claimFiles(t *testing.T, home string) []string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(home, "*", claimsDir, "*", claimFilePrefix+"*"+claimFileSuffix))
	if err != nil {
		t.Fatal(err)
	}

	return files
}

func TestClaimsKeepOneFilePerProcessAndRestoreOnTheLastRelease(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	setting := &memorySetting{mu: sync.Mutex{}, value: testOriginal, busy: false, overlap: false}
	first, second := claimsOf(t, home, os.Getpid()), claimsOf(t, home, os.Getppid())

	raise(t, first, setting)
	raise(t, second, setting)

	if got := len(claimFiles(t, home)); got != 2 {
		t.Fatalf("claim files after two raises = %d, want 2", got)
	}

	raised := testOriginal + raisedSuffix

	rel := release(t, first, setting)
	if rel.Outcome != ReleaseShared || setting.current() != raised {
		t.Fatalf("first release = %+v leaving %q, want shared leaving %q", rel, setting.current(), raised)
	}

	rel = release(t, second, setting)
	if rel.Outcome != ReleaseRestored || setting.current() != testOriginal || len(claimFiles(t, home)) != 0 {
		t.Errorf("last release = %+v leaving %q and %v, want restored to %q and no claims",
			rel, setting.current(), claimFiles(t, home), testOriginal)
	}
}

func TestClaimsInheritAndDropTheClaimOfADeadProcess(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	setting := &memorySetting{mu: sync.Mutex{}, value: testOriginal, busy: false, overlap: false}

	raise(t, claimsOfExited(t, home, procstate.UnusedPID, 1), setting)
	wantInheritedFromTheDead(t, home, setting)
}

func wantInheritedFromTheDead(t *testing.T, home string, setting *memorySetting) {
	t.Helper()

	live := claimsOf(t, home, os.Getpid())
	raise(t, live, setting)

	if files := claimFiles(t, home); len(files) != 1 {
		t.Fatalf("claim files = %v, want only the live process's", files)
	}

	if rel := release(t, live, setting); rel.Outcome != ReleaseRestored || setting.current() != testOriginal {
		t.Errorf("release = %+v leaving %q, want restored to %q", rel, setting.current(), testOriginal)
	}
}

func TestClaimsTellAClaimantFromALaterProcessOnItsPid(t *testing.T) {
	t.Parallel()

	for name, pid := range map[string]int{"another pid": os.Getppid(), "its own pid": os.Getpid()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			home := t.TempDir()
			setting := &memorySetting{mu: sync.Mutex{}, value: testOriginal, busy: false, overlap: false}

			raise(t, claimsOfExited(t, home, pid, startOf(t, pid)+1), setting)
			wantInheritedFromTheDead(t, home, setting)
		})
	}
}

func TestClaimsCountAClaimWithoutAStartTimeAsDead(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	setting := &memorySetting{mu: sync.Mutex{}, value: testOriginal + raisedSuffix, busy: false, overlap: false}

	held, err := claimsOf(t, home, os.Getppid()).hold(testServer)
	if err != nil {
		t.Fatal(err)
	}

	err = errors.Join(
		writeJSONAtomic(held.path(os.Getppid()), claim{Original: testOriginal, Raised: setting.current()}),
		held.unlock(),
	)
	if err != nil {
		t.Fatal(err)
	}

	wantInheritedFromTheDead(t, home, setting)
}

func TestClaimsLeaveASettingSomeoneElseChanged(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	setting := &memorySetting{mu: sync.Mutex{}, value: testOriginal, busy: false, overlap: false}
	claims := claimsOf(t, home, os.Getpid())

	raise(t, claims, setting)

	err := setting.Set(t.Context(), "theirs")
	if err != nil {
		t.Fatal(err)
	}

	rel := release(t, claims, setting)
	if rel.Outcome != ReleaseChanged || rel.Current != "theirs" || setting.current() != "theirs" {
		t.Errorf("release = %+v leaving %q, want changed and left at %q", rel, setting.current(), "theirs")
	}
}

func TestClaimsDoNotClaimASettingTheyLeaveAsItIs(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	setting := &memorySetting{mu: sync.Mutex{}, value: "set" + raisedSuffix, busy: false, overlap: false}
	claims := claimsOf(t, home, os.Getpid())

	raise(t, claims, setting)

	if rel := release(t, claims, setting); rel.Outcome != ReleaseUnclaimed || setting.current() != "set+" {
		t.Errorf("release = %+v leaving %q, want unclaimed and untouched", rel, setting.current())
	}
}

func TestClaimsTakeTurnsOnOneServer(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	setting := lockedSetting{&memorySetting{mu: sync.Mutex{}, value: testOriginal, busy: false, overlap: false}}
	pids := []int{os.Getpid(), os.Getppid()}

	var claiming sync.WaitGroup

	for _, pid := range pids {
		claims := claimsOf(t, home, pid)

		claiming.Go(func() {
			for range 20 {
				_ = claims.Raise(context.Background(), testServer, setting, raiseOnce)
				_, _ = claims.Release(context.Background(), testServer, setting)
			}
		})
	}

	claiming.Wait()

	if setting.overlap {
		t.Error(errOverlap)
	}

	if setting.current() != testOriginal || len(claimFiles(t, home)) != 0 {
		t.Errorf("after every release the setting is %q with claims %v, want %q and none",
			setting.current(), claimFiles(t, home), testOriginal)
	}
}

func claimDirs(t *testing.T, claims Claims) []string {
	t.Helper()

	entries, err := os.ReadDir(claims.root)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

func TestClaimsRemoveTheDirectoryOfAServerNoProcessClaims(t *testing.T) {
	t.Parallel()

	setting := &memorySetting{mu: sync.Mutex{}, value: testOriginal, busy: false, overlap: false}
	claims := claimsOf(t, t.TempDir(), os.Getpid())

	raise(t, claims, setting)
	release(t, claims, setting)

	if dirs := claimDirs(t, claims); len(dirs) != 0 {
		t.Errorf("claims directories after the last release = %v, want none", dirs)
	}

	setting.value = "set" + raisedSuffix
	raise(t, claims, setting)

	if dirs := claimDirs(t, claims); len(dirs) != 0 {
		t.Errorf("claims directories after a raise that claims nothing = %v, want none", dirs)
	}
}

func TestClaimsReleaseRemovesTheUnclaimedDirectoriesOfOtherServers(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	setting := &memorySetting{mu: sync.Mutex{}, value: testOriginal, busy: false, overlap: false}
	claims := claimsOf(t, home, os.Getpid())

	addressed := filepath.Join(claims.root, escapeName("127.0.0.1:6379"))

	err := os.MkdirAll(addressed, dirMode)
	if err == nil {
		err = os.WriteFile(filepath.Join(addressed, claimLockName), nil, fileMode)
	}

	if err != nil {
		t.Fatal(err)
	}

	const crashedServer = "fedcba9876543210fedcba9876543210fedcba98"

	err = claimsOfExited(t, home, procstate.UnusedPID, 1).Raise(t.Context(), crashedServer, setting, raiseOnce)
	if err != nil {
		t.Fatal(err)
	}

	setting.value = testOriginal

	raise(t, claims, setting)
	release(t, claims, setting)

	if dirs := claimDirs(t, claims); len(dirs) != 1 || dirs[0] != escapeName(crashedServer) {
		t.Errorf("claims directories after a release = %v, want only %s, which still holds a claim",
			dirs, crashedServer)
	}
}

// goneSetting is the setting of a server that restarted since it was
// claimed.
type goneSetting struct{}

func (goneSetting) Get(context.Context) (string, error) { return "", ErrSettingGone }

func (goneSetting) Set(context.Context, string) error { return ErrSettingGone }

func TestClaimsDropTheClaimsOfAGoneServer(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	setting := &memorySetting{mu: sync.Mutex{}, value: testOriginal, busy: false, overlap: false}
	claims := claimsOf(t, home, os.Getpid())

	raise(t, claimsOfExited(t, home, procstate.UnusedPID, 1), setting)
	raise(t, claims, setting)

	rel, err := claims.Release(t.Context(), testServer, goneSetting{})
	if !errors.Is(err, ErrSettingGone) || rel.Outcome != ReleaseUnclaimed {
		t.Errorf("Release on a gone server = %+v, %v; want unclaimed and ErrSettingGone", rel, err)
	}

	if dirs := claimDirs(t, claims); len(dirs) != 0 {
		t.Errorf("claims directories after releasing a gone server = %v, want none", dirs)
	}
}

func TestClaimsNeedAnAbsoluteStateRoot(t *testing.T) {
	t.Parallel()

	_, err := NewClaims("state", os.Getpid())
	if err == nil {
		t.Error("NewClaims with a relative state root succeeded, want an error")
	}
}

func TestClaimsNotMadeByNewClaimsFailAndWriteNothing(t *testing.T) {
	t.Parallel()

	setting := &memorySetting{mu: sync.Mutex{}, value: testOriginal, busy: false, overlap: false}

	var unmade Claims

	err := unmade.Raise(t.Context(), testServer, setting, raiseOnce)
	if !errors.Is(err, ErrNoClaims) || setting.current() != testOriginal {
		t.Errorf("Raise on claims not made by NewClaims = %v leaving %q, want ErrNoClaims and %q untouched",
			err, setting.current(), testOriginal)
	}

	_, err = os.Stat(escapeName(testServer))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("claims not made by NewClaims touched %s in the working directory: %v", escapeName(testServer), err)
	}
}
