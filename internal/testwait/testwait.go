// Package testwait waits in tests for what happens asynchronously, failing
// the test once Timeout has passed.
package testwait

import (
	"fmt"
	"testing"
	"time"
)

const (
	// Timeout is how long a wait lasts before it fails the test.
	Timeout = 10 * time.Second

	pollEvery = 10 * time.Millisecond
)

// Untilf polls done until it holds; past Timeout it fails the test, saying
// what it waited for.
func Untilf(tb testing.TB, done func() bool, format string, args ...any) {
	tb.Helper()

	deadline := time.Now().Add(Timeout)

	for !done() {
		if time.Now().After(deadline) {
			tb.Fatalf("not within %v: %s", Timeout, fmt.Sprintf(format, args...))
		}

		time.Sleep(pollEvery)
	}
}

// Closed waits for done to be closed.
func Closed(tb testing.TB, done <-chan struct{}) {
	tb.Helper()

	Receive(tb, done)
}

// Receive takes the next value of values, or its zero value and false once
// values is closed.
func Receive[T any](tb testing.TB, values <-chan T) (T, bool) {
	tb.Helper()

	timer := time.NewTimer(Timeout)
	defer timer.Stop()

	select {
	case value, ok := <-values:
		return value, ok
	case <-timer.C:
		tb.Fatalf("nothing received within %v", Timeout)

		var zero T

		return zero, false
	}
}
