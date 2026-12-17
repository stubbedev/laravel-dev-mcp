//go:build unix

package rundir

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const deepStateLevels = 30

func TestADeepStateHomeAnswersControlRequests(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), strings.Repeat("deep/", deepStateLevels), "app")
	if len(dir) <= maxSocketPath {
		t.Fatalf("runtime directory %s is not deeper than a unix socket path may be", dir)
	}

	session := openSession(t, dir, testState(os.Getpid(), testServe))
	session.Serve(t.Context(), func(context.Context, Request) Response {
		return Response{OK: true, Parts: session.State().State().Parts, Error: nil}
	})

	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	parts, err := Restart(ctx, dir, nil)
	if err != nil || len(parts) != 1 || parts[0].Name != testServe {
		t.Fatalf("restart: %v, %v; want serve", parts, err)
	}

	socket := session.socket

	err = session.Close()
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(filepath.Dir(socket))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control socket directory after a clean close: %v, want it removed", err)
	}
}

func TestAnUnsafeSocketRootIsRefused(t *testing.T) {
	t.Parallel()

	cases := map[string]func(t *testing.T, path string) socketRoot{
		"wrong mode": func(t *testing.T, path string) socketRoot {
			t.Helper()

			mkdirMode(t, path, 0o755)

			return socketRoot{path: path, uid: os.Getuid()}
		},
		"wrong owner": func(t *testing.T, path string) socketRoot {
			t.Helper()

			mkdirMode(t, path, dirMode)

			return socketRoot{path: path, uid: os.Getuid() + 1}
		},
		"symlink": func(t *testing.T, path string) socketRoot {
			t.Helper()

			target := filepath.Join(t.TempDir(), "target")
			mkdirMode(t, target, dirMode)

			err := os.Symlink(target, path)
			if err != nil {
				t.Fatal(err)
			}

			return socketRoot{path: path, uid: os.Getuid()}
		},
		"file": func(t *testing.T, path string) socketRoot {
			t.Helper()

			err := os.WriteFile(path, nil, fileMode)
			if err != nil {
				t.Fatal(err)
			}

			return socketRoot{path: path, uid: os.Getuid()}
		},
	}

	for name, unsafe := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "sockets")

			_, err := unsafe(t, path).ensure()
			if !errors.Is(err, errUnsafeSocketRoot) || !strings.Contains(err.Error(), path) {
				t.Fatalf("ensure: %v, want it refused naming %s", err, path)
			}
		})
	}
}

func TestASocketRootIsCreatedPrivate(t *testing.T) {
	t.Parallel()

	root := socketRoot{path: filepath.Join(t.TempDir(), "sockets"), uid: os.Getuid()}

	for range 2 {
		path, err := root.ensure()
		if err != nil || path != root.path {
			t.Fatalf("ensure: %s, %v; want %s", path, err, root.path)
		}
	}

	info, err := os.Lstat(root.path)
	if err != nil || info.Mode().Perm() != dirMode {
		t.Fatalf("socket root: %v, %v; want mode %o", info, err, dirMode)
	}
}

func mkdirMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()

	err := os.Mkdir(path, mode)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Chmod(path, mode)
	if err != nil {
		t.Fatal(err)
	}
}
