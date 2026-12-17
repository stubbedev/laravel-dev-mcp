//go:build unix

// Package rundir is the state directory of the laraveld commands running
// for one app: where it lives, the per-part locks that keep two commands off
// one part, the state file and control socket of each command, and the logs
// of each part. The control sockets live apart, below a private per-user
// directory in /tmp, so their paths stay within the unix limit however deep
// the state directory is.
package rundir

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/stubbedev/laraveld/internal/truncate"
	"github.com/stubbedev/laraveld/version"
)

const (
	// StateHomeEnv is the XDG variable for the base of state directories.
	StateHomeEnv = "XDG_STATE_HOME"

	keyHexDigits = 16
	keyBaseBytes = 24
	keySeparator = "-"
	lockPrefix   = "lock."
	dirMode      = 0o700
	fileMode     = 0o600
	maxPIDBytes  = 24
	// userStateDir and stateDir make ~/.local/state, the XDG default of
	// StateHomeEnv.
	userStateDir = ".local"
	stateDir     = "state"
)

// ErrLocked is a runtime directory whose lock another process holds.
var ErrLocked = errors.New("already running")

// lockedError is ErrLocked for the lock at Path, held by PID; PID is 0 when
// the holder has not recorded it yet.
type lockedError struct {
	Path string
	PID  int
}

// Error names the lock and its holder.
func (e *lockedError) Error() string {
	if e.PID == 0 {
		return fmt.Sprintf("%s: %v", e.Path, ErrLocked)
	}

	return fmt.Sprintf("%s: %v as pid %d", e.Path, ErrLocked, e.PID)
}

// Unwrap returns ErrLocked.
func (*lockedError) Unwrap() error { return ErrLocked }

// StateHome is the base of state directories: $XDG_STATE_HOME when it is an
// absolute path, as the XDG spec requires, else ~/.local/state.
func StateHome(getenv func(string) string) (string, error) {
	if home := getenv(StateHomeEnv); filepath.IsAbs(home) {
		return home, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the state directory: %w", err)
	}

	return filepath.Join(home, userStateDir, stateDir), nil
}

// pathKey is the start of the SHA-256 of a path: a fixed size, so its hex
// form is always keyHexDigits long.
type pathKey [keyHexDigits / 2]byte

func keyOf(path string) pathKey {
	sum := sha256.Sum256([]byte(path))

	return pathKey(sum[:len(pathKey{})])
}

// String is the key's keyHexDigits hex digits.
func (k pathKey) String() string { return hex.EncodeToString(k[:]) }

// Dir is the runtime directory of the app at root below stateHome:
// laraveld/<base>-<key>, where base is the app directory's name cut to 24
// bytes and key is the pathKey of root's resolved path, so every path to one
// app names the same directory.
func Dir(stateHome, root string) (string, error) {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve the app root %s: %w", root, err)
	}

	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", fmt.Errorf("resolve the app root %s: %w", root, err)
	}

	key := truncate.UTF8(filepath.Base(resolved), keyBaseBytes) + keySeparator + keyOf(resolved).String()

	return filepath.Join(stateHome, version.Name, key), nil
}

// partLocks are the held locks of the parts one command runs.
type partLocks struct {
	files []*os.File
}

// acquire creates dir and takes the lock of every part in names without
// waiting, all or none, recording pid in each lock file. When another process
// holds one it returns a *lockedError.
func acquire(dir string, names []string, pid int) (*partLocks, error) {
	err := os.MkdirAll(dir, dirMode)
	if err != nil {
		return nil, fmt.Errorf("create the runtime directory: %w", err)
	}

	locks := &partLocks{files: make([]*os.File, 0, len(names))}

	for _, name := range names {
		file, err := lockPart(lockPath(dir, name), pid)
		if err != nil {
			return nil, errors.Join(err, locks.release())
		}

		locks.files = append(locks.files, file)
	}

	return locks, nil
}

// release removes the lock files and releases the locks.
func (l *partLocks) release() error {
	errs := make([]error, 0, len(l.files))

	for _, file := range l.files {
		errs = append(errs, removeFile(file.Name()), file.Close())
	}

	return errors.Join(errs...)
}

func lockPath(dir, name string) string {
	return filepath.Join(dir, lockPrefix+escapeName(name))
}

func escapeName(name string) string {
	return url.PathEscape(name)
}

func unescapeName(escaped string) (string, error) {
	name, err := url.PathUnescape(escaped)
	if err != nil {
		return "", fmt.Errorf("file name %s: %w", escaped, err)
	}

	return name, nil
}

func lockPart(path string, pid int) (*os.File, error) {
	file, err := lockFile(path, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return nil, err
	}

	err = record(file, strconv.Itoa(pid)+"\n")
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}

	return file, nil
}

// lockFile locks the file at path with the flock operation how, creating
// the file and its directory when they are missing. A file its holder
// removed while this process opened or waited on it is no longer the lock at
// path, so it locks anew. A lock another process holds is a *lockedError
// when how does not wait.
func lockFile(path string, how int) (*os.File, error) {
	dir := filepath.Dir(path)

	for {
		err := os.MkdirAll(dir, dirMode)
		if err != nil {
			return nil, fmt.Errorf("create the directory %s: %w", dir, err)
		}

		file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, fileMode) //nolint:gosec // G304: our own runtime file
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("open %s: %w", path, err)
		}

		current, err := lockedAt(file, path, how)
		if err != nil {
			return nil, errors.Join(err, file.Close())
		}

		if current {
			return file, nil
		}

		err = file.Close()
		if err != nil {
			return nil, fmt.Errorf("close %s: %w", path, err)
		}
	}
}

// lockedAt locks file with how and reports whether it is still the file at
// path.
func lockedAt(file *os.File, path string, how int) (bool, error) {
	var err error

	for {
		err = syscall.Flock(int(file.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}

	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, &lockedError{Path: path, PID: holder(file)}
	}

	if err != nil {
		return false, fmt.Errorf("lock %s: %w", path, err)
	}

	return stillAt(file, path)
}

func stillAt(file *os.File, path string) (bool, error) {
	opened, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", path, err)
	}

	named, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("stat %s: %w", path, err)
	}

	return os.SameFile(opened, named), nil
}

func lockFree(path string) (bool, error) {
	file, err := os.Open(path) //nolint:gosec // G304: our own runtime file
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("open %s: %w", path, err)
	}

	defer func() { _ = file.Close() }()

	err = syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("lock %s: %w", path, err)
	}

	return true, nil
}

func record(file *os.File, content string) error {
	err := file.Truncate(0)
	if err != nil {
		return fmt.Errorf("clear %s: %w", file.Name(), err)
	}

	_, err = file.WriteAt([]byte(content), 0)
	if err != nil {
		return fmt.Errorf("write %s: %w", file.Name(), err)
	}

	return nil
}

func removeFile(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}

	return nil
}

func removeEmptyDir(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTEMPTY) ||
		errors.Is(err, syscall.EEXIST) {
		return nil
	}

	return fmt.Errorf("remove %s: %w", path, err)
}

func holder(file *os.File) int {
	raw := make([]byte, maxPIDBytes)

	n, err := file.ReadAt(raw, 0)
	if n == 0 && err != nil {
		return 0
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw[:n])))
	if err != nil {
		return 0
	}

	return pid
}
