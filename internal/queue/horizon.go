package queue

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
)

const (
	horizonConfigName   = "horizon"
	horizonDefaultsKey  = "defaults"
	horizonEnvsKey      = "environments"
	appEnvKey           = "app.env"
	defaultAppEnv       = "production"
	horizonMaxProcesses = "maxProcesses"
	horizonMinProcesses = "minProcesses"
	horizonMemory       = "memory"
	horizonMaxTries     = "maxTries"
	horizonTimeout      = "timeout"
	horizonSleep        = "sleep"
	horizonMaxTime      = "maxTime"
	horizonTries        = "tries"
	horizonProcesses    = "processes"
	horizonWildcard     = "*"
)

var (
	errHorizonNotArray     = errors.New("is not an array")
	errHorizonNotInteger   = errors.New("is not an integer")
	errHorizonNotString    = errors.New("is not a string")
	errHorizonConnections  = errors.New("supervisors run on more than one connection")
	errHorizonEnvironments = errors.New("more than one environment pattern matches")
)

// HorizonConfigFile is the app's config/horizon.php, relative to its root,
// that queue groups are detected from, merged over HorizonPackageConfigFile
// when the package ships one.
func HorizonConfigFile() string { return laravel.ConfigFilePaths(horizonConfigName).App }

// HorizonPackageConfigFile is laravel/horizon's own config/horizon.php below
// vendor, relative to the app root, that queue groups come from when the app
// has not published HorizonConfigFile.
func HorizonPackageConfigFile() string { return laravel.ConfigFilePaths(horizonConfigName).Package }

// DetectedGroups is an app's queue configuration with the groups DetectGroups
// found for it, or the error finding them gave. Config is its only reader, so
// nothing runs the groups without facing that error.
type DetectedGroups struct {
	cfg  devconfig.Queue
	from string
	err  error
}

// DetectGroups is cfg with the queues of each group that sets queues_from read
// from the app, and with the groups of the app's Horizon supervisors when cfg
// sets none, as withHorizonGroups derives them. A queue list or Horizon config
// it cannot read is not an error here but in Config, so only what runs the
// queue fails.
func DetectGroups(project *laravel.Project, cfg devconfig.Queue) DetectedGroups {
	listed, err := cfg.WithQueuesFrom(AppFileReader(project))
	if err != nil {
		return failedGroups(fmt.Errorf("read the queue lists: %w", err))
	}

	resolved, from, err := withHorizonGroups(project, listed)
	if err != nil {
		return failedGroups(fmt.Errorf("detect the queue groups: %w", err))
	}

	return DetectedGroups{cfg: resolved, from: from, err: nil}
}

// AppFileReader reads the files of project named relative to its root.
func AppFileReader(project *laravel.Project) devconfig.ReadAppFile {
	return func(name string) ([]byte, error) {
		return os.ReadFile(project.Path(name))
	}
}

func failedGroups(err error) DetectedGroups {
	return DetectedGroups{
		cfg:  devconfig.Queue{Connection: "", Worker: nil, Wake: false, Groups: nil},
		from: "",
		err:  err,
	}
}

// Config is the queue configuration to run and detectedFrom, the Horizon
// config files its groups came from and empty otherwise, or the error
// detecting the groups gave.
func (d DetectedGroups) Config() (devconfig.Queue, string, error) {
	return d.cfg, d.from, d.err
}

// withHorizonGroups is cfg, and when cfg sets no groups but the app has
// laravel/horizon and a Horizon config, cfg with one group per Horizon
// supervisor of the app's environment, read statically: the supervisors of
// horizon.environments.<app.env> merged over horizon.defaults as Horizon
// merges them, or horizon.defaults alone when no environment matches. A
// supervisor's queue, maxProcesses, minProcesses, memory, tries, timeout,
// sleep and maxTime set the group's queues, max, min, memory, tries,
// timeout, sleep and max_time; keys it leaves out keep the group defaults,
// and every other key, such as balance, is ignored. Its connection becomes
// cfg's connection when cfg sets none. detectedFrom is the Horizon config
// files that exist, as Project.ConfigSources lists them, when the groups came
// from Horizon, empty when cfg is returned as it is.
func withHorizonGroups(project *laravel.Project, cfg devconfig.Queue) (devconfig.Queue, string, error) {
	if len(cfg.Groups) > 0 || !project.HasPackage(laravel.HorizonPackage) {
		return cfg, "", nil
	}

	sources, err := project.ConfigSources(horizonConfigName)
	if err != nil {
		return cfg, "", fmt.Errorf("find the %s config files: %w", horizonConfigName, err)
	}

	if len(sources) == 0 {
		return cfg, "", nil
	}

	from := strings.Join(sources, ", ")

	horizon, err := project.Config(horizonConfigName)
	if err != nil {
		return cfg, "", fmt.Errorf("read %s: %w", from, err)
	}

	plan, err := horizonPlan(horizon.Value, project.ConfigStringOr(appEnvKey, defaultAppEnv))
	if err != nil {
		return cfg, "", fmt.Errorf("%s: %w", from, err)
	}

	if len(plan.groups) == 0 {
		return cfg, "", nil
	}

	if cfg.Connection == "" {
		cfg.Connection = plan.connection
	}

	cfg.Groups = plan.groups

	return cfg, from, nil
}

type horizonGroups struct {
	groups     map[string]devconfig.Group
	connection string
}

func horizonPlan(config any, appEnv string) (horizonGroups, error) {
	root, err := horizonArray(config, horizonConfigName)
	if err != nil {
		return horizonGroups{}, err
	}

	defaults, err := horizonArray(root[horizonDefaultsKey], horizonConfigName+"."+horizonDefaultsKey)
	if err != nil {
		return horizonGroups{}, err
	}

	environments, err := horizonArray(root[horizonEnvsKey], horizonConfigName+"."+horizonEnvsKey)
	if err != nil {
		return horizonGroups{}, err
	}

	name, err := horizonEnvironment(environments, appEnv)
	if err != nil {
		return horizonGroups{}, err
	}

	environment, err := horizonArray(environments[name], horizonConfigName+"."+horizonEnvsKey+"."+name)
	if err != nil {
		return horizonGroups{}, err
	}

	supervisors, ok := replaceRecursive(defaults, environment).(map[string]any)
	if !ok {
		return horizonGroups{}, fmt.Errorf("the supervisors of %s %w", appEnv, errHorizonNotArray)
	}

	return supervisorGroups(supervisors)
}

func horizonEnvironment(environments map[string]any, appEnv string) (string, error) {
	if _, ok := environments[appEnv]; ok {
		return appEnv, nil
	}

	var matches []string

	for _, pattern := range slices.Sorted(maps.Keys(environments)) {
		if strings.Contains(pattern, horizonWildcard) && wildcardPattern(pattern).MatchString(appEnv) {
			matches = append(matches, pattern)
		}
	}

	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("%s %q: %w: %s", horizonEnvsKey, appEnv, errHorizonEnvironments,
			strings.Join(matches, ", "))
	}
}

func wildcardPattern(pattern string) *regexp.Regexp {
	parts := strings.Split(pattern, horizonWildcard)
	for i, part := range parts {
		parts[i] = regexp.QuoteMeta(part)
	}

	return regexp.MustCompile("^" + strings.Join(parts, ".*") + "$")
}

type supervisor struct {
	group      devconfig.Group
	connection string
}

func supervisorGroups(supervisors map[string]any) (horizonGroups, error) {
	plan := horizonGroups{groups: map[string]devconfig.Group{}, connection: ""}
	connections := map[string]bool{}

	for _, name := range slices.Sorted(maps.Keys(supervisors)) {
		options, err := horizonArray(supervisors[name], "supervisor "+strconv.Quote(name))
		if err != nil {
			return horizonGroups{}, err
		}

		deployed, ok, err := supervisorOf(options)
		if err != nil {
			return horizonGroups{}, fmt.Errorf("supervisor %q: %w", name, err)
		}

		if !ok {
			continue
		}

		plan.groups[name] = deployed.group

		if deployed.connection != "" {
			connections[deployed.connection] = true
			plan.connection = deployed.connection
		}
	}

	if len(connections) > 1 {
		return horizonGroups{}, fmt.Errorf("%w: %s; set queue.groups in %s", errHorizonConnections,
			strings.Join(slices.Sorted(maps.Keys(connections)), ", "), devconfig.FileName)
	}

	return plan, nil
}

func supervisorOf(raw map[string]any) (supervisor, bool, error) {
	var none supervisor

	options := make(map[string]any, len(raw))
	for key, value := range raw {
		options[horizonKey(key)] = value
	}

	deployed := supervisor{group: devconfig.DefaultGroup(), connection: ""}
	setters := supervisorOptions()

	for _, key := range slices.Sorted(maps.Keys(options)) {
		set, known := setters[key]
		if !known || options[key] == nil {
			continue
		}

		err := set(&deployed, options[key])
		if err != nil {
			return none, false, fmt.Errorf("%s: %w", key, err)
		}
	}

	if deployed.group.Max <= 0 {
		return none, false, nil
	}

	err := deployed.group.Validate()
	if err != nil {
		return none, false, fmt.Errorf("as a queue group: %w", err)
	}

	return deployed, true, nil
}

type supervisorOption func(target *supervisor, value any) error

func supervisorOptions() map[string]supervisorOption {
	return map[string]supervisorOption{
		laravel.QueueKey:      supervisorField(func(s *supervisor) *[]string { return &s.group.Queues }, horizonQueues),
		laravel.ConnectionKey: supervisorField(func(s *supervisor) *string { return &s.connection }, horizonString),
		horizonMaxProcesses:   supervisorField(func(s *supervisor) *int { return &s.group.Max }, horizonInt),
		horizonMinProcesses:   supervisorField(func(s *supervisor) *int { return &s.group.Min }, horizonInt),
		horizonMemory:         supervisorField(func(s *supervisor) *int { return &s.group.Memory }, horizonInt),
		horizonMaxTries:       supervisorField(func(s *supervisor) *int { return &s.group.Tries }, horizonInt),
		horizonTimeout: supervisorField(
			func(s *supervisor) *devconfig.Seconds { return &s.group.Timeout },
			horizonSeconds,
		),
		horizonSleep: supervisorField(
			func(s *supervisor) *devconfig.Seconds { return &s.group.Sleep },
			horizonSeconds,
		),
		horizonMaxTime: supervisorField(
			func(s *supervisor) **devconfig.Seconds { return &s.group.MaxTime },
			horizonMaxSeconds,
		),
	}
}

func supervisorField[T any](field func(*supervisor) *T, parse func(any) (T, error)) supervisorOption {
	return func(target *supervisor, value any) error {
		parsed, err := parse(value)
		if err != nil {
			return err
		}

		*field(target) = parsed

		return nil
	}
}

func horizonKey(key string) string {
	switch key {
	case horizonTries:
		key = horizonMaxTries
	case horizonProcesses:
		key = horizonMaxProcesses
	default:
	}

	words := strings.Fields(strings.NewReplacer("-", " ", "_", " ").Replace(key))
	for index, word := range words {
		first := unicode.ToLower
		if index > 0 {
			first = unicode.ToUpper
		}

		runes := []rune(word)
		runes[0] = first(runes[0])
		words[index] = string(runes)
	}

	return strings.Join(words, "")
}

func horizonArray(value any, name string) (map[string]any, error) {
	switch typed := value.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return typed, nil
	case []any:
		if len(typed) == 0 {
			return map[string]any{}, nil
		}
	default:
	}

	return nil, fmt.Errorf("%s %w", name, errHorizonNotArray)
}

func horizonQueues(value any) ([]string, error) {
	switch typed := value.(type) {
	case nil:
		return nil, nil
	case []any:
		queues := make([]string, len(typed))
		for i, queue := range typed {
			queues[i] = laravel.PHPString(queue)
		}

		return queues, nil
	default:
		text, err := horizonString(value)
		if err != nil {
			return nil, err
		}

		return strings.Split(text, devconfig.QueueSeparator), nil
	}
}

func horizonString(value any) (string, error) {
	switch value.(type) {
	case nil, map[string]any, []any:
		return "", fmt.Errorf("%v %w", value, errHorizonNotString)
	default:
		return laravel.PHPString(value), nil
	}
}

func horizonInt(value any) (int, error) {
	switch typed := value.(type) {
	case int64:
		return int(typed), nil
	case float64:
		if typed == math.Trunc(typed) {
			return int(typed), nil
		}
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err == nil {
			return parsed, nil
		}
	default:
	}

	return 0, fmt.Errorf("%v %w", value, errHorizonNotInteger)
}

func horizonSeconds(value any) (devconfig.Seconds, error) {
	seconds, err := horizonInt(value)

	return devconfig.Seconds(time.Duration(seconds) * time.Second), err
}

func horizonMaxSeconds(value any) (*devconfig.Seconds, error) {
	seconds, err := horizonSeconds(value)

	return &seconds, err
}

func replaceRecursive(base, over any) any {
	switch typed := over.(type) {
	case map[string]any:
		baseMap, ok := base.(map[string]any)
		if !ok {
			return typed
		}

		merged := maps.Clone(baseMap)
		for key, value := range typed {
			merged[key] = replaceRecursive(baseMap[key], value)
		}

		return merged
	case []any:
		baseList, ok := base.([]any)
		if !ok {
			return typed
		}

		merged := slices.Clone(baseList)
		for i, value := range typed {
			if i < len(merged) {
				merged[i] = replaceRecursive(merged[i], value)
			} else {
				merged = append(merged, value)
			}
		}

		return merged
	default:
		return over
	}
}
