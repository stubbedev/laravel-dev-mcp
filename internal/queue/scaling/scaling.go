// Package scaling names how laraveld runs the workers of a queue connection,
// for the queue package that decides it and the runtime state that records
// it.
package scaling

// Mode is how laraveld runs the workers of a queue connection.
type Mode string

const (
	// None is a connection whose jobs never wait for a worker, so none runs.
	None Mode = "none"
	// Fixed is a connection laraveld cannot read the backlog of: each group
	// runs its min workers, at least one, without autoscaling or wake.
	Fixed Mode = "fixed"
	// Auto is a connection whose backlog laraveld reads: its workers follow
	// the backlog.
	Auto Mode = "autoscaled"
)
