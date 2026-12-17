package devconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	minuteUnit  = "m"
	hourUnit    = "h"
	zeroSeconds = "0s"
	zeroMinutes = "0m"
)

var (
	errNegativeDuration  = errors.New("negative duration")
	errFractionalSeconds = errors.New("not a whole number of seconds")
)

// Duration is a time.Duration written in laraveld.yaml as a Go duration
// string such as "5s" or "1m30s".
type Duration time.Duration

// Seconds is a Duration of whole seconds, the unit queue:work takes,
// written like Duration: "90s" or "1h", not "1.5s".
type Seconds Duration

// String is d as a Go duration string without trailing zero units: "1m"
// rather than "1m0s", "1h" rather than "1h0m0s".
func (d Duration) String() string {
	return trimZero(trimZero(time.Duration(d).String(), minuteUnit, zeroSeconds), hourUnit, zeroMinutes)
}

// MarshalJSON writes the duration as its String form.
func (d Duration) MarshalJSON() ([]byte, error) {
	out, err := json.Marshal(d.String())
	if err != nil {
		return nil, fmt.Errorf("duration %d: %w", int64(d), err)
	}

	return out, nil
}

// UnmarshalJSON reads a Go duration string.
func (d *Duration) UnmarshalJSON(raw []byte) error { return unmarshalParsed(raw, d, parseDuration) }

// Whole is s as a number of seconds.
func (s Seconds) Whole() int { return int(time.Duration(s) / time.Second) }

// String is s as Duration writes it.
func (s Seconds) String() string { return Duration(s).String() }

// MarshalJSON writes s as its String form.
func (s Seconds) MarshalJSON() ([]byte, error) { return Duration(s).MarshalJSON() }

// UnmarshalJSON reads a Go duration string of whole seconds.
func (s *Seconds) UnmarshalJSON(raw []byte) error { return unmarshalParsed(raw, s, parseSeconds) }

func trimZero(text, unit, zero string) string {
	if strings.HasSuffix(text, unit+zero) {
		return strings.TrimSuffix(text, zero)
	}

	return text
}

func unmarshalParsed[T any](raw []byte, target *T, parse func(string) (T, error)) error {
	var text string

	err := json.Unmarshal(raw, &text)
	if err != nil {
		return fmt.Errorf("duration: %w", err)
	}

	return setParsed(target, text, parse)
}

func setParsed[T any](target *T, text string, parse func(string) (T, error)) error {
	parsed, err := parse(text)
	if err != nil {
		return err
	}

	*target = parsed

	return nil
}

func parseDuration(text string) (Duration, error) {
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return 0, fmt.Errorf("duration: %w", err)
	}

	if parsed < 0 {
		return 0, fmt.Errorf("duration %q: %w", text, errNegativeDuration)
	}

	return Duration(parsed), nil
}

func parseSeconds(text string) (Seconds, error) {
	parsed, err := parseDuration(text)
	if err != nil {
		return 0, err
	}

	if time.Duration(parsed)%time.Second != 0 {
		return 0, fmt.Errorf("duration %q: %w", text, errFractionalSeconds)
	}

	return Seconds(parsed), nil
}
