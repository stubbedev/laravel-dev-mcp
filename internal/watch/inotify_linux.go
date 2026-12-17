package watch

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	inotifyMask = unix.IN_CLOSE_WRITE | unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
		unix.IN_ONLYDIR | unix.IN_EXCL_UNLINK
	inotifyReadBuffer = 64 << 10
	inotifyNameOffset = unix.SizeofInotifyEvent
	inotifyMaskOffset = 4
	inotifyLenOffset  = 12
)

type inotifyEvent struct {
	wd   int32
	mask uint32
	name string
}

// inotifySource holds one inotify watch per watched directory. It asks for
// the events that end a write (close after writing, create, delete, rename),
// so a save written in chunks wakes it once, not once per write.
type inotifySource struct {
	settings

	file    *os.File
	mu      sync.Mutex
	dirs    map[int32]string
	wds     map[string]int32
	changes chan []string
	done    chan struct{}
	closing sync.Once
	err     error
}

func openSource(parsed settings) (*inotifySource, error) {
	descriptor, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, watchError("start watching", parsed.root, os.NewSyscallError("inotify_init1", err))
	}

	opened := &inotifySource{
		settings: parsed,
		file:     os.NewFile(uintptr(descriptor), "inotify"),
		mu:       sync.Mutex{},
		dirs:     make(map[int32]string),
		wds:      make(map[string]int32),
		changes:  make(chan []string),
		done:     make(chan struct{}),
		closing:  sync.Once{},
		err:      nil,
	}

	_, err = opened.watchTree(parsed.root)
	if err != nil {
		return nil, errors.Join(err, opened.file.Close())
	}

	go opened.read()

	return opened, nil
}

func (s *inotifySource) Changes() <-chan []string { return s.changes }

func (s *inotifySource) Err() error { return s.err }

func (s *inotifySource) Close() error {
	var err error

	s.closing.Do(func() {
		close(s.done)

		err = s.file.Close()
		if err != nil {
			err = fmt.Errorf("watch: close inotify for %s: %w", s.root, err)
		}
	})

	return err
}

func (s *inotifySource) read() {
	defer close(s.changes)

	buffer := make([]byte, inotifyReadBuffer)

	for {
		read, err := s.file.Read(buffer)
		if errors.Is(err, os.ErrClosed) {
			return
		}

		if err != nil {
			s.err = watchError("read events for", s.root, err)

			return
		}

		paths, err := s.handleAll(buffer[:read])
		if err != nil {
			s.err = err

			return
		}

		if len(paths) == 0 {
			continue
		}

		select {
		case s.changes <- paths:
		case <-s.done:
			return
		}
	}
}

func (s *inotifySource) handleAll(buffer []byte) ([]string, error) {
	var paths []string

	for len(buffer) >= inotifyNameOffset {
		nameLen := int(binary.NativeEndian.Uint32(buffer[inotifyLenOffset:]))
		event := inotifyEvent{
			wd:   int32(binary.NativeEndian.Uint32(buffer)), //nolint:gosec // the kernel's int32 watch descriptor
			mask: binary.NativeEndian.Uint32(buffer[inotifyMaskOffset:]),
			name: strings.TrimRight(string(buffer[inotifyNameOffset:inotifyNameOffset+nameLen]), "\x00"),
		}
		buffer = buffer[inotifyNameOffset+nameLen:]

		changed, err := s.handle(event)
		if err != nil {
			return nil, err
		}

		paths = append(paths, changed...)
	}

	return paths, nil
}

func (s *inotifySource) handle(event inotifyEvent) ([]string, error) {
	if event.mask&unix.IN_Q_OVERFLOW != 0 {
		return nil, watchError("read events for", s.root, errQueueOverflow)
	}

	if event.mask&unix.IN_IGNORED != 0 {
		s.forget(event.wd)

		return nil, nil
	}

	s.mu.Lock()
	dir, ok := s.dirs[event.wd]
	s.mu.Unlock()

	if !ok {
		return nil, nil
	}

	name := filepath.Join(dir, event.name)

	rel, err := s.rel(name)
	if err != nil {
		return nil, err
	}

	var paths []string
	if s.rules.reported(rel) {
		paths = append(paths, rel)
	}

	if event.mask&unix.IN_ISDIR == 0 {
		return paths, nil
	}

	found, err := s.followDir(event.mask, name, rel)

	return append(paths, found...), err
}

func (s *inotifySource) followDir(mask uint32, name, rel string) ([]string, error) {
	switch {
	case mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 && s.rules.watchedDir(rel):
		return s.watchTree(name)
	case mask&unix.IN_MOVED_FROM != 0:
		return nil, s.unwatchTree(name)
	default:
		return nil, nil
	}
}

func (s *inotifySource) watchTree(dir string) ([]string, error) {
	var found []string

	err := filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		if err != nil {
			return watchError("scan", name, err)
		}

		rel, err := s.rel(name)
		if err != nil {
			return err
		}

		if entry.IsDir() {
			if !s.rules.watchedDir(rel) {
				return filepath.SkipDir
			}

			err = s.add(name)
			if err != nil {
				return err
			}
		}

		if name != dir && s.rules.reported(rel) {
			found = append(found, rel)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("watch: walk %s: %w", dir, err)
	}

	return found, nil
}

func (s *inotifySource) add(dir string) error {
	var watchDescriptor int

	err := s.control(func(descriptor int) error {
		var err error

		watchDescriptor, err = unix.InotifyAddWatch(descriptor, dir, inotifyMask)

		return os.NewSyscallError("inotify_add_watch", err)
	})
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
		return nil
	}

	if err != nil {
		return watchError("add watch on", dir, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.dirs[int32(watchDescriptor)] = dir //nolint:gosec // the kernel's int32 watch descriptor
	s.wds[dir] = int32(watchDescriptor)  //nolint:gosec // the kernel's int32 watch descriptor

	return nil
}

func (s *inotifySource) unwatchTree(name string) error {
	for dir, watchDescriptor := range s.watchedWithin(name) {
		s.forget(watchDescriptor)

		err := s.control(func(descriptor int) error {
			//nolint:gosec // a watch descriptor the kernel returned
			_, err := unix.InotifyRmWatch(descriptor, uint32(watchDescriptor))

			return os.NewSyscallError("inotify_rm_watch", err)
		})
		if err != nil && !errors.Is(err, unix.EINVAL) {
			return watchError("remove watch on", dir, err)
		}
	}

	return nil
}

func (s *inotifySource) watchedWithin(name string) map[string]int32 {
	s.mu.Lock()
	defer s.mu.Unlock()

	gone := make(map[string]int32)

	for dir, wd := range s.wds {
		if within(dir, name) {
			gone[dir] = wd
		}
	}

	return gone
}

func (s *inotifySource) forget(watchDescriptor int32) {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir, ok := s.dirs[watchDescriptor]
	if !ok {
		return
	}

	delete(s.dirs, watchDescriptor)

	if s.wds[dir] == watchDescriptor {
		delete(s.wds, dir)
	}
}

func (s *inotifySource) control(call func(fd int) error) error {
	conn, err := s.file.SyscallConn()
	if err != nil {
		return fmt.Errorf("inotify descriptor: %w", err)
	}

	var callErr error

	err = conn.Control(func(descriptor uintptr) { callErr = call(int(descriptor)) })
	if err != nil {
		return fmt.Errorf("inotify descriptor: %w", err)
	}

	return callErr
}

func (s *inotifySource) watched() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	dirs := make([]string, 0, len(s.wds))
	for dir := range s.wds {
		dirs = append(dirs, dir)
	}

	return dirs
}
