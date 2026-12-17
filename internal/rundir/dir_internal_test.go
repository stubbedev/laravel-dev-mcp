//go:build unix

package rundir

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stubbedev/laraveld/version"
)

func TestDirIsStablePerRealPath(t *testing.T) {
	t.Parallel()

	state := t.TempDir()
	root := filepath.Join(t.TempDir(), "shop")

	err := os.Mkdir(root, dirMode)
	if err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(t.TempDir(), "link")

	err = os.Symlink(root, link)
	if err != nil {
		t.Fatal(err)
	}

	direct, err := Dir(state, root)
	if err != nil {
		t.Fatal(err)
	}

	linked, err := Dir(state, link)
	if err != nil {
		t.Fatal(err)
	}

	key := filepath.Base(direct)
	if direct != linked || filepath.Dir(direct) != filepath.Join(state, version.Name) ||
		!strings.HasPrefix(key, "shop"+keySeparator) || len(key) != len("shop"+keySeparator)+keyHexDigits {
		t.Fatalf("dirs %s and %s, want one shop-<16 hex> below %s", direct, linked, state)
	}
}

func TestStateHomeIgnoresARelativeXDGStateHome(t *testing.T) {
	t.Parallel()

	abs := t.TempDir()

	got, err := StateHome(func(string) string { return abs })
	if err != nil || got != abs {
		t.Fatalf("absolute: %s, %v; want %s", got, err, abs)
	}

	got, err = StateHome(func(string) string { return "relative" })
	if err != nil || !strings.HasSuffix(got, filepath.Join(userStateDir, stateDir)) {
		t.Fatalf("relative: %s, %v; want ~/%s", got, err, filepath.Join(userStateDir, stateDir))
	}
}

func TestAPartLockedByAnotherCommandIsRefusedWithTheHoldersPID(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "app")

	first, err := acquire(dir, []string{testServe, "queue:default"}, 4100)
	if err != nil {
		t.Fatal(err)
	}

	_, err = acquire(dir, []string{"ws", testServe}, 4200)

	var locked *lockedError
	if !errors.As(err, &locked) || !errors.Is(err, ErrLocked) || locked.PID != 4100 {
		t.Fatalf("second acquire: %v, want ErrLocked held by 4100", err)
	}

	other, err := acquire(dir, []string{"ws"}, 4200)
	if err != nil {
		t.Fatalf("acquire a part nobody holds: %v; the failed acquire must not keep ws", err)
	}

	err = errors.Join(first.release(), other.release())
	if err != nil {
		t.Fatal(err)
	}

	again, err := acquire(dir, []string{testServe}, 4300)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}

	err = again.release()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAPartLockRecreatesTheRuntimeDirectoryAnotherCommandRemoved(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "app")

	file, err := lockPart(lockPath(dir, testServe), 4100)
	if err != nil {
		t.Fatalf("lock a part in a removed runtime directory: %v", err)
	}

	err = errors.Join(removeFile(file.Name()), file.Close())
	if err != nil {
		t.Fatal(err)
	}
}

func TestDirCutsALongAppName(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), strings.Repeat("långt-namn-", 8))

	err := os.Mkdir(root, dirMode)
	if err != nil {
		t.Fatal(err)
	}

	dir, err := Dir(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}

	base := filepath.Base(dir)
	if len(base) > keyBaseBytes+len(keySeparator)+keyHexDigits || !utf8.ValidString(base) {
		t.Fatalf("dir name %q is not cut to %d bytes of valid UTF-8 plus the key", base, keyBaseBytes)
	}
}
