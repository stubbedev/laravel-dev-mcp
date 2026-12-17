//go:build unix

package rundir

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// LogSize is how many bytes of output a part's log keeps at most.
const LogSize = 2 << 20

const (
	logsDir       = "logs"
	logSuffix     = ".log"
	rotatedSuffix = ".1"
	logFileSize   = LogSize / 2
)

// RingLog is a part's log: the newest output, at most LogSize bytes, in two
// files of which the older is dropped when the newer is full. It is safe for
// concurrent use.
type RingLog struct {
	mu    sync.Mutex
	path  string
	file  *os.File
	size  int
	limit int
}

func openLog(dir, name string, limit int) (*RingLog, error) {
	path := logPath(dir, name)

	err := os.MkdirAll(filepath.Dir(path), dirMode)
	if err != nil {
		return nil, fmt.Errorf("create the log directory: %w", err)
	}

	err = errors.Join(removeFile(path+rotatedSuffix), removeFile(path))
	if err != nil {
		return nil, err
	}

	file, err := createLogFile(path)
	if err != nil {
		return nil, err
	}

	return &RingLog{mu: sync.Mutex{}, path: path, file: file, size: 0, limit: limit}, nil
}

// Write appends output, first moving a full file aside so the newest output
// always survives.
func (r *RingLog) Write(output []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	accepted := len(output)
	kept := output[max(0, len(output)-r.limit):]

	if r.size+len(kept) > r.limit {
		err := r.rotate()
		if err != nil {
			return 0, err
		}
	}

	written, err := r.file.Write(kept)
	r.size += written

	if err != nil {
		return 0, fmt.Errorf("write %s: %w", r.path, err)
	}

	return accepted, nil
}

// Close closes the log and keeps its output for the next OpenTail.
func (r *RingLog) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.closeFile()
}

func (r *RingLog) rotate() error {
	err := r.closeFile()
	if err != nil {
		return err
	}

	err = os.Rename(r.path, r.path+rotatedSuffix)
	if err != nil {
		return fmt.Errorf("rotate %s: %w", r.path, err)
	}

	r.file, err = createLogFile(r.path)
	r.size = 0

	return err
}

func (r *RingLog) closeFile() error {
	err := r.file.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", r.path, err)
	}

	return nil
}

func createLogFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode) //nolint:gosec // G304: our own log
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", path, err)
	}

	return file, nil
}

func logPath(dir, name string) string {
	return filepath.Join(dir, logsDir, escapeName(name)+logSuffix)
}

// LogNames are the parts that left a log in dir, sorted.
func LogNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(dir, logsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read the log directory: %w", err)
	}

	var names []string

	for _, entry := range entries {
		escaped, ok := strings.CutSuffix(entry.Name(), logSuffix)
		if !ok {
			continue
		}

		name, err := unescapeName(escaped)
		if err != nil {
			return nil, err
		}

		names = append(names, name)
	}

	slices.Sort(names)

	return names, nil
}

// Tail is a reader of a part's log positioned at its end.
type Tail struct {
	path    string
	file    *os.File
	reader  *bufio.Reader
	pending string
}

// OpenTail opens the log of the part name in dir and returns up to the last
// limit lines of it, limit < 0 for all, and a Tail at the end of what was
// read. A part without a log wraps fs.ErrNotExist.
func OpenTail(dir, name string, limit int) (*Tail, []string, error) {
	path := logPath(dir, name)

	older, err := os.ReadFile(path + rotatedSuffix) //nolint:gosec // G304: our own log
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("read %s: %w", path+rotatedSuffix, err)
	}

	file, err := os.Open(path) //nolint:gosec // G304: our own log
	if err != nil {
		return nil, nil, fmt.Errorf("open the log of %s: %w", name, err)
	}

	tail := &Tail{path: path, file: file, reader: bufio.NewReader(file), pending: ""}

	lines := splitLines(string(older))

	newer, err := tail.read()
	if err != nil {
		return nil, nil, errors.Join(err, tail.Close())
	}

	lines = append(lines, newer...)
	if limit >= 0 {
		lines = lines[max(0, len(lines)-limit):]
	}

	return tail, lines, nil
}

// Follow calls emit with every complete line written to the log from now
// on, checking for more every interval, until ctx ends or emit fails.
func (t *Tail) Follow(ctx context.Context, every time.Duration, emit func(string) error) error {
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		current, err := stillAt(t.file, t.path)
		if err != nil {
			return err
		}

		lines, err := t.read()
		if err != nil {
			return err
		}

		for _, line := range lines {
			err = emit(line)
			if err != nil {
				return err
			}
		}

		if !current {
			err = t.reopen(emit)
			if err != nil {
				return err
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Close closes the log file.
func (t *Tail) Close() error {
	err := t.file.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", t.path, err)
	}

	return nil
}

func (t *Tail) read() ([]string, error) {
	var lines []string

	for {
		chunk, err := t.reader.ReadString('\n')
		if errors.Is(err, io.EOF) {
			t.pending += chunk

			return lines, nil
		}

		if err != nil {
			return nil, fmt.Errorf("read %s: %w", t.path, err)
		}

		lines = append(lines, t.pending+strings.TrimSuffix(chunk, "\n"))
		t.pending = ""
	}
}

func (t *Tail) reopen(emit func(string) error) error {
	file, err := os.Open(t.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("open %s: %w", t.path, err)
	}

	err = t.emitSkipped(file, emit)
	if err != nil {
		return errors.Join(err, file.Close())
	}

	err = t.file.Close()
	t.file, t.reader = file, bufio.NewReader(file)

	if err != nil {
		return fmt.Errorf("close the rotated %s: %w", t.path, err)
	}

	return nil
}

func (t *Tail) emitSkipped(next *os.File, emit func(string) error) error {
	rotated := t.path + rotatedSuffix

	file, err := os.Open(rotated) //nolint:gosec // G304: our own log
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("open %s: %w", rotated, err)
	}

	defer func() { _ = file.Close() }()

	for _, seen := range []*os.File{t.file, next} {
		same, statErr := stillAt(seen, rotated)
		if statErr != nil || same {
			return statErr
		}
	}

	raw, err := io.ReadAll(file)
	if err != nil {
		return fmt.Errorf("read %s: %w", rotated, err)
	}

	for _, line := range splitLines(string(raw)) {
		err = emit(line)
		if err != nil {
			return err
		}
	}

	return nil
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}

	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}
