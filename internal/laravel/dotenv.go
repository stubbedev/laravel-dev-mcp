package laravel

import (
	"errors"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"strings"
)

// The ways phpdotenv's EntryParser rejects an entry.
var (
	errDotEnvEquals     = errors.New("unexpected equals")
	errDotEnvName       = errors.New("invalid name")
	errDotEnvQuote      = errors.New("missing closing quote")
	errDotEnvEscape     = errors.New("unexpected escape sequence")
	errDotEnvWhitespace = errors.New("unexpected whitespace")
)

// dotEnvSpace is C's isspace set, the whitespace of phpdotenv's lexer and of
// its ctype_space checks.
const dotEnvSpace = " \t\n\r\v\f"

// dotEnvExport is the shell keyword an entry's name may start with.
const dotEnvExport = "export"

// utf8BOM is the byte order mark phpdotenv strips from the start of a file.
const utf8BOM = "\uFEFF"

// dotEnvQuotedNameMinLen is the shortest name phpdotenv unquotes: a quote,
// one character and a quote.
const dotEnvQuotedNameMinLen = 3

var (
	dotEnvLineBreak = regexp.MustCompile(`\r\n|\n|\r`)
	dotEnvName      = regexp.MustCompile(`\A[\p{Ll}\p{Lu}\p{M}\p{N}_.]+\z`)
	dotEnvVariable  = regexp.MustCompile(`\A\$\{([a-zA-Z0-9_.]+)\}`)
)

// parseDotEnv reads a dotenv file's entries as phpdotenv 5 parses them: an
// unquoted value ends at whitespace or #, a single-quoted one is literal, a
// double-quoted one may span lines and takes \" \\ \$ \f \n \r \t \v escapes,
// and a name may be prefixed with export. An entry phpdotenv rejects fails
// the whole file, as it fails Laravel's boot.
func parseDotEnv(raw []byte) ([]dotEnvEntry, error) {
	lines := dotEnvLines(strings.TrimPrefix(string(raw), utf8BOM))
	entries := make([]dotEnvEntry, 0, len(lines))

	for _, line := range lines {
		entry, err := parseDotEnvEntry(line.text)
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrInvalidEnvFile, line.number, err)
		}

		entries = append(entries, entry)
	}

	return entries, nil
}

// loadDotEnv is phpdotenv's Loader writing entries to Laravel's immutable
// repository over the process environment: each entry sets or, as a bare
// name, unsets its variable in order, and ${NAME} in an unquoted or
// double-quoted value is NAME's process value, else its value set above.
func loadDotEnv(entries []dotEnvEntry, process func(string) (string, bool)) map[string]string {
	out := make(map[string]string, len(entries))
	repository := environment{process: process, files: out}

	for _, entry := range entries {
		if entry.value == nil {
			delete(out, entry.name)

			continue
		}

		out[entry.name] = entry.value.resolve(repository)
	}

	return out
}

// dotEnvLine is the text of one entry and the line number it starts on.
type dotEnvLine struct {
	number int
	text   string
}

// dotEnvLines is phpdotenv's Lines::process: the file's entries, each
// double-quoted value that spans lines joined into one, without blank and
// comment lines.
func dotEnvLines(content string) []dotEnvLine {
	var (
		entries []dotEnvLine
		buffer  []string
		start   int
	)

	for index, line := range dotEnvLineBreak.Split(content, -1) {
		if len(buffer) == 0 {
			start = index + 1

			if !dotEnvMultilineStart(line) {
				if !dotEnvCommentOrBlank(line) {
					entries = append(entries, dotEnvLine{number: start, text: line})
				}

				continue
			}

			buffer = append(buffer, line)

			continue
		}

		buffer = append(buffer, line)
		if !dotEnvMultilineStop(line) {
			continue
		}

		entries = append(entries, dotEnvLine{number: start, text: strings.Join(buffer, "\n")})
		buffer = nil
	}

	if len(buffer) > 0 {
		entries = append(entries, dotEnvLine{number: start, text: strings.Join(buffer, "\n")})
	}

	return entries
}

// dotEnvMultilineStart reports whether line opens a double-quoted value it
// does not close.
func dotEnvMultilineStart(line string) bool {
	opening := strings.Index(line, `="`)
	if opening < 0 {
		return false
	}

	if hash := strings.IndexByte(line, '#'); hash >= 0 && hash < opening {
		return false
	}

	return dotEnvUnescapedQuotes(line) < dotEnvQuotePair
}

// dotEnvQuotePair is the number of quotes a value that opens and closes on
// one line holds.
const dotEnvQuotePair = 2

// dotEnvMultilineStop reports whether line, inside a double-quoted value
// opened above it, closes that value.
func dotEnvMultilineStop(line string) bool {
	return dotEnvUnescapedQuotes(line) > 0
}

// dotEnvUnescapedQuotes counts the double quotes in line that no backslash
// escapes.
func dotEnvUnescapedQuotes(line string) int {
	unescaped := strings.ReplaceAll(line, `\\`, "")
	quotes := 0

	for index := range len(unescaped) {
		if unescaped[index] == '"' && (index == 0 || unescaped[index-1] != '\\') {
			quotes++
		}
	}

	return quotes
}

// dotEnvCommentOrBlank reports whether line sets nothing.
func dotEnvCommentOrBlank(line string) bool {
	trimmed := strings.Trim(line, phpTrimChars)

	return trimmed == "" || trimmed[0] == '#'
}

// dotEnvEntry is one parsed entry: the variable's name and its value, nil for
// a bare name, which unsets the variable.
type dotEnvEntry struct {
	name  string
	value *dotEnvValue
}

// parseDotEnvEntry is phpdotenv's EntryParser::parse of one entry.
func parseDotEnvEntry(text string) (dotEnvEntry, error) {
	rawName, rawValue, hasValue := strings.Cut(text, "=")
	if hasValue {
		rawName = strings.Trim(rawName, phpTrimChars)
	}

	if rawName == "" {
		return dotEnvEntry{name: "", value: nil}, errDotEnvEquals
	}

	name, err := parseDotEnvName(rawName)
	if err != nil || !hasValue {
		return dotEnvEntry{name: name, value: nil}, err
	}

	value, err := parseDotEnvValue(strings.Trim(rawValue, phpTrimChars))
	if err != nil {
		return dotEnvEntry{name: "", value: nil}, err
	}

	return dotEnvEntry{name: name, value: &value}, nil
}

// parseDotEnvName strips an export prefix and the quotes around a name.
func parseDotEnvName(raw string) (string, error) {
	name := raw
	if len(name) > len(dotEnvExport) && strings.HasPrefix(name, dotEnvExport) &&
		strings.IndexByte(dotEnvSpace, name[len(dotEnvExport)]) >= 0 {
		name = strings.TrimLeft(name[len(dotEnvExport):], dotEnvSpace)
	}

	if phpQuoted(name, dotEnvQuotedNameMinLen) {
		name = name[1 : len(name)-1]
	}

	if !dotEnvName.MatchString(name) {
		return "", errDotEnvName
	}

	return name, nil
}

// dotEnvValue is a parsed value: its text, and the byte offset in it of each
// $ that may open a ${NAME} variable, ascending.
type dotEnvValue struct {
	chars string
	vars  []int
}

// resolve is phpdotenv's Resolver over env: from the last variable to the
// first, a ${NAME} at its offset becomes NAME's value, and stays as written
// when NAME is not set.
func (value dotEnvValue) resolve(env environment) string {
	resolved := value.chars

	for _, offset := range slices.Backward(value.vars) {
		resolved = resolved[:offset] + resolveDotEnvVariable(resolved[offset:], env)
	}

	return resolved
}

// resolveDotEnvVariable replaces the ${NAME} that text starts with by NAME's
// value in env.
func resolveDotEnvVariable(text string, env environment) string {
	match := dotEnvVariable.FindStringSubmatchIndex(text)
	if match == nil {
		return text
	}

	set, found := env.lookup(text[match[2]:match[3]])
	if !found {
		return text
	}

	return set + text[match[1]:]
}

// parseDotEnvValue is phpdotenv's value transducer over the trimmed raw
// value: it strips quotes and comments, unescapes, and records variables.
func parseDotEnvValue(raw string) (dotEnvValue, error) {
	var (
		chars strings.Builder
		vars  []int
	)

	state := dotEnvInitial

	for token := range lexDotEnv(raw) {
		step, err := state.step(token)
		if err != nil {
			return dotEnvValue{chars: "", vars: nil}, err
		}

		if step.variable {
			vars = append(vars, chars.Len())
		}

		chars.WriteString(step.chunk)

		state = step.next
	}

	switch state {
	case dotEnvSingleQuoted, dotEnvDoubleQuoted, dotEnvEscape:
		return dotEnvValue{chars: "", vars: nil}, errDotEnvQuote
	case dotEnvInitial, dotEnvUnquoted, dotEnvWhitespace, dotEnvComment:
		return dotEnvValue{chars: chars.String(), vars: vars}, nil
	}

	return dotEnvValue{chars: chars.String(), vars: vars}, nil
}

// dotEnvTokenClass is the kind of byte phpdotenv's lexer groups into a token.
type dotEnvTokenClass int

const (
	// dotEnvBreakClass bytes are line breaks; a run of them is one token.
	dotEnvBreakClass dotEnvTokenClass = iota
	// dotEnvBlankClass bytes are other whitespace; a run of them is one token.
	dotEnvBlankClass
	// dotEnvSpecialClass bytes are \ ' " # $, each a token of its own.
	dotEnvSpecialClass
	// dotEnvTextClass bytes are everything else; a run of them is one token.
	dotEnvTextClass
)

func dotEnvClassOf(char byte) dotEnvTokenClass {
	switch {
	case char == '\r' || char == '\n':
		return dotEnvBreakClass
	case strings.IndexByte(dotEnvSpace, char) >= 0:
		return dotEnvBlankClass
	case strings.IndexByte(`\'"#$`, char) >= 0:
		return dotEnvSpecialClass
	default:
		return dotEnvTextClass
	}
}

// lexDotEnv is phpdotenv's Lexer: value as its tokens, in order.
func lexDotEnv(value string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for rest := value; rest != ""; {
			class := dotEnvClassOf(rest[0])

			size := 1
			for class != dotEnvSpecialClass && size < len(rest) && dotEnvClassOf(rest[size]) == class {
				size++
			}

			if !yield(rest[:size]) {
				return
			}

			rest = rest[size:]
		}
	}
}

// dotEnvSpaceToken reports whether token is whitespace, ctype_space.
func dotEnvSpaceToken(token string) bool {
	class := dotEnvClassOf(token[0])

	return class == dotEnvBreakClass || class == dotEnvBlankClass
}

// dotEnvState is a state of phpdotenv's value transducer.
type dotEnvState int

const (
	dotEnvInitial dotEnvState = iota
	dotEnvUnquoted
	dotEnvSingleQuoted
	dotEnvDoubleQuoted
	dotEnvEscape
	dotEnvWhitespace
	dotEnvComment
)

// dotEnvStep is what one token does: the text it appends, whether that text
// is a $ that may open a variable, and the state it leads to.
type dotEnvStep struct {
	chunk    string
	variable bool
	next     dotEnvState
}

// dotEnvAppend appends token in state next.
func dotEnvAppend(token string, next dotEnvState) dotEnvStep {
	return dotEnvStep{chunk: token, variable: false, next: next}
}

// dotEnvSkip appends nothing and moves to next.
func dotEnvSkip(next dotEnvState) dotEnvStep {
	return dotEnvStep{chunk: "", variable: false, next: next}
}

// dotEnvDollar appends a $ that may open a variable, in state next.
func dotEnvDollar(next dotEnvState) dotEnvStep {
	return dotEnvStep{chunk: "$", variable: true, next: next}
}

// step is phpdotenv's EntryParser::processToken.
func (state dotEnvState) step(token string) (dotEnvStep, error) {
	switch state {
	case dotEnvInitial:
		return stepDotEnvInitial(token), nil
	case dotEnvUnquoted:
		return stepDotEnvUnquoted(token), nil
	case dotEnvSingleQuoted:
		if token == "'" {
			return dotEnvSkip(dotEnvWhitespace), nil
		}

		return dotEnvAppend(token, dotEnvSingleQuoted), nil
	case dotEnvDoubleQuoted:
		return stepDotEnvDoubleQuoted(token), nil
	case dotEnvEscape:
		return stepDotEnvEscape(token)
	case dotEnvWhitespace:
		return stepDotEnvWhitespace(token)
	case dotEnvComment:
		return dotEnvSkip(dotEnvComment), nil
	}

	return dotEnvSkip(state), nil
}

func stepDotEnvInitial(token string) dotEnvStep {
	switch token {
	case "'":
		return dotEnvSkip(dotEnvSingleQuoted)
	case `"`:
		return dotEnvSkip(dotEnvDoubleQuoted)
	case "#":
		return dotEnvSkip(dotEnvComment)
	case "$":
		return dotEnvDollar(dotEnvUnquoted)
	default:
		return dotEnvAppend(token, dotEnvUnquoted)
	}
}

func stepDotEnvUnquoted(token string) dotEnvStep {
	switch {
	case token == "#":
		return dotEnvSkip(dotEnvComment)
	case dotEnvSpaceToken(token):
		return dotEnvSkip(dotEnvWhitespace)
	case token == "$":
		return dotEnvDollar(dotEnvUnquoted)
	default:
		return dotEnvAppend(token, dotEnvUnquoted)
	}
}

func stepDotEnvDoubleQuoted(token string) dotEnvStep {
	switch token {
	case `"`:
		return dotEnvSkip(dotEnvWhitespace)
	case `\`:
		return dotEnvSkip(dotEnvEscape)
	case "$":
		return dotEnvDollar(dotEnvDoubleQuoted)
	default:
		return dotEnvAppend(token, dotEnvDoubleQuoted)
	}
}

func stepDotEnvEscape(token string) (dotEnvStep, error) {
	switch token {
	case `"`, `\`, "$":
		return dotEnvAppend(token, dotEnvDoubleQuoted), nil
	}

	escaped, known := dotEnvEscaped(token[0])
	if !known {
		return dotEnvSkip(dotEnvEscape), errDotEnvEscape
	}

	return dotEnvAppend(escaped+token[1:], dotEnvDoubleQuoted), nil
}

// dotEnvEscaped is the character the escape \char stands for, as
// stripcslashes reads the ones phpdotenv accepts.
func dotEnvEscaped(char byte) (string, bool) {
	switch char {
	case 'f':
		return "\f", true
	case 'n':
		return "\n", true
	case 'r':
		return "\r", true
	case 't':
		return "\t", true
	case 'v':
		return "\v", true
	default:
		return "", false
	}
}

func stepDotEnvWhitespace(token string) (dotEnvStep, error) {
	switch {
	case token == "#":
		return dotEnvSkip(dotEnvComment), nil
	case dotEnvSpaceToken(token):
		return dotEnvSkip(dotEnvWhitespace), nil
	default:
		return dotEnvSkip(dotEnvWhitespace), errDotEnvWhitespace
	}
}
