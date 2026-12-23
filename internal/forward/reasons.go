package forward

import "github.com/North-Lab/cadastre/internal/wire"

const (
	FromCache    wire.Reason = "cache"
	FromUpstream wire.Reason = "upstream"
	// Stale is for an answer whose TTL has ended.
	Stale      wire.Reason = "stale"
	NoUpstream wire.Reason = "no-upstream"
	// SpecialName is for a name that the node answers itself, because no
	// forwarding rule covers it.
	SpecialName wire.Reason = "special-name"
	// RecursionNotRequested is for a name that is not in the cache, asked by a
	// client that wants nobody else to be asked.
	RecursionNotRequested wire.Reason = "recursion-not-requested"
	UpstreamsFailed       wire.Reason = "upstreams-failed"
	// Overloaded means that too many questions waited for upstreams already.
	Overloaded wire.Reason = "overloaded"
)
