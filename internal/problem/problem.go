// Package problem says why the replicated state refused a change or a read.
package problem

// Kind says why a change or a read was refused.
type Kind int

const (
	Invalid Kind = iota
	Conflict
	NotFound
)

// Type tells a program what it can do about a refusal. It is the type of the
// API's problem, so a value never changes.
type Type string

const (
	NotOwner        Type = "urn:cadastre:problem:not-owner"
	ZoneHoldsOthers Type = "urn:cadastre:problem:zone-holds-others"
	UpstreamInRule  Type = "urn:cadastre:problem:upstream-in-rule"
	// VersionTooOld and VersionTooNew are only between nodes. The one that gets it cannot
	// take part.
	VersionTooOld Type = "urn:cadastre:problem:version-too-old"
	VersionTooNew Type = "urn:cadastre:problem:version-too-new"
	// OldCount is only between nodes too. The one that gets it has to count on.
	OldCount Type = "urn:cadastre:problem:old-count"
)

// Problem is a refusal that the person who asked can act on.
type Problem struct {
	Kind Kind
	// Type is empty for most problems.
	Type Type
	// Field is the attribute at fault, such as values[0], or empty.
	Field  string
	Reason string
}

func New(kind Kind, field, reason string) *Problem {
	return &Problem{Kind: kind, Field: field, Reason: reason}
}

func (p *Problem) Error() string {
	if p.Field == "" {
		return p.Reason
	}
	return p.Field + ": " + p.Reason
}
