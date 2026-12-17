package watch

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	coreServicesPath   = "/System/Library/Frameworks/CoreServices.framework/CoreServices"
	coreFoundationPath = "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation"
	libSystemPath      = "/usr/lib/libSystem.B.dylib"

	eventIDSinceNow       = ^uint64(0)
	streamLatencySeconds  = 0.1
	createFlagFileEvents  = 0x10
	eventFlagMustScanDirs = 0x1
	eventFlagUserDropped  = 0x2
	eventFlagKernelDrop   = 0x4
	eventFlagsRescan      = eventFlagMustScanDirs | eventFlagUserDropped | eventFlagKernelDrop
	cfStringEncodingUTF8  = 0x08000100
	maxExclusionPaths     = 8
	dispatchQueueLabel    = "dev.stubbe.laraveld.watch"
)

var (
	errStreamCreate = errors.New("FSEventStreamCreate returned no stream")
	errStreamStart  = errors.New("FSEventStreamStart failed")
	errExclusions   = errors.New("FSEventStreamSetExclusionPaths failed")
)

type streamContext struct {
	version         int
	info            uintptr
	retain          uintptr
	release         uintptr
	copyDescription uintptr
}

type coreServices struct {
	arrayCallbacks uintptr

	cfStringCreate func(allocator uintptr, text string, encoding uint32) uintptr
	cfArrayCreate  func(allocator uintptr, values *uintptr, count int, callbacks uintptr) uintptr
	cfRelease      func(ref uintptr)

	streamCreate func(
		allocator, callback uintptr, context *streamContext, paths uintptr, since uint64, latency float64, flags uint32,
	) uintptr
	streamSetExclusions func(stream, paths uintptr) bool
	streamSetQueue      func(stream, queue uintptr)
	streamStart         func(stream uintptr) bool
	streamFlush         func(stream uintptr)
	streamStop          func(stream uintptr)
	streamInvalidate    func(stream uintptr)
	streamRelease       func(stream uintptr)

	queueCreate func(label string, attributes uintptr) uintptr
	release     func(object uintptr)
}

//nolint:gochecknoglobals // the frameworks are loaded once per process
var loadCoreServices = sync.OnceValues(func() (*coreServices, error) {
	libraries := []string{coreServicesPath, coreFoundationPath, libSystemPath}
	handles := make(map[string]uintptr, len(libraries))

	for _, path := range libraries {
		handle, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", path, err)
		}

		handles[path] = handle
	}

	callbacks, err := purego.Dlsym(handles[coreFoundationPath], "kCFTypeArrayCallBacks")
	if err != nil {
		return nil, fmt.Errorf("find kCFTypeArrayCallBacks: %w", err)
	}

	loaded := &coreServices{
		arrayCallbacks:      callbacks,
		cfStringCreate:      nil,
		cfArrayCreate:       nil,
		cfRelease:           nil,
		streamCreate:        nil,
		streamSetExclusions: nil,
		streamSetQueue:      nil,
		streamStart:         nil,
		streamFlush:         nil,
		streamStop:          nil,
		streamInvalidate:    nil,
		streamRelease:       nil,
		queueCreate:         nil,
		release:             nil,
	}

	purego.RegisterLibFunc(&loaded.cfStringCreate, handles[coreFoundationPath], "CFStringCreateWithCString")
	purego.RegisterLibFunc(&loaded.cfArrayCreate, handles[coreFoundationPath], "CFArrayCreate")
	purego.RegisterLibFunc(&loaded.cfRelease, handles[coreFoundationPath], "CFRelease")
	purego.RegisterLibFunc(&loaded.streamCreate, handles[coreServicesPath], "FSEventStreamCreate")
	purego.RegisterLibFunc(&loaded.streamSetExclusions, handles[coreServicesPath], "FSEventStreamSetExclusionPaths")
	purego.RegisterLibFunc(&loaded.streamSetQueue, handles[coreServicesPath], "FSEventStreamSetDispatchQueue")
	purego.RegisterLibFunc(&loaded.streamStart, handles[coreServicesPath], "FSEventStreamStart")
	purego.RegisterLibFunc(&loaded.streamFlush, handles[coreServicesPath], "FSEventStreamFlushSync")
	purego.RegisterLibFunc(&loaded.streamStop, handles[coreServicesPath], "FSEventStreamStop")
	purego.RegisterLibFunc(&loaded.streamInvalidate, handles[coreServicesPath], "FSEventStreamInvalidate")
	purego.RegisterLibFunc(&loaded.streamRelease, handles[coreServicesPath], "FSEventStreamRelease")
	purego.RegisterLibFunc(&loaded.queueCreate, handles[libSystemPath], "dispatch_queue_create")
	purego.RegisterLibFunc(&loaded.release, handles[libSystemPath], "dispatch_release")

	return loaded, nil
})

// streams maps the info pointer every stream is created with to its source,
// so one callback, created once, serves every stream: purego never frees a
// callback.
type streams struct {
	mu      sync.Mutex
	next    uintptr
	sources map[uintptr]*fseventsSource
}

//nolint:gochecknoglobals // the one callback every stream shares
var (
	openStreams    = &streams{mu: sync.Mutex{}, next: 0, sources: make(map[uintptr]*fseventsSource)}
	streamCallback = sync.OnceValue(func() uintptr { return purego.NewCallback(openStreams.deliver) })
)

func (s *streams) add(source *fseventsSource) uintptr {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.next++
	s.sources[s.next] = source

	return s.next
}

func (s *streams) remove(id uintptr) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.sources, id)
}

func (s *streams) deliver(_, info uintptr, count uint, paths **byte, flags *uint32, _ uintptr) {
	s.mu.Lock()
	source, ok := s.sources[info]
	s.mu.Unlock()

	if !ok || count == 0 {
		return
	}

	names := unsafe.Slice(paths, count) //nolint:gosec // FSEvents passes count C strings
	marks := unsafe.Slice(flags, count) //nolint:gosec // and count flags

	changed := make([]string, 0, count)
	for i, name := range names {
		changed = append(changed, source.report(cString(name), marks[i])...)
	}

	source.add(changed)
}

func cString(start *byte) string {
	length := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(start), length)) != 0 { //nolint:gosec // a NUL-terminated C string
		length++
	}

	return string(unsafe.Slice(start, length)) //nolint:gosec // the bytes before its NUL
}

// fseventsSource is one FSEvents stream over the whole root: the kernel
// reports every change below it with no descriptor per directory or file,
// coalesced over streamLatencySeconds so a burst wakes it once. The first
// excluded directories, up to the eight FSEvents takes, are left out by the
// kernel; the rules filter the rest.
type fseventsSource struct {
	settings

	api     *coreServices
	id      uintptr
	stream  uintptr
	queue   uintptr
	started bool
	mu      sync.Mutex
	pending []string
	wake    chan struct{}
	changes chan []string
	done    chan struct{}
	closing sync.Once
}

func openSource(parsed settings) (*fseventsSource, error) {
	api, err := loadCoreServices()
	if err != nil {
		return nil, watchError("start watching", parsed.root, err)
	}

	opened := &fseventsSource{
		settings: parsed,
		api:      api,
		id:       0,
		stream:   0,
		queue:    0,
		started:  false,
		mu:       sync.Mutex{},
		pending:  nil,
		wake:     make(chan struct{}, 1),
		changes:  make(chan []string),
		done:     make(chan struct{}),
		closing:  sync.Once{},
	}

	opened.id = openStreams.add(opened)

	err = opened.start()
	if err != nil {
		return nil, errors.Join(watchError("start watching", parsed.root, err), opened.Close())
	}

	go opened.forward()

	return opened, nil
}

func (s *fseventsSource) Changes() <-chan []string { return s.changes }

func (*fseventsSource) Err() error { return nil }

func (s *fseventsSource) Close() error {
	s.closing.Do(func() {
		close(s.done)

		if s.started {
			s.api.streamFlush(s.stream)
			s.api.streamStop(s.stream)
		}

		if s.stream != 0 {
			s.api.streamInvalidate(s.stream)
			s.api.streamRelease(s.stream)
		}

		if s.queue != 0 {
			s.api.release(s.queue)
		}

		openStreams.remove(s.id)
	})

	return nil
}

func (s *fseventsSource) start() error {
	paths := s.cfArray([]string{s.root})
	defer s.api.cfRelease(paths)

	context := &streamContext{version: 0, info: s.id, retain: 0, release: 0, copyDescription: 0}

	s.stream = s.api.streamCreate(0, streamCallback(), context, paths, eventIDSinceNow, streamLatencySeconds,
		createFlagFileEvents)
	if s.stream == 0 {
		return errStreamCreate
	}

	excluded := make([]string, 0, maxExclusionPaths)
	for _, prefix := range s.rules.excludePrefix[:min(len(s.rules.excludePrefix), maxExclusionPaths)] {
		excluded = append(excluded, filepath.Join(s.root, filepath.FromSlash(prefix)))
	}

	if len(excluded) > 0 {
		exclusions := s.cfArray(excluded)
		set := s.api.streamSetExclusions(s.stream, exclusions)
		s.api.cfRelease(exclusions)

		if !set {
			return errExclusions
		}
	}

	s.queue = s.api.queueCreate(dispatchQueueLabel, 0)
	s.api.streamSetQueue(s.stream, s.queue)

	s.started = s.api.streamStart(s.stream)
	if !s.started {
		return errStreamStart
	}

	return nil
}

func (s *fseventsSource) cfArray(values []string) uintptr {
	refs := make([]uintptr, len(values))
	for i, value := range values {
		refs[i] = s.api.cfStringCreate(0, value, cfStringEncodingUTF8)
	}

	array := s.api.cfArrayCreate(0, &refs[0], len(refs), s.api.arrayCallbacks)

	for _, ref := range refs {
		s.api.cfRelease(ref)
	}

	return array
}

func (s *fseventsSource) report(name string, flags uint32) []string {
	rel, err := s.rel(name)
	if err != nil || !filepath.IsLocal(rel) {
		return nil
	}

	if flags&eventFlagsRescan != 0 {
		return s.rules.affected(rel)
	}

	if s.rules.reported(rel) {
		return []string{rel}
	}

	return nil
}

func (s *fseventsSource) add(paths []string) {
	if len(paths) == 0 {
		return
	}

	s.mu.Lock()
	s.pending = append(s.pending, paths...)
	s.mu.Unlock()

	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *fseventsSource) forward() {
	defer close(s.changes)

	for {
		select {
		case <-s.done:
			return
		case <-s.wake:
		}

		s.mu.Lock()
		paths := s.pending
		s.pending = nil
		s.mu.Unlock()

		select {
		case s.changes <- paths:
		case <-s.done:
			return
		}
	}
}
