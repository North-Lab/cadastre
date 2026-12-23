package wire

import "time"

// Reason is how an answer came about. A metric has it as a label, so it never
// has anything in it that a client chose.
type Reason string

const (
	FromLocalZone Reason = "local"
	FromCache     Reason = "cache"
	FromUpstream  Reason = "upstream"
	// Stale is for an answer whose TTL has ended.
	Stale   Reason = "stale"
	Blocked Reason = "blocked"
	// ClientRefused is for a client that client access does not have.
	ClientRefused Reason = "client-refused"
	NoUpstream    Reason = "no-upstream"
	// RecursionNotRequested is for a name that is not in the cache, asked by a
	// client that wants nobody else to be asked.
	RecursionNotRequested Reason = "recursion-not-requested"
	UpstreamsFailed       Reason = "upstreams-failed"
	// Overloaded means that too many questions waited for upstreams already.
	Overloaded  Reason = "overloaded"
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
