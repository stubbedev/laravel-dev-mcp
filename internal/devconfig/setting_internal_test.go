package devconfig

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestGroupSettingsCoverEveryField(t *testing.T) {
	t.Parallel()

	group := DefaultGroup()
	settings := GroupSettings(&group)

	keys := make([]string, len(settings))
	for i, setting := range settings {
		keys[i] = setting.Key

		if setting.Description == "" {
			t.Errorf("%s has no description", setting.Key)
		}
	}

	schema, err := compiled()
	if err != nil {
		t.Fatal(err)
	}

	for key := range schema.group.Properties {
		if !slices.Contains(keys, key) {
			t.Errorf("schema key %s has no setting; settings: %v", key, keys)
		}
	}

	if len(keys) != reflect.TypeFor[Group]().NumField() {
		t.Errorf("settings %v, want one per field of Group", keys)
	}
}

func TestGroupSettingsSetTheGroup(t *testing.T) {
	t.Parallel()

	texts := map[string]string{
		"queues":          "a,b",
		"queues_from":     bigQueues,
		"min":             "1",
		"max":             "4",
		"jobs_per_worker": "2",
		"poll":            "500ms",
		"cooldown":        "5",
		"memory":          "512",
		"timeout":         "1h",
		"tries":           "3",
		"sleep":           "2s",
		"max_time":        "2m",
		"verbose":         "true",
	}

	group := DefaultGroup()
	for _, setting := range GroupSettings(&group) {
		err := setting.Value.Set(texts[setting.Key])
		if err != nil {
			t.Fatalf("set %s to %q: %v", setting.Key, texts[setting.Key], err)
		}

		if got := setting.Value.String(); got != texts[setting.Key] {
			t.Errorf("%s reads back %q, want %q", setting.Key, got, texts[setting.Key])
		}
	}

	maxTime := Seconds(2 * time.Minute)
	want := Group{
		Queues:        []string{"a", "b"},
		QueuesFrom:    bigQueues,
		Min:           1,
		Max:           4,
		JobsPerWorker: 2,
		Poll:          Duration(500 * time.Millisecond),
		Cooldown:      5,
		Memory:        512,
		Timeout:       Seconds(time.Hour),
		Tries:         3,
		Sleep:         Seconds(2 * time.Second),
		MaxTime:       &maxTime,
		Verbose:       true,
	}

	if !reflect.DeepEqual(group, want) {
		t.Errorf("group = %+v, want %+v", group, want)
	}

	err := group.Validate()
	if err != nil {
		t.Errorf("Validate = %v, want nil", err)
	}
}

func TestGroupSettingsRejectWhatTheSchemaRejects(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		text string
		want error
	}{
		"timeout": {text: "1.5s", want: errFractionalSeconds},
		"sleep":   {text: "-1s", want: errNegativeDuration},
		"poll":    {text: "-1s", want: errNegativeDuration},
		"verbose": {text: "loud", want: strconv.ErrSyntax},
	}

	group := DefaultGroup()
	for _, setting := range GroupSettings(&group) {
		test, ok := cases[setting.Key]
		if !ok {
			continue
		}

		err := setting.Value.Set(test.text)
		if !errors.Is(err, test.want) {
			t.Errorf("set %s to %q: %v, want %v", setting.Key, test.text, err, test.want)
		}
	}

	if !reflect.DeepEqual(group, DefaultGroup()) {
		t.Errorf("rejected settings changed the group: %+v", group)
	}
}

func TestGroupSettingPointerIsWhereValidateReports(t *testing.T) {
	t.Parallel()

	group := DefaultGroup()
	for _, setting := range GroupSettings(&group) {
		if setting.Key != "memory" {
			continue
		}

		err := setting.Value.Set("0")
		if err != nil {
			t.Fatal(err)
		}

		cfgErr, ok := errors.AsType[*Error](group.Validate())
		if !ok || cfgErr.Pointer != setting.Pointer() {
			t.Errorf("Validate after memory 0 = %v, want an error at %s", cfgErr, setting.Pointer())
		}
	}
}

func TestAutoscalingSettingsSetNamesOnlyChangedAutoscalingSettings(t *testing.T) {
	t.Parallel()

	for _, field := range reflect.VisibleFields(reflect.TypeFor[Group]()) {
		if reader := field.Tag.Get(readerTag); reader != autoscalingOnly && reader != anyScaling {
			t.Errorf("%s reads %s %q, want %q or %q", field.Name, readerTag, reader, autoscalingOnly, anyScaling)
		}
	}

	group := DefaultGroup()
	if got := AutoscalingSettingsSet(group); len(got) != 0 {
		t.Fatalf("defaults set %v, want none", got)
	}

	group.Min, group.Max, group.Cooldown, group.Memory = 2, 4, 9, 512

	want := []string{"max", "cooldown"}
	if got := AutoscalingSettingsSet(group); !slices.Equal(got, want) {
		t.Fatalf("AutoscalingSettingsSet = %v, want %v", got, want)
	}
}
