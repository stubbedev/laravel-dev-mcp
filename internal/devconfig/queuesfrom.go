package devconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// PointerQueuesFrom is the JSON pointer of queues_from relative to its group.
const PointerQueuesFrom = "/queues_from"

const (
	sourceSeparator  = "#"
	pointerSeparator = "/"
)

var (
	errQueuesSource = errors.New(
		"must be <file>#<JSON pointer> with a relative file, such as package.json#/queues/default",
	)
	errQueuesTwice    = errors.New("set together with")
	errNoValue        = errors.New("no value")
	errNotQueueList   = errors.New("want a non-empty array of strings")
	errInvalidJSON    = errors.New("invalid JSON")
	errPointerToken   = errors.New("not an array index")
	errPointerOutside = errors.New("index out of range")
)

// ReadAppFile returns the content of the file at a path relative to the app
// root.
type ReadAppFile func(name string) ([]byte, error)

type queuesSource struct {
	file    string
	pointer string
}

func (s queuesSource) String() string { return s.file + sourceSeparator + s.pointer }

func parseQueuesSource(text string) (queuesSource, error) {
	file, pointer, found := strings.Cut(text, sourceSeparator)
	if !found || file == "" || filepath.IsAbs(file) ||
		(pointer != "" && !strings.HasPrefix(pointer, pointerSeparator)) {
		return queuesSource{}, fmt.Errorf("%q: %w", text, errQueuesSource)
	}

	return queuesSource{file: file, pointer: pointer}, nil
}

// WithQueuesFrom is q with the queues of every group that sets queues_from
// read through read. An error is an *Error whose pointer is that group's
// queues_from.
func (q Queue) WithQueuesFrom(read ReadAppFile) (Queue, error) {
	if !slices.ContainsFunc(slices.Collect(maps.Values(q.Groups)), func(g Group) bool { return g.QueuesFrom != "" }) {
		return q, nil
	}

	groups := maps.Clone(q.Groups)

	for _, name := range slices.Sorted(maps.Keys(groups)) {
		group, err := groups[name].resolveQueuesFrom(pointerChild(groupsPointer, name), read)
		if err != nil {
			return Queue{}, err
		}

		groups[name] = group
	}

	q.Groups = groups

	return q, nil
}

// WithQueuesFrom is g with Queues read through read from the file and JSON
// pointer (RFC 6901) QueuesFrom names, which it keeps. It is g as it is when
// QueuesFrom is empty, and an *Error whose pointer is PointerQueuesFrom when
// g sets Queues too, the file cannot be read or is not JSON, or the pointer
// names no non-empty array of queue names.
func (g Group) WithQueuesFrom(read ReadAppFile) (Group, error) {
	return g.resolveQueuesFrom("", read)
}

func (g Group) resolveQueuesFrom(base string, read ReadAppFile) (Group, error) {
	if g.QueuesFrom == "" {
		return g, nil
	}

	unread := source{file: "", positions: nil}
	pointer := base + PointerQueuesFrom

	if g.Queues != nil {
		return Group{}, unread.fail(pointer, fmt.Errorf("%w %s; keep one", errQueuesTwice, base+PointerQueues))
	}

	src, err := parseQueuesSource(g.QueuesFrom)
	if err != nil {
		return Group{}, unread.fail(pointer, err)
	}

	queues, err := readQueues(src, read)
	if err != nil {
		return Group{}, unread.fail(pointer, err)
	}

	g.Queues = queues

	return g, nil
}

func readQueues(src queuesSource, read ReadAppFile) ([]string, error) {
	raw, err := read(src.file)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", src.file, err)
	}

	var doc any

	err = json.Unmarshal(raw, &doc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %w", src.file, errInvalidJSON, err)
	}

	value, err := lookupPointer(doc, src.pointer)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", src.file, err)
	}

	queues, err := queueList(value)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", src, err)
	}

	return queues, nil
}

func lookupPointer(doc any, pointer string) (any, error) {
	if pointer == "" {
		return doc, nil
	}

	tokens := strings.Split(strings.TrimPrefix(pointer, pointerSeparator), pointerSeparator)
	unescape := strings.NewReplacer("~1", "/", "~0", "~")
	value := doc

	for i, token := range tokens {
		at := pointerSeparator + strings.Join(tokens[:i+1], pointerSeparator)

		next, err := pointerStep(value, unescape.Replace(token))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", at, err)
		}

		value = next
	}

	return value, nil
}

func pointerStep(value any, token string) (any, error) {
	switch typed := value.(type) {
	case map[string]any:
		child, ok := typed[token]
		if !ok {
			return nil, errNoValue
		}

		return child, nil
	case []any:
		index, err := strconv.Atoi(token)
		if err != nil || strconv.Itoa(index) != token {
			return nil, fmt.Errorf("%q: %w", token, errPointerToken)
		}

		if index < 0 || index >= len(typed) {
			return nil, fmt.Errorf("%d: %w, length %d", index, errPointerOutside, len(typed))
		}

		return typed[index], nil
	default:
		return nil, fmt.Errorf("%w: parent is %s", errNoValue, describeValue(value))
	}
}

func queueList(value any) ([]string, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: got %s", errNotQueueList, describeValue(value))
	}

	if len(items) == 0 {
		return nil, fmt.Errorf("%w: got an empty array", errNotQueueList)
	}

	queues := make([]string, len(items))

	for index, item := range items {
		name, isString := item.(string)
		if !isString {
			return nil, fmt.Errorf("item %d: %w: got %s", index, errNotQueueList, describeValue(item))
		}

		err := checkQueueName(name)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", index, err)
		}

		queues[index] = name
	}

	return queues, nil
}
