//go:build darwin

package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func probeDirEvent(t *testing.T, dir string, act func() error) uint32 {
	t.Helper()

	kq, err := unix.Kqueue()
	if err != nil {
		t.Fatalf("kqueue: %v", err)
	}
	defer unix.Close(kq)

	fd, err := unix.Open(dir, unix.O_EVTONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	defer unix.Close(fd)

	var change unix.Kevent_t
	unix.SetKevent(&change, fd, unix.EVFILT_VNODE, unix.EV_ADD|unix.EV_CLEAR)
	change.Fflags = unix.NOTE_WRITE | unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_EXTEND | unix.NOTE_ATTRIB | unix.NOTE_LINK

	_, err = unix.Kevent(kq, []unix.Kevent_t{change}, nil, nil)
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	err = act()
	if err != nil {
		t.Fatalf("act: %v", err)
	}

	events := make([]unix.Kevent_t, 4)
	timeout := unix.NsecToTimespec(int64(time.Second))

	n, err := unix.Kevent(kq, nil, events, &timeout)
	if err != nil {
		t.Fatalf("kevent: %v", err)
	}

	var flags uint32
	for _, ev := range events[:n] {
		flags |= ev.Fflags
	}

	return flags
}

func TestMeasureDirectoryEvents(t *testing.T) {
	if os.Getenv(measureEnv) != "1" {
		t.Skipf("set %s=1", measureEnv)
	}

	var rlimit unix.Rlimit
	_ = unix.Getrlimit(unix.RLIMIT_NOFILE, &rlimit)
	perProc, _ := unix.SysctlUint32("kern.maxfilesperproc")
	t.Logf("RLIMIT_NOFILE cur %d max %d; kern.maxfilesperproc %d", rlimit.Cur, rlimit.Max, perProc)

	dir := t.TempDir()
	existing := filepath.Join(dir, "a.php")
	tmp := filepath.Join(dir, "a.php.tmp")

	if err := os.WriteFile(existing, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		act  func() error
	}{
		{"create", func() error { return os.WriteFile(filepath.Join(dir, "b.php"), []byte("b"), 0o600) }},
		{"in-place truncate+write", func() error { return os.WriteFile(existing, []byte("bb"), 0o600) }},
		{"in-place same size", func() error { return os.WriteFile(existing, []byte("cc"), 0o600) }},
		{"append", func() error {
			f, err := os.OpenFile(existing, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_, err = f.WriteString("d")
			return errorsJoin(err, f.Close())
		}},
		{"chmod", func() error { return os.Chmod(existing, 0o644) }},
		{"atomic save", func() error {
			if err := os.WriteFile(tmp, []byte("eee"), 0o600); err != nil {
				return err
			}
			return os.Rename(tmp, existing)
		}},
		{"remove", func() error { return os.Remove(filepath.Join(dir, "b.php")) }},
	}

	for _, c := range cases {
		t.Logf("dir event for %-24s fflags %#x", c.name, probeDirEvent(t, dir, c.act))
	}
}

func errorsJoin(a, b error) error {
	if a != nil {
		return a
	}
	return b
}
