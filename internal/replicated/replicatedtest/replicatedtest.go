// Package replicatedtest has the set of tests that says what an owned object must do. It
// runs at the contract between the Core and a store (package replicated), so it is the
// same for every kind.
package replicatedtest

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Case is an Owned or an Unowned.
type Case interface {
	kind() audit.Kind
	run(t *testing.T, newStore func() replicated.Store)
}

// Owned says how to change an object of one kind.
type Owned[O ~string] struct {
	Kind audit.Kind
	// ID is set for an object of which there is only one. Deleting it brings its defaults
	// back, unless there are none.
	ID         string
	NoDefaults bool
	// ZoneID is that of a record set.
	ZoneID string
	// Needs are changes that others make first, for what the object refers to.
	Needs []replicated.Change

	Create, Replace, TakeOver, Delete O
	// Change makes one of these four. The object has the same name each time, and other
	// settings if they are the second ones.
	Change func(operation O, id string, second bool) replicated.Change
	// CreatedOnce says that nobody can repeat a creation, because it could not tell the
	// writer what a creation has to.
	CreatedOnce bool
}

// Unowned names a kind of the store whose objects have no owner.
type Unowned audit.Kind

func (u Unowned) kind() audit.Kind                             { return audit.Kind(u) }
func (Unowned) run(*testing.T, func() replicated.Store)        {}
func (o Owned[O]) kind() audit.Kind                            { return o.Kind }
func (o Owned[O]) run(t *testing.T, n func() replicated.Store) { runOwned(t, o, n) }

// Run fails if the store has a kind that is in no case.
func Run(t *testing.T, newStore func() replicated.Store, cases ...Case) {
	t.Helper()
	known := newStore().Kinds()
	for _, kind := range known {
		if !slices.ContainsFunc(cases, func(c Case) bool { return c.kind() == kind }) {
			t.Errorf("no case is about the kind %s", kind)
		}
	}
	for _, each := range cases {
		if !slices.Contains(known, each.kind()) {
			t.Errorf("the store has no kind %s", each.kind())
			continue
		}
		t.Run(string(each.kind()), func(t *testing.T) {
			t.Parallel()
			each.run(t, newStore)
		})
	}
}

var (
	at       = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	owner    = owners.Owner{Kind: owners.APIToken, Name: "owner"}
	other    = owners.Owner{Kind: owners.APIToken, Name: "other"}
	renamed  = owners.Owner{Kind: owners.APIToken, Name: "renamed"}
	stranger = owners.Owner{Kind: owners.APIToken, Name: "stranger"}
)

// tester has one store with one object, which begins as the owner's.
type tester[O ~string] struct {
	*testing.T
	Owned[O]
	replicated.Store
	newStore func() replicated.Store
	id       string
}

func runOwned[O ~string](t *testing.T, kind Owned[O], newStore func() replicated.Store) {
	for name, test := range map[string]func(tester[O]){
		"a repeated creation":     tester[O].repeatedCreation,
		"another writer":          tester[O].anotherWriter,
		"a takeover":              tester[O].takeover,
		"a new name of the owner": tester[O].newName,
		"what an owner owns":      tester[O].owned,
		"a restore":               tester[O].restore,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := tester[O]{t, kind, newStore(), newStore, "first"}
			if kind.ID != "" {
				s.id = kind.ID
			}
			for _, change := range kind.Needs {
				if _, err := s.Store.Apply(replicated.Entry{Writer: stranger, Time: at}, change); err != nil {
					t.Fatal(err)
				}
			}
			test(s)
		})
	}
}

func (s tester[O]) object() audit.Object {
	return audit.Object{Kind: s.Kind, ID: s.id, ZoneID: s.ZoneID}
}

func (s tester[O]) apply(writer owners.Owner, change replicated.Change) (string, error) {
	s.Helper()
	if err := change.Check(); err != nil {
		s.Fatalf("%s: %v", change.Action(), err)
	}
	if touched, err := s.Touches(change, at); err != nil || len(touched.Objects) == 0 || touched.Objects[0].Kind != s.Kind {
		s.Fatalf("%s touches %+v, %v", change.Action(), touched, err)
	}
	applied, err := s.Store.Apply(replicated.Entry{Writer: writer, Time: at}, change)
	return s.encode(applied), err
}

func (s tester[O]) must(writer owners.Owner, change replicated.Change) string {
	s.Helper()
	applied, err := s.apply(writer, change)
	if err != nil {
		s.Fatalf("%s by %s: %v", change.Action(), writer, err)
	}
	return applied
}

// refused fails unless the change gives a refusal and leaves everything as it was.
func (s tester[O]) refused(writer owners.Owner, change replicated.Change) error {
	s.Helper()
	before := s.encode(s.Snapshot())
	_, err := s.apply(writer, change)
	if !errors.As(err, new(*problem.Problem)) {
		s.Fatalf("%s by %s gives %v, want a refusal", change.Action(), writer, err)
	}
	if after := s.encode(s.Snapshot()); after != before {
		s.Errorf("%s by %s was refused, and left\n%s\nand not\n%s", change.Action(), writer, after, before)
	}
	return err
}

// belongsTo fails unless this is the owner, and nobody else can change the object.
func (s tester[O]) belongsTo(want owners.Owner) {
	s.Helper()
	held, err := s.Held(s.object())
	if err != nil {
		s.Fatal(err)
	}
	var value struct{ Owner owners.Owner }
	if err := json.Unmarshal([]byte(s.encode(held.Value)), &value); err != nil || value.Owner != want {
		s.Errorf("the owner is %+v, %v, want %+v", value.Owner, err, want)
	}
	for _, writer := range []owners.Owner{owner, other, renamed} {
		if writer == want {
			s.owns(writer, s.object())
			continue
		}
		s.owns(writer)
		for _, operation := range []O{s.Replace, s.Delete} {
			err := s.refused(writer, s.Change(operation, s.id, true))
			if refusal, ok := errors.AsType[*owners.RefusedError](err); !ok || !refusal.Refusal.Equal(owners.Refusal{Type: problem.NotOwner, Owners: []owners.Owner{want}}) {
				s.Errorf("%s by %s gives %v, want a refusal that names %s", operation, writer, err, want)
			}
		}
	}
}

func (s tester[O]) owns(writer owners.Owner, want ...audit.Object) {
	s.Helper()
	if got := s.OwnedBy(writer); !slices.Equal(got, want) {
		s.Errorf("%s owns %+v, want %+v", writer, got, want)
	}
}

func (s tester[O]) encode(value any) string {
	s.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		s.Fatal(err)
	}
	return string(encoded)
}

func (s tester[O]) repeatedCreation() {
	created := s.must(owner, s.Change(s.Create, s.id, false))
	again := s.Change(s.Create, "second", false)
	if s.CreatedOnce {
		s.refused(owner, again)
	} else {
		before := s.encode(s.Snapshot())
		if applied := s.must(owner, again); applied != created {
			s.Errorf("the repeated creation gives %s, want %s", applied, created)
		}
		if after := s.encode(s.Snapshot()); after != before {
			s.Errorf("the repeated creation left\n%s\nand not\n%s", after, before)
		}
	}
	s.refused(owner, s.Change(s.Create, "second", true))
	s.belongsTo(owner)
}

func (s tester[O]) anotherWriter() {
	s.must(owner, s.Change(s.Create, s.id, false))
	s.belongsTo(owner)
	s.refused(other, s.Change(s.Create, "second", false))
	before := s.encode(s.Snapshot())
	s.must(owner, s.Change(s.Replace, s.id, true))
	if s.encode(s.Snapshot()) == before {
		s.Error("the owner's replacement changed nothing")
	}
	s.belongsTo(owner)
}

func (s tester[O]) takeover() {
	s.refused(other, s.Change(s.TakeOver, s.id, false))
	s.must(owner, s.Change(s.Create, s.id, false))
	s.must(other, s.Change(s.TakeOver, s.id, false))
	s.belongsTo(other)
	s.must(other, s.Change(s.Replace, s.id, true))
	s.belongsTo(other)
}

func (s tester[O]) newName() {
	s.must(owner, s.Change(s.Create, s.id, false))
	before := s.encode(s.Snapshot())
	s.RenameOwner(other, renamed)
	if after := s.encode(s.Snapshot()); after != before {
		s.Errorf("a new name of someone else left\n%s\nand not\n%s", after, before)
	}
	s.RenameOwner(owner, renamed)
	s.belongsTo(renamed)
	s.must(renamed, s.Change(s.Replace, s.id, true))
	s.belongsTo(renamed)
}

func (s tester[O]) owned() {
	s.owns(owner)
	s.must(owner, s.Change(s.Create, s.id, false))
	s.belongsTo(owner)
	s.must(owner, s.Change(s.Delete, s.id, false))
	s.owns(owner)
	held, err := s.Held(s.object())
	if s.ID != "" && !s.NoDefaults {
		if err != nil || bytes.Contains([]byte(s.encode(held.Value)), []byte(`"owner"`)) {
			s.Errorf("after the deletion the defaults are %+v, %v", held, err)
		}
		return
	}
	if refusal, ok := errors.AsType[*problem.Problem](err); !ok || refusal.Kind != problem.NotFound {
		s.Errorf("the deleted object is %+v, %v", held, err)
	}
}

func (s tester[O]) restore() {
	s.must(owner, s.Change(s.Create, s.id, false))
	restored := s
	restored.Store = s.newStore()
	replace, err := restored.PrepareRestore(s.Snapshot(), nil)
	if err != nil {
		s.Fatal(err)
	}
	restored.owns(owner)
	replace()
	if got, want := s.encode(restored.Snapshot()), s.encode(s.Snapshot()); got != want {
		s.Errorf("restored\n%s\nand not\n%s", got, want)
	}
	restored.belongsTo(owner)
}
