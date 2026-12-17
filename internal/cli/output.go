package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/stubbedev/laraveld/internal/stack"
	"github.com/stubbedev/laraveld/version"
)

const statusPrefix = version.Name + ": "

type outputMode int

const (
	modePlain outputMode = iota
	modeStyled
	modeJSON
)

// Output writes what a command produces: its result on stdout; status lines,
// lifecycle events and errors on stderr, prefixed with the program name. With
// --json, results and events are JSON on stdout and errors JSON on stderr.
type Output struct {
	stdout      io.Writer
	stderr      io.Writer
	status      io.Writer
	prefix      string
	childStdout io.Writer
	childStderr io.Writer
	mode        outputMode
	quiet       bool
	paint       painter
	observe     func(fmt.Stringer) error
}

// Result writes a command's result: v as one JSON document with --json,
// otherwise whatever text writes.
func (o Output) Result(v any, text func(io.Writer)) error {
	if o.mode == modeJSON {
		return writeJSON(o.stdout, v)
	}

	text(o.stdout)

	return nil
}

// Statusf writes one status line, unless --quiet.
func (o Output) Statusf(format string, args ...any) {
	if o.quiet {
		return
	}

	_, _ = fmt.Fprintf(o.status, o.prefix+format+"\n", args...)
}

// Event reports one lifecycle event of a long-running command to its
// observer, then as a JSON line on stdout with --json, otherwise as its String
// form in a status line.
func (o Output) Event(event fmt.Stringer) error {
	err := o.observe(event)

	if o.mode == modeJSON {
		return errors.Join(err, writeJSON(o.stdout, event))
	}

	o.Statusf("%s", event)

	return err
}

// Line writes one item of a streamed result: a JSON line on stdout with
// --json, otherwise its String form on a line of stdout.
func (o Output) Line(item fmt.Stringer) error {
	if o.mode == modeJSON {
		return writeJSON(o.stdout, item)
	}

	_, err := fmt.Fprintln(o.stdout, item)
	if err != nil {
		return fmt.Errorf("write output: %w", err)
	}

	return nil
}

// ChildStdout is where a long-running command passes its children's stdout
// through: stdout, or stderr with --json, where stdout carries the events.
func (o Output) ChildStdout() io.Writer {
	return o.childStdout
}

// ChildStderr is where a long-running command passes its children's stderr
// through.
func (o Output) ChildStderr() io.Writer {
	return o.childStderr
}

type stackOutput struct {
	lifecycle Output
	console   *stack.Console
	lines     []*stack.Lines
}

func (o Output) forStack(names []string) *stackOutput {
	console := stack.NewConsole(slices.Concat([]string{version.Name}, names), o.paint)

	status := console.Lines(o.status, version.Name)

	lifecycle := o
	lifecycle.stdout = console.Whole(o.stdout)
	lifecycle.status = status
	lifecycle.prefix = ""

	return &stackOutput{lifecycle: lifecycle, console: console, lines: []*stack.Lines{status}}
}

func (s *stackOutput) part(name string) Output {
	stdout := s.console.Lines(s.lifecycle.childStdout, name)
	stderr := s.console.Lines(s.lifecycle.childStderr, name)
	s.lines = append(s.lines, stdout, stderr)

	out := s.lifecycle
	out.childStdout = stdout
	out.childStderr = stderr

	return out
}

func (s *stackOutput) close() error {
	errs := make([]error, len(s.lines))
	for i, lines := range s.lines {
		errs[i] = lines.Close()
	}

	return errors.Join(errs...)
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type errorDocument struct {
	Error errorBody `json:"error"`
}

func (o Output) report(err error, result outcome) {
	if o.mode == modeJSON {
		_ = writeJSON(o.stderr, errorDocument{Error: errorBody{Code: result.code, Message: err.Error()}})

		return
	}

	if _, quiet := errors.AsType[*quietError](err); quiet {
		return
	}

	_, _ = io.WriteString(o.stderr, renderError(err, o.paint))
}

func writeJSON(w io.Writer, v any) error {
	err := json.NewEncoder(w).Encode(v)
	if err != nil {
		return fmt.Errorf("write JSON output: %w", err)
	}

	return nil
}

const (
	errorLabel       = "Error:"
	hintLabel        = "Hint:"
	itemIndent       = "  "
	alternativeShift = "    "
	sgrError         = "1;31"
	sgrAdvice        = "32"
	sgrAlternative   = "36"
)

type painter func(sgr, text string) string

func colored(sgr, text string) string { return "\x1b[" + sgr + "m" + text + "\x1b[0m" }

func uncolored(_, text string) string { return text }

type errorRenderer struct {
	out   strings.Builder
	paint painter
}

func renderError(err error, paint painter) string {
	render := errorRenderer{out: strings.Builder{}, paint: paint}
	render.labelled(statusPrefix, errorLabel, sgrError, err.Error())

	advice := adviceOf(err)
	render.alternatives(advice.Alternatives)

	for _, hint := range advice.Hints {
		render.labelled(itemIndent, hintLabel, sgrAdvice, hint)
	}

	return render.out.String()
}

func (r *errorRenderer) labelled(indent, label, sgr, text string) {
	pad := strings.Repeat(" ", len(indent)+len(label)+1)

	for i, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		switch {
		case i == 0:
			r.out.WriteString(indent + r.paint(sgr, label) + " ")
		case line != "":
			r.out.WriteString(pad)
		default:
		}

		r.out.WriteString(line)
		r.out.WriteByte('\n')
	}
}

func (r *errorRenderer) alternatives(alternatives []string) {
	switch len(alternatives) {
	case 0:
		return
	case 1:
		r.out.WriteString(itemIndent + r.paint(sgrAdvice, "Did you mean this?") + " " +
			r.paint(sgrAlternative, alternatives[0]) + "\n")

		return
	}

	r.out.WriteString(itemIndent + r.paint(sgrAdvice, "Did you mean one of these?") + "\n")

	for _, alternative := range alternatives {
		r.out.WriteString(itemIndent + alternativeShift + r.paint(sgrAlternative, alternative) + "\n")
	}
}

// observedBy is o with every event also given to observe.
func (o Output) observedBy(observe func(fmt.Stringer) error) Output {
	o.observe = observe

	return o
}

// teeingChildren is o with its children's output also written to w.
func (o Output) teeingChildren(w io.Writer) Output {
	o.childStdout = io.MultiWriter(w, o.childStdout)
	o.childStderr = io.MultiWriter(w, o.childStderr)

	return o
}

func unobserved(fmt.Stringer) error { return nil }
