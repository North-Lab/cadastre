package owners

import (
	"fmt"
	"slices"
	"strings"

	"github.com/North-Lab/cadastre/internal/problem"
)

// Refusal is why a change was refused that a takeover or force would have let
// through. The audit history stores it instead of a text, so that a version with
// another wording keeps the same history (ADR 0016).
type Refusal struct {
	Type problem.Type `json:"type"`
	// Owners are those who stand in the way, in an order that is the same on
	// every node.
	Owners []Owner `json:"owners"`
}

func (r Refusal) Equal(other Refusal) bool {
	return r.Type == other.Type && slices.Equal(r.Owners, other.Owners)
}

func (r Refusal) String() string {
	names := make([]string, len(r.Owners))
	for i, owner := range r.Owners {
		names[i] = owner.String()
	}
	who := strings.Join(names, ", ")
	switch r.Type {
	case problem.NotOwner:
		return fmt.Sprintf("it belongs to %s; only its owner can change or delete it, so take it over first", who)
	case problem.ZoneHoldsOthers:
		return fmt.Sprintf("the zone has record sets of others: %s; force=true deletes them too", who)
	default:
		return fmt.Sprintf("%s: %s", r.Type, who)
	}
}

// RefusedError is a *problem.Problem that also has its Refusal.
type RefusedError struct {
	Refusal Refusal
	problem *problem.Problem
}

// Refuse makes the error of a refusal. The reason is for whoever asked.
func Refuse(r Refusal, reason string) error {
	return &RefusedError{r, &problem.Problem{Kind: problem.Conflict, Type: r.Type, Reason: reason}}
}

func (e *RefusedError) Error() string { return e.problem.Error() }

func (e *RefusedError) Unwrap() error { return e.problem }
