package devconfig

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

const (
	readerTag       = "laraveld"
	autoscalingOnly = "autoscaling"
	anyScaling      = "any"
	intType         = "int"
	listType        = "strings"
	durationType    = "duration"
	boolType        = "bool"
	stringType      = "string"
)

// SettingValue is a setting read from and written as text, as a
// command-line flag holds it: it satisfies pflag.Value.
type SettingValue struct {
	text func() string
	set  func(text string) error
	kind string
}

// String is the setting's current value as text.
func (v SettingValue) String() string { return v.text() }

// Set parses text into the setting, or leaves it unchanged and reports why
// text is not a valid value.
func (v SettingValue) Set(text string) error { return v.set(text) }

// Type names the kind of value in command-line help.
func (v SettingValue) Type() string { return v.kind }

// IsBool says whether the setting is a switch, given on a command line
// without a value. It is not pflag's IsBoolFlag: pflag would then take every
// setting's default for a boolean one in help.
func (v SettingValue) IsBool() bool { return v.kind == boolType }

// GroupSetting is one key of a queue group.
type GroupSetting struct {
	// Key is the setting's name in laraveld.yaml.
	Key string
	// Description says what the setting does, as the schema does.
	Description string
	// AutoscalingOnly says whether only autoscaling reads the setting, so
	// it has no effect on a group with fixed workers.
	AutoscalingOnly bool
	// Value reads and writes the setting in the group GroupSettings was
	// given.
	Value SettingValue
}

// Pointer is the JSON pointer of the setting relative to its group, as
// Error.Pointer names it.
func (s GroupSetting) Pointer() string { return "/" + s.Key }

// GroupSettings is every key of g in the order Group declares them, each
// reading and writing its field of g.
func GroupSettings(g *Group) []GroupSetting {
	fields := reflect.VisibleFields(reflect.TypeFor[Group]())
	group := reflect.ValueOf(g).Elem()

	settings := make([]GroupSetting, len(fields))
	for i, field := range fields {
		settings[i] = GroupSetting{
			Key:             jsonName(field),
			Description:     field.Tag.Get(descriptionTag),
			AutoscalingOnly: field.Tag.Get(readerTag) == autoscalingOnly,
			Value:           settingValue(group.FieldByIndex(field.Index).Addr().Interface()),
		}
	}

	return settings
}

// AutoscalingKeys is the keys of the group settings only autoscaling reads,
// in the order Group declares them.
func AutoscalingKeys() []string {
	group := DefaultGroup()

	var keys []string

	for _, setting := range GroupSettings(&group) {
		if setting.AutoscalingOnly {
			keys = append(keys, setting.Key)
		}
	}

	return keys
}

// AutoscalingSettingsSet is the keys of g's settings that only autoscaling
// reads and that g sets to other than DefaultGroup's value, in the order Group
// declares them.
func AutoscalingSettingsSet(group Group) []string {
	defaults := DefaultGroup()
	base := GroupSettings(&defaults)

	var keys []string

	for i, setting := range GroupSettings(&group) {
		if setting.AutoscalingOnly && setting.Value.String() != base[i].Value.String() {
			keys = append(keys, setting.Key)
		}
	}

	return keys
}

func settingValue(field any) SettingValue {
	switch target := field.(type) {
	case *int:
		return newSettingValue(target, parseInt, strconv.Itoa, intType)
	case *bool:
		return newSettingValue(target, parseBool, strconv.FormatBool, boolType)
	case *string:
		return newSettingValue(target, parseString, formatString, stringType)
	case *[]string:
		return newSettingValue(target, parseQueues, formatQueues, listType)
	case *Duration:
		return newSettingValue(target, parseDuration, Duration.String, durationType)
	case *Seconds:
		return newSettingValue(target, parseSeconds, Seconds.String, durationType)
	case **Seconds:
		return newSettingValue(target, parseOptionalSeconds, formatOptionalSeconds, durationType)
	default:
		panic(fmt.Sprintf("devconfig: no setting value for a group field of type %T", field))
	}
}

func newSettingValue[T any](target *T, parse func(string) (T, error), format func(T) string, kind string) SettingValue {
	return SettingValue{
		text: func() string { return format(*target) },
		set:  func(text string) error { return setParsed(target, text, parse) },
		kind: kind,
	}
}

func parseInt(text string) (int, error) {
	parsed, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("integer: %w", err)
	}

	return parsed, nil
}

func parseBool(text string) (bool, error) {
	parsed, err := strconv.ParseBool(text)
	if err != nil {
		return false, fmt.Errorf("boolean: %w", err)
	}

	return parsed, nil
}

func parseString(text string) (string, error) { return text, nil }

func formatString(text string) string { return text }

func parseQueues(text string) ([]string, error) { return strings.Split(text, QueueSeparator), nil }

func formatQueues(queues []string) string { return strings.Join(queues, QueueSeparator) }

func parseOptionalSeconds(text string) (*Seconds, error) {
	parsed, err := parseSeconds(text)
	if err != nil {
		return nil, err
	}

	return &parsed, nil
}

func formatOptionalSeconds(seconds *Seconds) string {
	if seconds == nil {
		return ""
	}

	return seconds.String()
}
