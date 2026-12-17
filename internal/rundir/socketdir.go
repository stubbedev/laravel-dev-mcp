//go:build unix

package rundir

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/stubbedev/laraveld/version"
)

// socketBase is literally /tmp: os.TempDir is too long for a unix socket
// path on macOS.
const socketBase = "/tmp"

var errUnsafeSocketRoot = errors.New("is not a private directory of this user")

type socketRoot struct {
	path string
	uid  int
}

func userSocketRoot() socketRoot {
	uid := os.Getuid()

	return socketRoot{path: filepath.Join(socketBase, version.Name+keySeparator+strconv.Itoa(uid)), uid: uid}
}

func (r socketRoot) ensure() (string, error) {
	err := os.Mkdir(r.path, dirMode)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("create the control socket directory %s: %w", r.path, err)
	}

	info, err := os.Lstat(r.path)
	if err != nil {
		return "", fmt.Errorf("check the control socket directory %s: %w", r.path, err)
	}

	problem := r.problem(info)
	if problem != "" {
		return "", fmt.Errorf("control socket directory %s %w: %s", r.path, errUnsafeSocketRoot, problem)
	}

	return r.path, nil
}

func (r socketRoot) problem(info fs.FileInfo) string {
	if info.Mode()&fs.ModeSymlink != 0 {
		return "it is a symlink"
	}

	if !info.IsDir() {
		return "it is not a directory"
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "its owner is unknown"
	}

	if int64(stat.Uid) != int64(r.uid) {
		return fmt.Sprintf("it is owned by uid %d, not %d", stat.Uid, r.uid)
	}

	if info.Mode() != fs.ModeDir|dirMode {
		return fmt.Sprintf("it has mode %s, not %s", info.Mode(), fs.ModeDir|dirMode)
	}

	return ""
}

func (r socketRoot) socketDir(dir string) (string, error) {
	root, err := r.ensure()
	if err != nil {
		return "", err
	}

	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("resolve the runtime directory %s: %w", dir, err)
	}

	return filepath.Join(root, keyOf(resolved).String()), nil
}

func socketPath(dir string, pid int) (string, error) {
	sockets, err := userSocketRoot().socketDir(dir)
	if err != nil {
		return "", err
	}

	path := filepath.Join(sockets, pidFileName(socketPrefix, pid, socketSuffix))
	if len(path) > maxSocketPath {
		return "", fmt.Errorf("control socket %s %w (%d bytes)", path, errLongPath, maxSocketPath)
	}

	return path, nil
}
