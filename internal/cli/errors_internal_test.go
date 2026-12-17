package cli

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/stack"
)

func testConfigError() *devconfig.Error {
	return &devconfig.Error{File: "", Line: 0, Column: 0, Pointer: "", Err: errTestCause}
}

func TestClassifyJoinedErrors(t *testing.T) {
	t.Parallel()

	unknown := func(name string) error { return fmt.Errorf("%w %q", stack.ErrUnknownPart, name) }
	notFoundOutcome, failed := classify(notFound(errTestCause)), exitFailed().outcome

	cases := []struct {
		name string
		err  error
		want outcome
	}{
		{name: "one unknown part", err: unknown("a"), want: notFoundOutcome},
		{
			name: "only unknown parts", err: fmt.Errorf("plan: %w", errors.Join(unknown("a"), unknown("b"))),
			want: notFoundOutcome,
		},
		{name: "an unknown part and a failure", err: errors.Join(unknown("a"), errTestCause), want: failed},
		{
			name: "an unknown part and an invalid config", err: errors.Join(testConfigError(), notFound(errTestCause)),
			want: failed,
		},
		{
			name: "interrupted twice", err: errors.Join(context.Canceled, fmt.Errorf("stop: %w", context.Canceled)),
			want: classify(context.Canceled),
		},
		{
			name: "a kind around mixed errors", err: notFound(errors.Join(unknown("a"), errTestCause)),
			want: notFoundOutcome,
		},
		{
			name: "a sentinel wrapped with its cause", err: fmt.Errorf("%w: %w", errTestCause, testConfigError()),
			want: classify(testConfigError()),
		},
	}

	for _, test := range cases {
		if got := classify(test.err); got != test.want {
			t.Errorf("%s: classify(%v) = %+v, want %+v", test.name, test.err, got, test.want)
		}
	}
}

func TestEveryExitCodeIsReachable(t *testing.T) {
	t.Parallel()

	samples := map[string]error{
		codeFailed:        errTestCause,
		codeUsage:         invalid(errTestCause),
		codeNotFound:      notFound(errTestCause),
		codeTimeout:       context.DeadlineExceeded,
		codeConflict:      &ConflictError{Advice: noAdvice(), Err: errTestCause},
		codeInterrupted:   context.Canceled,
		codeInvalidConfig: testConfigError(),
		codeNotBusy:       &quietError{Err: errNotBusy},
	}

	seen := map[string]bool{}

	for _, code := range exitCodes() {
		if seen[code.code] {
			t.Errorf("code %q is in the table twice", code.code)
		}

		seen[code.code] = true

		if code.meaning == "" {
			t.Errorf("code %q has no meaning", code.code)
		}

		if code.exit == exitOK {
			continue
		}

		sample, ok := samples[code.code]
		if !ok {
			t.Errorf("no sample error for code %q", code.code)

			continue
		}

		if got := classify(sample); got != code.outcome {
			t.Errorf("classify(%v) = %+v, want %+v", sample, got, code.outcome)
		}
	}

	if len(seen) != len(samples)+1 {
		t.Errorf("table has %d codes, want %d samples and success", len(seen), len(samples))
	}
}
