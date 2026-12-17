package devconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultGroupMax      = 1
	defaultJobsPerWorker = 10
	defaultPoll          = 5 * time.Second
	defaultCooldown      = 3
	defaultMemoryMB      = 256
	defaultTimeout       = 60 * time.Second
	defaultTries         = 1
	defaultSleep         = time.Second
)

const (
	groupsPointer    = "/queue/groups"
	groupPollPointer = "/poll"
)

// DefaultGroupName is the one queue group of an app that configures none.
const DefaultGroupName = "default"

// QueueSeparator joins a group's queues in queue:work --queue, so no queue
// name contains it.
const QueueSeparator = ","

// ErrUnknownGroup is a queue group name that laraveld.yaml does not define.
var ErrUnknownGroup = errors.New("unknown queue group")

var (
	errMinAboveMax = errors.New("above max")
	errNotPositive = errors.New("must be more than 0s")
	errQueueName   = errors.New("must be non-empty and free of " + strconv.Quote(QueueSeparator))
)

// Queue configures the queue workers.
//
//nolint:lll // struct tags cannot be wrapped
type Queue struct {
	Connection string           `json:"connection"      jsonschema:"The queue connection; empty means the app's queue.default."`
	Worker     Command          `json:"worker,omitzero" jsonschema:"The command queue:work is run with; unset means php artisan."`
	Wake       bool             `json:"wake"            jsonschema:"Start the first worker on a Redis keyspace event."`
	Groups     map[string]Group `json:"groups,omitzero" jsonschema:"Worker groups, each scaled on its own."`
}

// Group is one autoscaled set of workers sharing a list of queues.
//
//nolint:lll // struct tags cannot be wrapped
type Group struct {
	Queues        []string `json:"queues,omitzero"      jsonschema:"Queues in priority order; unset means the connection's default."                    laraveld:"any"`
	QueuesFrom    string   `json:"queues_from,omitzero" jsonschema:"Read queues from <file>#<JSON pointer> instead, the file relative to the app root." laraveld:"any"`
	Min           int      `json:"min"                  jsonschema:"Workers kept while idle."                                                           laraveld:"any"         minimum:"0"`
	Max           int      `json:"max"                  jsonschema:"Upper bound on workers."                                                            laraveld:"autoscaling" minimum:"1"`
	JobsPerWorker int      `json:"jobs_per_worker"      jsonschema:"Pending jobs that justify one worker."                                              laraveld:"autoscaling" minimum:"1"`
	Poll          Duration `json:"poll"                 jsonschema:"How often the backlog is read."                                                     laraveld:"autoscaling"`
	Cooldown      int      `json:"cooldown"             jsonschema:"Consecutive polls below the current size before scaling down."                      laraveld:"autoscaling" minimum:"1"`
	Memory        int      `json:"memory"               jsonschema:"queue:work --memory, in megabytes."                                                 laraveld:"any"         minimum:"1"`
	Timeout       Seconds  `json:"timeout"              jsonschema:"queue:work --timeout."                                                              laraveld:"any"`
	Tries         int      `json:"tries"                jsonschema:"queue:work --tries."                                                                laraveld:"any"         minimum:"0"`
	Sleep         Seconds  `json:"sleep"                jsonschema:"queue:work --sleep."                                                                laraveld:"any"`
	MaxTime       *Seconds `json:"max_time,omitzero"    jsonschema:"queue:work --max-time; unset: none, or 60s for database queues."                    laraveld:"any"`
	Verbose       bool     `json:"verbose"              jsonschema:"queue:work -v, naming each job's id, connection and queue."                         laraveld:"any"`
}

// DefaultGroup is the configuration of a queue group that sets no keys.
func DefaultGroup() Group {
	return Group{
		Queues:        nil,
		QueuesFrom:    "",
		Min:           0,
		Max:           defaultGroupMax,
		JobsPerWorker: defaultJobsPerWorker,
		Poll:          Duration(defaultPoll),
		Cooldown:      defaultCooldown,
		Memory:        defaultMemoryMB,
		Timeout:       Seconds(defaultTimeout),
		Tries:         defaultTries,
		Sleep:         Seconds(defaultSleep),
		MaxTime:       nil,
		Verbose:       false,
	}
}

// GroupNames names every configured queue group in order, or the one
// DefaultGroupName when none is configured.
func (q Queue) GroupNames() []string {
	if len(q.Groups) == 0 {
		return []string{DefaultGroupName}
	}

	return slices.Sorted(maps.Keys(q.Groups))
}

// Group returns the queue group called name: the configured one, or
// DefaultGroup as DefaultGroupName when none is configured.
func (q Queue) Group(name string) (Group, error) {
	if len(q.Groups) == 0 && name == DefaultGroupName {
		return DefaultGroup(), nil
	}

	group, ok := q.Groups[name]
	if ok {
		return group, nil
	}

	return Group{}, fmt.Errorf("%s: %w %q; configured: %s",
		groupsPointer, ErrUnknownGroup, name, strings.Join(q.GroupNames(), ", "))
}

// UnmarshalJSON fills the keys a group leaves out with DefaultGroup.
func (g *Group) UnmarshalJSON(raw []byte) error {
	type plain Group

	group := plain(DefaultGroup())

	err := json.Unmarshal(raw, &group)
	if err != nil {
		return fmt.Errorf("queue group: %w", err)
	}

	*g = Group(group)

	return nil
}

func checkQueueName(name string) error {
	if name == "" || strings.Contains(name, QueueSeparator) {
		return fmt.Errorf("queue name %q: %w", name, errQueueName)
	}

	return nil
}

// Validate reports the first setting of g that laraveld.yaml does not allow,
// with its JSON pointer relative to the group: what the schema rejects, then
// a queue name queue:work --queue cannot take, a queues_from that is not
// <file>#<JSON pointer>, min above max and a poll of 0s, which the schema
// cannot express.
func (g Group) Validate() error {
	schema, err := compiled()
	if err != nil {
		return err
	}

	doc, err := jsonValue(g)
	if err != nil {
		return err
	}

	unread := source{file: "", positions: nil}

	err = newValidation(schema, unread).check(schema.group, doc, "")
	if err != nil {
		return err
	}

	for _, name := range g.Queues {
		err = checkQueueName(name)
		if err != nil {
			return unread.fail(PointerQueues, err)
		}
	}

	if g.QueuesFrom != "" {
		_, err = parseQueuesSource(g.QueuesFrom)
		if err != nil {
			return unread.fail(PointerQueuesFrom, err)
		}
	}

	if g.Min > g.Max {
		return unread.fail(PointerMin, fmt.Errorf("%d: %w %d", g.Min, errMinAboveMax, g.Max))
	}

	if g.Poll <= 0 {
		return unread.fail(groupPollPointer, fmt.Errorf("%s: %w", g.Poll, errNotPositive))
	}

	return nil
}
