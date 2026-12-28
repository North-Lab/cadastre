// Package replicatedtest has the set of tests that says what an owned object must do. It
// runs at the contract between the Core and a store (package replicated), so it is the
// same for every kind.
package replicatedtest

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
)

// Subject is a new store to test.
type Subject struct {
	replicated.Store
	save func() any
	// restore reads a part as a node does, from JSON.
	restore func(encoded []byte) (replace func(), err error)
}

// Of takes the other parts of a snapshot that the store needs to restore its own, and nil
// if it needs none.
func Of[C replicated.Change, R, S any](store replicated.Typed[C, R, S], others replicated.Others) Subject {
	return Subject{
		Store: replicated.Untyped(store),
		save:  func() any { return store.Snapshot() },
		restore: func(encoded []byte) (func(), error) {
			var saved S
			if err := json.Unmarshal(encoded, &saved); err != nil {
				return nil, err
			}
			return store.PrepareRestore(saved, others)
		},
	}
}

// Case is an Owned or an Unowned.
type Case interface {
	kind() audit.Kind
	run(t *testing.T, newStore func() Subject)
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
	// Named is set for a kind whose objects make changes to their own kind, and so can own
	// themselves. It makes a creation or a replacement, and says which owner the object
	// with that name is.
	Named func(operation O, id, name string) (replicated.Change, owners.Owner)
}

// Unowned names a kind of the store whose objects have no owner.
type Unowned audit.Kind

func (u Unowned) kind() audit.Kind                    { return audit.Kind(u) }
func (Unowned) run(*testing.T, func() Subject)        {}
func (o Owned[O]) kind() audit.Kind                   { return o.Kind }
func (o Owned[O]) run(t *testing.T, n func() Subject) { runOwned(t, o, n) }

// Run fails if the store has a kind that is in no case.
func Run(t *testing.T, newStore func() Subject, cases ...Case) {
	t.Helper()
	empty := newStore()
	if held, err := empty.Held(audit.Object{Kind: "unknown", ID: "unknown"}); err == nil || errors.As(err, new(*problem.Problem)) {
		t.Errorf("an object of an unknown kind is %+v, %v", held, err)
	}
	known := empty.Kinds()
	for _, kind := range known {
		if _, err := empty.Held(audit.Object{Kind: kind, ID: string(kind)}); err != nil && !isRefusal(err, problem.NotFound) {
			t.Errorf("the store cannot read its own kind %s: %v", kind, err)
		}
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
	Subject
	newStore func() Subject
	id       string
}

func runOwned[O ~string](t *testing.T, kind Owned[O], newStore func() Subject) {
	tests := map[string]func(tester[O]){
		"a repeated creation":     tester[O].repeatedCreation,
		"another writer":          tester[O].anotherWriter,
		"a takeover":              tester[O].takeover,
		"a new name of the owner": tester[O].newName,
		"what an owner owns":      tester[O].owned,
		"a restore":               tester[O].restored,
	}
	if kind.Named != nil {
		tests["an owner of itself"] = tester[O].ownerOfItself
	}
	for name, test := range tests {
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

func isRefusal(err error, kind problem.Kind) bool {
	refusal, ok := errors.AsType[*problem.Problem](err)
	return ok && refusal.Kind == kind
}

// refused fails unless the change gives this kind of refusal and leaves everything as it was.
func (s tester[O]) refused(kind problem.Kind, writer owners.Owner, change replicated.Change) error {
	s.Helper()
	before := s.snapshot()
	_, err := s.apply(writer, change)
	if !isRefusal(err, kind) {
		s.Fatalf("%s by %s gives %#v, want a refusal of the kind %d", change.Action(), writer, err, kind)
	}
	if after := s.snapshot(); after != before {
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
			err := s.refused(problem.Conflict, writer, s.Change(operation, s.id, true))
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

func (s tester[O]) snapshot() string {
	s.Helper()
	return s.encode(s.save())
}

// withoutOwner is all that the audit history can tell of the object, except its owner.
func (s tester[O]) withoutOwner() string {
	s.Helper()
	held, err := s.Held(s.object())
	if err != nil {
		s.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(s.encode(held.Value)), &value); err != nil {
		s.Fatal(err)
	}
	delete(value, "owner")
	held.Value = value
	return s.encode(held)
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
		s.refused(problem.Conflict, owner, again)
	} else {
		before := s.snapshot()
		if applied := s.must(owner, again); applied != created {
			s.Errorf("the repeated creation gives %s, want %s", applied, created)
		}
		if after := s.snapshot(); after != before {
			s.Errorf("the repeated creation left\n%s\nand not\n%s", after, before)
		}
	}
	s.refused(problem.Conflict, owner, s.Change(s.Create, "second", true))
	s.belongsTo(owner)
}

func (s tester[O]) anotherWriter() {
	s.must(owner, s.Change(s.Create, s.id, false))
	s.belongsTo(owner)
	s.refused(problem.Conflict, other, s.Change(s.Create, "second", false))
	before := s.snapshot()
	s.must(owner, s.Change(s.Replace, s.id, true))
	if s.snapshot() == before {
		s.Error("the owner's replacement changed nothing")
	}
	s.belongsTo(owner)
}

func (s tester[O]) takeover() {
	s.refused(problem.NotFound, other, s.Change(s.TakeOver, s.id, true))
	s.must(owner, s.Change(s.Create, s.id, false))
	before := s.withoutOwner()
	s.must(other, s.Change(s.TakeOver, s.id, true))
	if after := s.withoutOwner(); after != before {
		s.Errorf("the takeover changed more than the owner, to\n%s\nfrom\n%s", after, before)
	}
	s.belongsTo(other)
	s.must(other, s.Change(s.Replace, s.id, true))
	s.belongsTo(other)
}

func (s tester[O]) newName() {
	s.must(owner, s.Change(s.Create, s.id, false))
	before := s.snapshot()
	s.RenameOwner(other, renamed)
	if after := s.snapshot(); after != before {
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
	if !isRefusal(err, problem.NotFound) {
		s.Errorf("the deleted object is %+v, %v", held, err)
	}
}

func (s tester[O]) restored() {
	s.must(owner, s.Change(s.Create, s.id, false))
	restored := s
	restored.Subject = s.newStore()
	replace, err := restored.restore([]byte(s.snapshot()))
	if err != nil {
		s.Fatal(err)
	}
	restored.owns(owner)
	replace()
	// Their JSON would be the same without a field that it cannot hold.
	if got, want := restored.save(), s.save(); !reflect.DeepEqual(got, want) {
		s.Errorf("restored\n%+v\nand not\n%+v", got, want)
	}
	restored.belongsTo(owner)
}

func (s tester[O]) ownerOfItself() {
	create, before := s.Named(s.Create, s.id, "before")
	s.must(before, create)
	rename, after := s.Named(s.Replace, s.id, "after")
	touched, err := s.Touches(rename, at)
	if want := (replicated.Renamed{From: before, To: after}); err != nil || touched.Renamed == nil || *touched.Renamed != want {
		s.Fatalf("a new name touches %+v, %v, want %+v", touched, err, want)
	}
	given := s.must(before, rename)
	s.RenameOwner(before, after)
	s.owns(before)
	s.owns(after, s.object())
	if again := s.must(after, rename); given != again {
		s.Errorf("the writer of the new name gets\n%s\nand not\n%s", given, again)
	}
}
