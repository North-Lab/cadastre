package wire

import "time"

// Reason is how an answer came about. A metric has it as a label, so it never
// has anything in it that a client chose.
type Reason string

// These are the reasons of this package. Those who decide about answers have
// their own.
const (
	Unsupported Reason = "unsupported"
	Malformed   Reason = "malformed"
	// Unpackable is for an answer that does not fit in any DNS message.
	Unpackable Reason = "unpackable"
)

// Answered is a query and what came of it. A malformed one can be without a
// client, a name and a type.
type Answered struct {
	Query
	Code   Code
	Reason Reason
	// Received is when the node began to work on the query, and Took how long it
	// took until the answer was ready to be sent.
	Received time.Time
	Took     time.Duration
}
