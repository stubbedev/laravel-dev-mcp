package resp

import "strconv"

// The flags of NotifyKeyspaceEvents: EventsKeyspace publishes on the
// KeyspaceChannel, EventsAllClasses selects the events of every class of
// command, and each other flag the events of one class.
const (
	EventsKeyspace   = "K"
	EventsAllClasses = "A"
	EventsGeneric    = "g"
	EventsString     = "$"
	EventsList       = "l"
	EventsZSet       = "z"
)

// KeyspaceChannel is the prefix of the channels on which the server announces
// the events of the keys of database db: the channel of a key is the prefix
// followed by the key.
func KeyspaceChannel(db int) string { return "__keyspace@" + strconv.Itoa(db) + "__:" }
