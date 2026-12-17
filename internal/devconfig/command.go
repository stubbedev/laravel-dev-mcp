package devconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// PHPEnv is the environment variable whose command, parsed as ParseCommand
// does, replaces php from laraveld.yaml.
const PHPEnv = "LARAVELD_PHP"

const (
	placeholderHost = "{host}"
	placeholderPort = "{port}"
)

// ErrEmptyCommand is a command with no program to run.
var ErrEmptyCommand = errors.New("empty command")

// Command is an argv: the program followed by its arguments. In
// laraveld.yaml it is an array of strings, or a string split into words with
// single quotes, double quotes and backslash escapes honoured; no shell is
// involved either way.
type Command []string

// ParseCommand splits text into a Command the way laraveld.yaml reads a
// command given as a string.
func ParseCommand(text string) (Command, error) {
	argv, err := splitArgs(text)
	if err != nil {
		return nil, fmt.Errorf("command %q: %w", text, err)
	}

	if len(argv) == 0 {
		return nil, fmt.Errorf("command %q: %w", text, ErrEmptyCommand)
	}

	return argv, nil
}

// PHPCommand is the command artisan runs under: PHPEnv from getenv when set,
// else configured.
func PHPCommand(getenv func(string) string, configured Command) (Command, error) {
	value := getenv(PHPEnv)
	if value == "" {
		return configured, nil
	}

	php, err := ParseCommand(value)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", PHPEnv, err)
	}

	return php, nil
}

// UnmarshalJSON accepts both the array and the string form.
func (c *Command) UnmarshalJSON(raw []byte) error {
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte{doubleQuote}) {
		var text string

		err := json.Unmarshal(raw, &text)
		if err != nil {
			return fmt.Errorf("command: %w", err)
		}

		parsed, err := ParseCommand(text)
		if err != nil {
			return err
		}

		*c = parsed

		return nil
	}

	var argv []string

	err := json.Unmarshal(raw, &argv)
	if err != nil {
		return fmt.Errorf("command: %w", err)
	}

	if len(argv) == 0 {
		return ErrEmptyCommand
	}

	*c = argv

	return nil
}

// Expand returns the command with every {host} and {port} replaced.
func (c Command) Expand(host string, port int) Command {
	replacer := placeholders(host, port)

	expanded := make(Command, len(c))
	for i, arg := range c {
		expanded[i] = replacer.Replace(arg)
	}

	return expanded
}

func hasPlaceholder(arg string) bool {
	return strings.Contains(arg, placeholderHost) || strings.Contains(arg, placeholderPort)
}

func placeholders(host string, port int) *strings.Replacer {
	return strings.NewReplacer(placeholderHost, host, placeholderPort, strconv.Itoa(port))
}
