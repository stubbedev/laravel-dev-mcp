package watch

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/stubbedev/laraveld/internal/clock"
)

const (
	vnodeChanges = unix.NOTE_WRITE | unix.NOTE_EXTEND | unix.NOTE_DELETE | unix.NOTE_RENAME
	wakeIdent    = 0
	keventBatch  = 64
)

type kqueueVnodes struct {
	kq     int
	buffer []unix.Kevent_t
}

//nolint:ireturn // the platform's notifier is chosen here
func newNotifier(notify func(Notice)) (notifier, error) {
	var limit unix.Rlimit

	err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit)
	if err != nil {
		return nil, fmt.Errorf("read the open-file limit: %w", err)
	}

	queue, err := newKqueueVnodes()
	if err != nil {
		return nil, err
	}

	return newBudgetNotifier(budgetNotifierConfig{
		vnodes:    queue,
		openFiles: limit.Cur,
		clock:     clock.System{},
		notify:    notify,
	}), nil
}

func newKqueueVnodes() (*kqueueVnodes, error) {
	queue, err := unix.Kqueue()
	if err != nil {
		return nil, fmt.Errorf("kqueue: %w", err)
	}

	unix.CloseOnExec(queue)

	err = register(queue, unix.Kevent_t{
		Ident:  wakeIdent,
		Filter: unix.EVFILT_USER,
		Flags:  unix.EV_ADD | unix.EV_CLEAR,
		Fflags: 0,
		Data:   0,
		Udata:  nil,
	})
	if err != nil {
		return nil, errors.Join(err, unix.Close(queue))
	}

	return &kqueueVnodes{kq: queue, buffer: make([]unix.Kevent_t, keventBatch)}, nil
}

func register(kq int, change unix.Kevent_t) error {
	_, err := unix.Kevent(kq, []unix.Kevent_t{change}, nil, nil)
	if err != nil {
		return fmt.Errorf("kevent register %d: %w", change.Ident, err)
	}

	return nil
}

func (k *kqueueVnodes) watch(name string) (vnode, error) {
	descriptor, err := unix.Open(name, unix.O_EVTONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", name, err)
	}

	var change unix.Kevent_t

	unix.SetKevent(&change, descriptor, unix.EVFILT_VNODE, unix.EV_ADD|unix.EV_CLEAR)
	change.Fflags = vnodeChanges

	err = register(k.kq, change)
	if err != nil {
		return 0, errors.Join(fmt.Errorf("watch %s: %w", name, err), unix.Close(descriptor))
	}

	return vnode(descriptor), nil
}

func (*kqueueVnodes) unwatch(node vnode) error {
	err := unix.Close(int(node))
	if err != nil {
		return fmt.Errorf("close vnode %d: %w", node, err)
	}

	return nil
}

func (k *kqueueVnodes) read() ([]vnode, error) {
	for {
		count, err := unix.Kevent(k.kq, nil, k.buffer, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("kevent read: %w", err)
		}

		fired := make([]vnode, 0, count)

		for _, event := range k.buffer[:count] {
			if event.Filter == unix.EVFILT_USER {
				return nil, errWoken
			}

			fired = append(fired, vnode(event.Ident)) //nolint:gosec // idents are int descriptors
		}

		return fired, nil
	}
}

func (k *kqueueVnodes) wake() error {
	return register(k.kq, unix.Kevent_t{
		Ident:  wakeIdent,
		Filter: unix.EVFILT_USER,
		Flags:  0,
		Fflags: unix.NOTE_TRIGGER,
		Data:   0,
		Udata:  nil,
	})
}

func (k *kqueueVnodes) close() error {
	err := unix.Close(k.kq)
	if err != nil {
		return fmt.Errorf("close kqueue: %w", err)
	}

	return nil
}
