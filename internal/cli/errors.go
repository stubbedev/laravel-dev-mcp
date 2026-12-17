package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/spf13/cobra"

	"github.com/stubbedev/laraveld/internal/devconfig"
	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/stack"
)

const (
	exitOK          = 0
	exitFailure     = 1
	exitUsage       = 2
	exitNotFound    = 4
	exitTimeout     = 5
	exitInterrupted = 130
)

const (
	codeFailed        = "failed"
	codeUsage         = "usage"
	codeInvalidConfig = "invalid_config"
	codeNotFound      = "not_found"
	codeTimeout       = "timeout"
	codeConflict      = "conflict"
	codeNotBusy       = "not_busy"
	codeInterrupted   = "interrupted"
)

// Advice is what an error suggests to the person who ran the command: what
// they may have meant, and what to do about it.
type Advice struct {
	Alternatives []string
	Hints        []string
}

func (a Advice) advice() Advice { return a }

// UsageError is a command line the command cannot run.
type UsageError struct {
	Advice

	Err error
}

func (e *UsageError) Error() string { return e.Err.Error() }
func (e *UsageError) Unwrap() error { return e.Err }

// NotFoundError is a missing thing the command was pointed at: no Laravel
// app, an unknown process or group name.
type NotFoundError struct {
	Advice

	Err error
}

func (e *NotFoundError) Error() string { return e.Err.Error() }
func (e *NotFoundError) Unwrap() error { return e.Err }

// TimeoutError is an operation that did not finish in the time it was given.
type TimeoutError struct {
	Advice

	Err error
}

func (e *TimeoutError) Error() string { return e.Err.Error() }
func (e *TimeoutError) Unwrap() error { return e.Err }

// ConflictError is something another process holds that the command needs:
// the app's stack, a port.
type ConflictError struct {
	Advice

	Err error
}

func (e *ConflictError) Error() string { return e.Err.Error() }
func (e *ConflictError) Unwrap() error { return e.Err }

// quietError is an outcome its exit code tells in full, such as a predicate
// that does not hold: it is reported only with --json.
type quietError struct {
	Err error
}

func (e *quietError) Error() string { return e.Err.Error() }
func (e *quietError) Unwrap() error { return e.Err }

func flagError(cmd *cobra.Command, err error, pointers map[string]string) error {
	var invalidSetting *devconfig.Error
	if !errors.As(err, &invalidSetting) || invalidSetting.File != "" {
		return err
	}

	flag, ok := pointers[invalidSetting.Pointer]
	if !ok {
		return err
	}

	return usageError(cmd, fmt.Errorf("--%s: %w", flag, invalidSetting.Err))
}

func invalid(err error) *UsageError {
	return &UsageError{Advice: noAdvice(), Err: err}
}

func notFound(err error) *NotFoundError {
	return &NotFoundError{Advice: noAdvice(), Err: err}
}

func noAdvice() Advice {
	return Advice{Alternatives: nil, Hints: nil}
}

type outcome struct {
	code string
	exit int
}

type exitCode struct {
	outcome

	meaning string
}

type errorKind struct {
	exitCode

	is func(err error) bool
}

func exitDone() exitCode {
	return exitCode{
		code:    "",
		exit:    exitOK,
		meaning: "Done; a long-running command stopped by SIGINT, SIGTERM or SIGHUP after a clean shutdown.",
	}
}

func exitFailed() exitCode {
	return exitCode{code: codeFailed, exit: exitFailure, meaning: "The operation failed."}
}

func errorKinds() []errorKind {
	return []errorKind{
		{
			code:    codeUsage,
			exit:    exitUsage,
			meaning: "Unknown command or flag, or a missing command on a terminal.",
			is:      isType[*UsageError],
		},
		{
			code:    codeInvalidConfig,
			exit:    exitUsage,
			meaning: "An invalid `" + devconfig.FileName + "`, or an env file Laravel would refuse to boot with.",
			is: func(err error) bool {
				return isType[*devconfig.Error](err) || isError(err, laravel.ErrInvalidEnvFile)
			},
		},
		{
			code: codeNotFound,
			exit: exitNotFound,
			meaning: "No Laravel app, nothing running for `" + statusName + "`, `" + restartName + "` or `" +
				stopName + "`, nothing ever ran for `" + logsName + "`, an unknown part or queue group.",
			is: func(err error) bool {
				return isType[*NotFoundError](err) || isError(err, stack.ErrUnknownPart) ||
					isError(err, devconfig.ErrUnknownGroup)
			},
		},
		{
			code:    codeTimeout,
			exit:    exitTimeout,
			meaning: "Did not finish in time, such as `" + statusName + " --" + waitFlag + "`.",
			is: func(err error) bool {
				return isType[*TimeoutError](err) || isError(err, context.DeadlineExceeded)
			},
		},
		{
			code:    codeConflict,
			exit:    exitFailure,
			meaning: "Another command holds the part or the port.",
			is:      isType[*ConflictError],
		},
		{
			code:    codeNotBusy,
			exit:    exitFailure,
			meaning: "`" + statusName + " --" + busyFlag + "`: no queue group has work.",
			is:      func(err error) bool { return isError(err, errNotBusy) },
		},
		{
			code:    codeInterrupted,
			exit:    exitInterrupted,
			meaning: "Interrupted, or a second SIGINT, SIGTERM or SIGHUP killed what was left.",
			is:      func(err error) bool { return isError(err, context.Canceled) },
		},
	}
}

func exitCodes() []exitCode {
	kinds := errorKinds()
	unkinded := []exitCode{exitDone(), exitFailed()}

	codes := make([]exitCode, 0, len(unkinded)+len(kinds))
	codes = append(codes, unkinded...)

	for _, kind := range kinds {
		codes = append(codes, kind.exitCode)
	}

	slices.SortStableFunc(codes, func(a, b exitCode) int { return cmp.Compare(a.exit, b.exit) })

	return codes
}

func isType[E error](err error) bool {
	_, ok := err.(E) //nolint:errorlint // err's own type: outcomesIn visits each wrapped error itself

	return ok
}

func isError(err, target error) bool {
	matcher, ok := err.(interface{ Is(target error) bool })

	return err == target || ok && matcher.Is(target) //nolint:errorlint,err113 // err itself, as errors.Is checks each
}

func classify(err error) outcome {
	found := outcomesIn(err)

	for _, kind := range errorKinds() {
		if slices.Contains(found, kind.outcome) {
			return kind.outcome
		}
	}

	return exitFailed().outcome
}

func outcomesIn(err error) []outcome {
	if members, ok := joinedErrors(err); ok {
		return []outcome{agreedOutcome(members)}
	}

	var found []outcome

	for _, kind := range errorKinds() {
		if kind.is(err) {
			found = append(found, kind.outcome)
		}
	}

	for _, inner := range wrappedErrors(err) {
		found = append(found, outcomesIn(inner)...)
	}

	return found
}

func agreedOutcome(members []error) outcome {
	agreed := classify(members[0])

	for _, member := range members[1:] {
		if classify(member) != agreed {
			return exitFailed().outcome
		}
	}

	return agreed
}

func joinedErrors(err error) ([]error, bool) {
	if reflect.TypeOf(err) != reflect.TypeOf(errors.Join(err)) {
		return nil, false
	}

	return wrappedErrors(err), true
}

func wrappedErrors(err error) []error {
	inner := errors.Unwrap(err)
	if inner != nil {
		return []error{inner}
	}

	multi, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return nil
	}

	return multi.Unwrap()
}

func adviceOf(err error) Advice {
	var advised interface{ advice() Advice }
	if errors.As(err, &advised) {
		return advised.advice()
	}

	return noAdvice()
}
