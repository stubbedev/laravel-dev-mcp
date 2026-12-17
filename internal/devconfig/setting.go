package devconfig

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

const (
	intType      = "int"
	listType     = "strings"
	durationType = "duration"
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

// GroupSetting is one key of a queue group.
type GroupSetting struct {
	// Key is the setting's name in laraveld.yaml.
	Key string
	// Description says what the setting does, as the schema does.
	Description string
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
			Key:         jsonName(field),
			Description: field.Tag.Get(descriptionTag),
			Value:       settingValue(group.FieldByIndex(field.Index).Addr().Interface()),
		}
	}

	return settings
}

func settingValue(field any) SettingValue {
	switch target := field.(type) {
	case *int:
		return newSettingValue(target, parseInt, strconv.Itoa, intType)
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
