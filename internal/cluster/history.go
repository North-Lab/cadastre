package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/zones"
)

// login records that someone logged in, and changes nothing else.
type login struct{}

func (login) Action() string { return loginAction }
func (login) Check() error   { return nil }

const (
	loginAction  = "log-in"
	updateAction = "update-record-sets"
)

// held is an object as the audit history shows it. The value is nil for one
// that does not exist.
type held struct {
	object audit.Object
	value  json.RawMessage
	// secret only shows whether the secret is another one.
	secret string
}

// applyAndRecord adds an entry for each object that the change made different.
// An entry of the log without a time is from before there was an audit history.
// The new audit entries also go to the event stream, for the change with this index.
func (s *replicatedState) applyAndRecord(entry logEntry, index, term uint64) (any, error) {
	name, change, err := entry.change()
	if err != nil {
		return nil, err
	}
	record := func(audit.Entry) {}
	if !entry.Time.IsZero() {
		defer s.prune(entry.Time)
		record = func(e audit.Entry) {
			e.Time, e.Origin, e.Action = entry.Time, entry.Origin, change.Action()
			if recorded, added := s.audit.Record(e); added {
				s.events.add(index, recorded)
			}
		}
	}
	switch {
	case entry.Login != nil:
		record(audit.Entry{Object: audit.Object{Kind: audit.Kind(entry.Writer.Kind), Name: entry.Writer.Name}})
		return nil, nil
	case entry.Update != nil:
		applied, err := s.applyUpdate(*entry.Update)
		if err != nil {
			return nil, err
		}
		entry.Writer = applied.writer
		return applied.outcome, s.recordUpdate(applied, record)
	}
	store, err := s.store(name)
	if err != nil {
		return nil, err
	}
	return s.applyTo(store, replicated.Entry{Writer: entry.Writer, Time: entry.Time, Term: term}, change, record)
}

// applyTo makes a change in its store, and lets an owner that gets another name keep what
// it owns, in every store.
func (s *replicatedState) applyTo(store replicated.Store, from replicated.Entry, change replicated.Change, record func(audit.Entry)) (any, error) {
	touched, err := store.Touches(change, from.Time)
	if err != nil {
		return nil, err
	}
	objects := touched.Objects
	if renamed := touched.Renamed; renamed != nil {
		// The owner can own itself.
		objects = append(objects, slices.DeleteFunc(s.ownedBy(renamed.From), func(o audit.Object) bool { return slices.Contains(touched.Objects, o) })...)
	}
	before := make([]held, len(objects))
	for i, object := range objects {
		if before[i], err = s.held(object); err != nil {
			return nil, err
		}
	}
	applied, err := store.Apply(from, change)
	if err != nil {
		var refused *owners.RefusedError
		if errors.As(err, &refused) {
			record(audit.Entry{Object: before[0].object, Refused: &refused.Refusal})
		}
		return applied, err
	}
	if renamed := touched.Renamed; renamed != nil {
		for _, each := range s.stores {
			each.RenameOwner(renamed.From, renamed.To)
		}
	}
	for i, object := range objects {
		is, err := s.held(object)
		if err != nil {
			return nil, err
		}
		recordDifference(record, before[i], is)
	}
	return applied, nil
}

func recordDifference(record func(audit.Entry), was, is held) {
	if bytes.Equal(was.value, is.value) && was.secret == is.secret {
		return
	}
	object := is.object
	if is.value == nil {
		object = was.object
	}
	record(audit.Entry{
		Object: object, Before: was.value, After: is.value,
		SecretChanged: is.value != nil && was.secret != is.secret,
	})
}

func (s *replicatedState) recordUpdate(applied appliedUpdate, record func(audit.Entry)) error {
	if notOwned := applied.outcome.NotOwned; notOwned != nil {
		blocking, err := s.held(audit.Object{Kind: audit.RecordSet, ID: notOwned.RecordSetID, ZoneID: notOwned.ZoneID})
		if err != nil {
			return err
		}
		record(audit.Entry{Object: blocking.object, Refused: &notOwned.Refusal})
	}
	for _, set := range applied.changed {
		was, err := heldRecordSet(set.Before)
		if err != nil {
			return err
		}
		is, err := heldRecordSet(set.After)
		if err != nil {
			return err
		}
		recordDifference(record, was, is)
	}
	return nil
}

func (s *replicatedState) prune(now time.Time) {
	retention := s.settings.AuditRetention()
	s.audit.Prune(now.Add(-retention.MaxAge()), retention.MaxSize())
}

// unlessNotFound returns the error of a lookup, unless it only says that the
// object does not exist. Any other one taken for that would make a false entry.
func unlessNotFound(err error) error {
	var refusal *problem.Problem
	if errors.As(err, &refusal) && refusal.Kind == problem.NotFound {
		return nil
	}
	if err != nil {
		// Only the text, because wrapping a *problem.Problem would make this a refusal.
		return errors.New("the audit history cannot read an object: " + err.Error())
	}
	return nil
}

func (s *replicatedState) ownedBy(owner owners.Owner) (owned []audit.Object) {
	for _, store := range s.stores {
		owned = append(owned, store.OwnedBy(owner)...)
	}
	return owned
}

func (s *replicatedState) held(object audit.Object) (held, error) {
	i := slices.IndexFunc(s.stores, func(store namedStore) bool { return slices.Contains(store.kinds, object.Kind) })
	if i < 0 {
		return held{}, fmt.Errorf("the audit history does not know the kind of object %q", object.Kind)
	}
	found, err := s.stores[i].Held(object)
	if err != nil {
		return held{object: object}, unlessNotFound(err)
	}
	return newHeld(object, found)
}

func newHeld(object audit.Object, from replicated.Held) (held, error) {
	object.Name, object.Type = from.Name, from.Type
	encoded, err := json.Marshal(from.Value)
	return held{object, encoded, from.Secret}, err
}

// heldRecordSet takes nil for one that does not exist.
func heldRecordSet(set *zones.RecordSet) (held, error) {
	if set == nil {
		return held{}, nil
	}
	return newHeld(set.Held())
}
