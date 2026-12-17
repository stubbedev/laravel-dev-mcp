package devconfig

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"
)

const packageJSON = `{
	"queues": {
		"big": ["high", "default"],
		"a/b": ["slashed"],
		"m~n": ["tilded"],
		"~1": ["literal"],
		"empty": [],
		"object": {"high": 1},
		"number": [1],
		"comma": ["a,b"],
		"blank": [""]
	},
	"list": [["first"], ["second"]]
}`

const (
	packageFile = "package.json"
	bigQueues   = packageFile + "#/queues/big"
	highQueue   = "high"
)

func readFrom(files map[string]string) ReadAppFile {
	return func(name string) ([]byte, error) {
		content, ok := files[name]
		if !ok {
			return nil, fmt.Errorf("open %s: %w", name, fs.ErrNotExist)
		}

		return []byte(content), nil
	}
}

func groupFrom(source string) Group {
	group := DefaultGroup()
	group.QueuesFrom = source

	return group
}

func TestGroupWithQueuesFromResolvesThePointer(t *testing.T) {
	t.Parallel()

	read := readFrom(map[string]string{packageFile: packageJSON, "queues.json": `["solo"]`})

	cases := map[string][]string{
		bigQueues:                   {highQueue, "default"},
		"package.json#/queues/a~1b": {"slashed"},
		"package.json#/queues/m~0n": {"tilded"},
		"package.json#/queues/~01":  {"literal"},
		"package.json#/list/1":      {"second"},
		"queues.json#":              {"solo"},
	}

	for source, want := range cases {
		group, err := groupFrom(source).WithQueuesFrom(read)
		if err != nil {
			t.Errorf("%s: %v", source, err)

			continue
		}

		if !slices.Equal(group.Queues, want) || group.QueuesFrom != source {
			t.Errorf("%s: queues %v from %q, want %v from %q", source, group.Queues, group.QueuesFrom, want, source)
		}

		err = group.Validate()
		if err != nil {
			t.Errorf("%s: resolved group Validate = %v", source, err)
		}
	}
}

func TestGroupWithQueuesFromErrors(t *testing.T) {
	t.Parallel()

	read := readFrom(map[string]string{packageFile: packageJSON, "broken.json": `{"queues": [`})

	both := groupFrom(bigQueues)
	both.Queues = []string{highQueue}

	cases := map[string]struct {
		group Group
		want  error
		text  string
	}{
		"both":           {group: both, want: errQueuesTwice, text: "set together with /queues"},
		"missing file":   {group: groupFrom("missing.json#/queues"), want: fs.ErrNotExist, text: "read missing.json"},
		"invalid JSON":   {group: groupFrom("broken.json#/queues"), want: errInvalidJSON, text: "broken.json"},
		"no key":         {group: groupFrom("package.json#/queues/bog"), want: errNoValue, text: "/queues/bog"},
		"below a string": {group: groupFrom("package.json#/queues/big/0/x"), want: errNoValue, text: "/queues/big/0/x"},
		"bad index":      {group: groupFrom("package.json#/list/01"), want: errPointerToken, text: "/list/01"},
		"past the end":   {group: groupFrom("package.json#/list/2"), want: errPointerOutside, text: "/list/2"},
		"object":         {group: groupFrom("package.json#/queues/object"), want: errNotQueueList, text: "an object"},
		"empty":          {group: groupFrom("package.json#/queues/empty"), want: errNotQueueList, text: "empty array"},
		"number":         {group: groupFrom("package.json#/queues/number"), want: errNotQueueList, text: "item 0"},
		"comma":          {group: groupFrom("package.json#/queues/comma"), want: errQueueName, text: `"a,b"`},
		"blank":          {group: groupFrom("package.json#/queues/blank"), want: errQueueName, text: `""`},
		"syntax":         {group: groupFrom(packageFile), want: errQueuesSource, text: packageFile},
	}

	for name, test := range cases {
		_, err := test.group.WithQueuesFrom(read)

		cfgErr, ok := errors.AsType[*Error](err)
		if !ok || cfgErr.Pointer != PointerQueuesFrom || cfgErr.File != "" {
			t.Errorf("%s: %v, want an *Error at %s", name, err, PointerQueuesFrom)

			continue
		}

		if !errors.Is(err, test.want) || !strings.Contains(err.Error(), test.text) {
			t.Errorf("%s: %v, want %v mentioning %q", name, err, test.want, test.text)
		}
	}
}

func TestQueueWithQueuesFromNamesTheGroup(t *testing.T) {
	t.Parallel()

	read := readFrom(map[string]string{packageFile: packageJSON})

	both := groupFrom(bigQueues)
	both.Queues = []string{highQueue}

	cfg := Queue{Connection: "", Worker: nil, Wake: false, Groups: map[string]Group{
		"big": groupFrom(bigQueues), "plain": DefaultGroup(),
	}}

	resolved, err := cfg.WithQueuesFrom(read)
	if err != nil {
		t.Fatal(err)
	}

	if got := resolved.Groups["big"].Queues; !slices.Equal(got, []string{highQueue, "default"}) {
		t.Errorf("big queues = %v", got)
	}

	if cfg.Groups["big"].Queues != nil {
		t.Errorf("WithQueuesFrom changed its receiver's groups: %v", cfg.Groups["big"].Queues)
	}

	groups := maps.Clone(cfg.Groups)
	groups["big"] = both
	cfg.Groups = groups

	_, err = cfg.WithQueuesFrom(read)

	want := "/queue/groups/big/queues_from: set together with /queue/groups/big/queues; keep one"
	if err == nil || err.Error() != want {
		t.Errorf("both set: %v, want %q", err, want)
	}
}

func TestGroupValidateChecksQueuesFromSyntax(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{
		bigQueues:                   true,
		"package.json#":             true,
		packageFile:                 false,
		"#/queues":                  false,
		"/app/package.json#/queues": false,
		"package.json#queues":       false,
	}

	for source, valid := range cases {
		err := groupFrom(source).Validate()

		cfgErr, invalid := errors.AsType[*Error](err)
		if valid == (err == nil) && (valid || invalid && cfgErr.Pointer == PointerQueuesFrom) {
			continue
		}

		t.Errorf("%s: Validate = %v, want valid %v", source, err, valid)
	}
}
