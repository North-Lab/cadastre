// Package problem says why a change or a read of the replicated state was refused.
package problem

type Kind int

const (
	Invalid Kind = iota
	Conflict
	NotFound
)

// Problem is a refusal that the person who asked can act on.
type Problem struct {
	Kind Kind
	// Field is the attribute at fault, such as values[0], or empty.
	Field  string
	Reason string
}

func (p *Problem) Error() string {
	if p.Field == "" {
		return p.Reason
	}
	return p.Field + ": " + p.Reason
}

func New(kind Kind, field, reason string) error { return &Problem{kind, field, reason} }
