// Package replicated is the contract between the Core and a store, which holds one part
// of the replicated state (ADR 0026). The Core treats every store alike: it finds the
// store of a change, and knows nothing else about what the store holds.
package replicated

import (
	"fmt"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
)

// Change is one change to what a store holds, as the log has it.
type Change interface {
	// Action is what the audit history calls the change.
	Action() string
	// Check finds the mistakes that do not depend on what the store holds.
	Check() error
}

// Entry is what a store can know of the entry of the log that has a change. It is the
// same on every node.
type Entry struct {
	Writer owners.Owner
	// Time is zero in an entry from before there was an audit history.
	Time time.Time
	Term uint64
}

// By is an entry of which only the writer matters.
func By(writer owners.Owner) Entry { return Entry{Writer: writer} }

// Typed is what a store implements. C is its change, R what the writer of a change gets
// back, and S the store's part of a snapshot.
type Typed[C Change, R, S any] interface {
	// Apply makes a change, or refuses it and changes nothing. A refusal is a
	// *problem.Problem, and any other error means that this version cannot read the change.
	// The Core calls RenameOwner only after it, so if an object that owns itself gets another
	// name, Apply must rename the owner in its own store, or the writer gets the old one back.
	Apply(from Entry, change C) (R, error)
	// Touches finds what Apply can make different, before it does. An operation that the
	// store does not know is an error, or it would be applied without an audit entry.
	Touches(change C, at time.Time) (Touched, error)
	// Kinds are the kinds of object that the store holds. No other store has them.
	Kinds() []audit.Kind
	// Held returns an object as the audit history shows it, or a problem.NotFound. A kind
	// that it does not know is an UnknownKind.
	Held(object audit.Object) (Held, error)
	// OwnedBy lists what RenameOwner would change, in the same order on every node.
	OwnedBy(owner owners.Owner) []audit.Object
	RenameOwner(from, to owners.Owner)
	Part[S]
}

// Part is something that a snapshot holds.
type Part[S any] interface {
	// Snapshot returns a copy, which no later change alters.
	Snapshot() S
	// PrepareRestore reads what a snapshot holds and changes nothing. The function that it
	// returns replaces everything and cannot fail.
	PrepareRestore(saved S, others Others) (replace func(), err error)
}

// Others has what the same snapshot holds for every part, by its name. It has a part that is
// empty too.
type Others map[string]any

// Other is the part with that name. One that is missing or has another type is a mistake in
// how the stores are put together, and must not look like an empty one.
func Other[S any](others Others, name string) (S, error) {
	part, known := others[name]
	if !known {
		var none S
		return none, fmt.Errorf("a snapshot has no part %q", name)
	}
	own, err := as[S](part)
	if err != nil {
		return own, fmt.Errorf("the part %q of a snapshot: %w", name, err)
	}
	return own, nil
}

// Touched is what a change can make different.
type Touched struct {
	// Objects begin with the one that the change names, and are in the same order on
	// every node.
	Objects []audit.Object
	// Renamed is set if the change gives an owner another name. The Core then calls
	// RenameOwner of every store, so that it keeps what it owns.
	Renamed *Renamed
}

type Renamed struct{ From, To owners.Owner }

// Held is an object as the audit history shows it.
type Held struct {
	// Name and Type are for the audit.Object. Not every kind has them.
	Name, Type string
	// Value has the fields that the API shows. Every secret must stay out of it. Nodes with
	// other fields keep other histories, so new ones need the care that ADR 0016 describes.
	Value any
	// Secret is only compared, to tell whether the object has another one.
	Secret string
}

// UnknownOperation is the error of Touches for a change that it does not know.
func UnknownOperation(change Change) error {
	return fmt.Errorf("the audit history does not know what the change %q touches", change.Action())
}

// UnknownKind is the error of Held for a kind that it does not know.
func UnknownKind(object audit.Object) error {
	return fmt.Errorf("the audit history does not know the kind of object %q", object.Kind)
}

// Store applies and reads the changes of a Typed store whose types the Core need not know.
type Store interface {
	Apply(from Entry, change Change) (any, error)
	Touches(change Change, at time.Time) (Touched, error)
	Kinds() []audit.Kind
	Held(object audit.Object) (Held, error)
	OwnedBy(owner owners.Owner) []audit.Object
	RenameOwner(from, to owners.Owner)
}

type untyped[C Change, R, S any] struct{ Typed[C, R, S] }

// Untyped lets the Core use a store.
func Untyped[C Change, R, S any](store Typed[C, R, S]) Store { return untyped[C, R, S]{store} }

func (u untyped[C, R, S]) Apply(from Entry, change Change) (any, error) {
	own, err := as[C](change)
	if err != nil {
		return nil, err
	}
	return u.Typed.Apply(from, own)
}

func (u untyped[C, R, S]) Touches(change Change, at time.Time) (Touched, error) {
	own, err := as[C](change)
	if err != nil {
		return Touched{}, err
	}
	return u.Typed.Touches(own, at)
}

func as[T any](given any) (T, error) {
	own, ok := given.(T)
	if !ok {
		return own, fmt.Errorf("got a %T instead of a %T", given, own)
	}
	return own, nil
}
