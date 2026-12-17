package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"syscall"

	"github.com/stubbedev/laraveld/internal/laravel"
)

const (
	defaultHost   = "127.0.0.1"
	maxPort       = 1<<16 - 1
	procRoot      = "/proc"
	procTCP       = "net/tcp"
	procTCP6      = "net/tcp6"
	tcpListen     = "0A"
	socketLink    = "socket:["
	procLocalAddr = 1
	procState     = 3
	procInode     = 9
)

var (
	errPortRange = errors.New("is not a port between 1 and " + strconv.Itoa(maxPort))
	errPortInUse = errors.New("is in use")
)

// resolvePort is the port a server listens on: flag when non-zero, else the
// first of keys env has a value for, else def.
func resolvePort(flag int, env func(string) string, keys []string, def int) (int, error) {
	if flag != 0 {
		return checkPort("--"+portFlag, flag)
	}

	for _, key := range keys {
		value := env(key)
		if value == "" {
			continue
		}

		port, err := strconv.Atoi(value)
		if err != nil {
			return 0, fmt.Errorf("%s=%q %w", key, value, errPortRange)
		}

		return checkPort(key, port)
	}

	return def, nil
}

func checkPort(source string, port int) (int, error) {
	if port < 1 || port > maxPort {
		return 0, fmt.Errorf("%s=%d %w", source, port, errPortRange)
	}

	return port, nil
}

func appEnv(lookup func(string) (string, bool), project *laravel.Project) func(string) string {
	return func(key string) string {
		if value, set := lookup(key); set {
			return value
		}

		return project.EnvOr(key, "")
	}
}

func environLookup(environ []string) func(string) (string, bool) {
	vars := make(map[string]string, len(environ))

	for _, entry := range environ {
		key, value, _ := strings.Cut(entry, "=")
		if _, seen := vars[key]; !seen {
			vars[key] = value
		}
	}

	return func(key string) (string, bool) {
		value, set := vars[key]

		return value, set
	}
}

func checkPortFree(ctx context.Context, host string, port int) error {
	address := net.JoinHostPort(host, strconv.Itoa(port))

	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
	if err == nil {
		closeErr := listener.Close()
		if closeErr != nil {
			return fmt.Errorf("release the probe of %s: %w", address, closeErr)
		}

		return nil
	}

	if !errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("listen on %s: %w", address, err)
	}

	holder, found := portHolder(os.DirFS(procRoot), port)
	if !found {
		return fmt.Errorf("%s %w", address, errPortInUse)
	}

	return fmt.Errorf("%s %w by %s", address, errPortInUse, holder)
}

func portHolder(proc fs.FS, port int) (string, bool) {
	inodes := listeningInodes(proc, port)
	if len(inodes) == 0 {
		return "", false
	}

	pids, err := fs.ReadDir(proc, ".")
	if err != nil {
		return "", false
	}

	for _, entry := range pids {
		_, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}

		if holdsSocket(proc, entry.Name(), inodes) {
			return describeProcess(proc, entry.Name()), true
		}
	}

	return "", false
}

func listeningInodes(proc fs.FS, port int) map[string]bool {
	inodes := map[string]bool{}

	for _, name := range [...]string{procTCP, procTCP6} {
		table, err := fs.ReadFile(proc, name)
		if err != nil {
			continue
		}

		for line := range strings.Lines(string(table)) {
			fields := strings.Fields(line)
			if len(fields) <= procInode || fields[procState] != tcpListen {
				continue
			}

			_, hexPort, _ := strings.Cut(fields[procLocalAddr], ":")

			local, err := strconv.ParseUint(hexPort, 16, 16)
			if err == nil && int(local) == port {
				inodes[fields[procInode]] = true
			}
		}
	}

	return inodes
}

func holdsSocket(proc fs.FS, pid string, inodes map[string]bool) bool {
	dir := path.Join(pid, "fd")

	fds, err := fs.ReadDir(proc, dir)
	if err != nil {
		return false
	}

	for _, fd := range fds {
		target, err := fs.ReadLink(proc, path.Join(dir, fd.Name()))
		if err != nil {
			continue
		}

		inode, isSocket := strings.CutPrefix(target, socketLink)
		if isSocket && inodes[strings.TrimSuffix(inode, "]")] {
			return true
		}
	}

	return false
}

func describeProcess(proc fs.FS, pid string) string {
	raw, err := fs.ReadFile(proc, path.Join(pid, "cmdline"))
	if err != nil {
		return "pid " + pid
	}

	cmdline := strings.ReplaceAll(strings.TrimRight(string(raw), "\x00"), "\x00", " ")
	if cmdline == "" {
		return "pid " + pid
	}

	return "pid " + pid + " (" + cmdline + ")"
}
