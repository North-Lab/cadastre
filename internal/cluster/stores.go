package cluster

import (
	"fmt"
	"slices"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/replicated"
)

type namedStore struct {
	name string
	replicated.Store
	kinds []audit.Kind
}

// part is what a snapshot holds of one store.
type part struct {
	name           string
	save           func(to *snapshot)
	prepareRestore func(from *snapshot, others replicated.Others) (replace func(), err error)
	in             func(saved *snapshot) any
}

// addStore gives the state a store. The order of the stores is that in which the audit
// history has what an owner with a new name owns, so a new one goes at the end.
func addStore[C replicated.Change, R, S any](s *replicatedState, name string, store replicated.Typed[C, R, S], field func(of *snapshot) *S) {
	s.stores = append(s.stores, namedStore{name, replicated.Untyped(store), store.Kinds()})
	addPart(s, name, store, field)
}

func addPart[S any](s *replicatedState, name string, store replicated.Part[S], field func(of *snapshot) *S) {
	s.parts = append(s.parts, part{
		name: name,
		save: func(to *snapshot) { *field(to) = store.Snapshot() },
		prepareRestore: func(from *snapshot, others replicated.Others) (func(), error) {
			return store.PrepareRestore(*field(from), others)
		},
		in: func(saved *snapshot) any { return *field(saved) },
	})
}

func (s *replicatedState) store(name string) (replicated.Store, error) {
	i := slices.IndexFunc(s.stores, func(store namedStore) bool { return store.name == name })
	if i < 0 {
		return nil, fmt.Errorf("%w: there is no store %q", errUnknownChange, name)
	}
	return s.stores[i], nil
}

func (s *replicatedState) othersIn(saved *snapshot) replicated.Others {
	others := make(replicated.Others, len(s.parts))
	for _, part := range s.parts {
		others[part.name] = part.in(saved)
	}
	return others
}

// watchedNodes is the store of the nodes. The Core itself follows what that holds.
type watchedNodes struct {
	*nodes.Store
	state *replicatedState
}

func (w watchedNodes) Apply(from replicated.Entry, change nodes.Change) (nodes.Change, error) {
	defer w.state.reportNodes()
	if change.Operation == nodes.StartFormat {
		return w.state.startFormat(from, change)
	}
	return w.Store.Apply(from, change)
}

// formatInUse is the format of the nodes store, which stands apart from it in a snapshot.
type formatInUse struct{ nodes *nodes.Store }

// Snapshot has nothing for the first format, which a snapshot leaves out.
func (f formatInUse) Snapshot() nodes.Format {
	if inUse := f.nodes.Format(); inUse != nodes.First {
		return inUse
	}
	return nodes.Format{}
}

// PrepareRestore leaves it to the nodes store, which replaces its format and its nodes at once.
func (formatInUse) PrepareRestore(nodes.Format, replicated.Others) (replace func(), err error) {
	return func() {}, nil
}

// auditHistory is only a part of a snapshot, because no change of the log is for it: the
// Core adds to it while it applies the others.
type auditHistory struct{ *audit.Store }

func (h auditHistory) PrepareRestore(saved audit.Snapshot, _ replicated.Others) (replace func(), err error) {
	return func() { h.Restore(saved) }, nil
}
