// Package watchtest builds watch values for tests.
package watchtest

import (
	"github.com/stubbedev/laraveld/internal/watch"
)

// Batch is a batch of changes to paths.
func Batch(paths ...string) watch.Batch {
	return watch.Batch{Paths: paths, Err: nil}
}
