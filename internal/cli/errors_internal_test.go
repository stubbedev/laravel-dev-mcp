package cli

import (
	"context"
	"testing"

	"github.com/stubbedev/laraveld/internal/devconfig"
)

func TestEveryExitCodeIsReachable(t *testing.T) {
	t.Parallel()

	samples := map[string]error{
		codeFailed:      errTestCause,
		codeUsage:       invalid(errTestCause),
		codeNotFound:    notFound(errTestCause),
		codeTimeout:     context.DeadlineExceeded,
		codeConflict:    &ConflictError{Advice: noAdvice(), Err: errTestCause},
		codeInterrupted: context.Canceled,
		codeInvalidConfig: &devconfig.Error{
			File: "", Line: 0, Column: 0, Pointer: "", Err: errTestCause,
		},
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
