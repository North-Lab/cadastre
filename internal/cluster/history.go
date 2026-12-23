package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/zones"
)

// login records that someone logged in, and changes nothing else.
type login struct{}

const loginAction = "log-in"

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
func (s *replicatedState) applyAndRecord(entry logEntry) (any, error) {
	if entry.Time.IsZero() {
		return s.applyChange(entry)
	}
	defer s.prune(entry.Time)
	record := func(e audit.Entry) {
		e.Time, e.Origin, e.Action = entry.Time, entry.Origin, entry.action()
		s.audit.Record(e)
	}
	if entry.Login != nil {
		record(audit.Entry{Object: audit.Object{Kind: audit.Kind(entry.Writer.Kind), Name: entry.Writer.Name}})
	}

	touched := s.touchedBy(entry)
	before := make([]held, len(touched))
	for i, object := range touched {
		before[i] = s.held(object)
	}
	change, err := s.applyChange(entry)
	if err != nil {
		if reason, ok := refusedForItsOwner(err); ok {
			record(audit.Entry{Object: before[0].object, Refused: reason})
		}
		return change, err
	}
	for i, object := range touched {
		was, is := before[i], s.held(object)
		if bytes.Equal(was.value, is.value) && was.secret == is.secret {
			continue
		}
		if is.value != nil {
			object = is.object
		} else {
			object = was.object
		}
		record(audit.Entry{
			Object: object, Before: was.value, After: is.value,
			SecretChanged: is.value != nil && was.secret != is.secret,
		})
	}
	return change, nil
}

func (s *replicatedState) prune(now time.Time) {
	retention := s.settings.AuditRetention()
	s.audit.Prune(now.Add(-retention.MaxAge()), retention.MaxSize())
}

func refusedForItsOwner(err error) (reason string, ok bool) {
	var refusal *problem.Problem
	if !errors.As(err, &refusal) || refusal.Type != problem.NotOwner && refusal.Type != problem.ZoneHoldsOthers {
		return "", false
	}
	return refusal.Reason, true
}

func (e logEntry) action() string {
	switch {
	case e.Zones != nil:
		return string(e.Zones.Operation)
	case e.Settings != nil:
		return string(e.Settings.Operation)
	case e.Tokens != nil:
		return string(e.Tokens.Operation)
	default:
		return loginAction
	}
}

// touchedBy returns every object that the change can make different, in the
// same order on every node. The first is the one that the change names.
func (s *replicatedState) touchedBy(entry logEntry) []audit.Object {
	switch {
	case entry.Zones != nil:
		return s.touchedInZones(*entry.Zones)
	case entry.Settings != nil:
		return touchedInSettings(*entry.Settings)
	case entry.Tokens != nil:
		return s.touchedWithTokens(*entry.Tokens)
	default:
		return nil
	}
}

func (s *replicatedState) touchedInZones(change zones.Change) []audit.Object {
	switch {
	case change.RecordSet != nil:
		return []audit.Object{recordSetObject(*change.RecordSet)}
	case change.Zone == nil:
		return nil
	}
	touched := []audit.Object{zoneObject(*change.Zone)}
	if change.Operation == zones.DeleteZone {
		sets, _ := s.zones.RecordSets(change.Zone.ID)
		for _, set := range sets {
			touched = append(touched, recordSetObject(set))
		}
	}
	return touched
}

func touchedInSettings(change settings.Change) []audit.Object {
	switch change.Operation {
	case settings.CreateClientAccess, settings.ReplaceClientAccess, settings.ResetClientAccess, settings.TakeOverClientAccess:
		return []audit.Object{clientAccessObject}
	case settings.CreateAuditRetention, settings.ReplaceAuditRetention, settings.ResetAuditRetention, settings.TakeOverAuditRetention:
		return []audit.Object{auditRetentionObject}
	}
	if change.Upstream == nil {
		return nil
	}
	return []audit.Object{upstreamObject(*change.Upstream)}
}

// touchedWithTokens includes what a token owns when it gets another name.
func (s *replicatedState) touchedWithTokens(change tokens.Change) []audit.Object {
	if change.Token == nil {
		return nil
	}
	touched := []audit.Object{tokenObject(*change.Token)}
	existing, err := s.tokens.Token(change.Token.ID)
	if err != nil || change.Operation != tokens.ReplaceToken || existing.Name == change.Token.Name {
		return touched
	}
	return append(touched, slices.DeleteFunc(s.ownedBy(existing.Identity()), func(o audit.Object) bool { return o == touched[0] })...)
}

func (s *replicatedState) ownedBy(owner owners.Owner) []audit.Object {
	var owned []audit.Object
	for _, zone := range s.zones.Zones() {
		if zone.Owner == owner {
			owned = append(owned, zoneObject(zone))
		}
		sets, _ := s.zones.RecordSets(zone.ID)
		for _, set := range sets {
			if set.Owner == owner {
				owned = append(owned, recordSetObject(set))
			}
		}
	}
	for _, upstream := range s.settings.Upstreams() {
		if upstream.Owner == owner {
			owned = append(owned, upstreamObject(upstream))
		}
	}
	if s.settings.ClientAccess().Owner == owner {
		owned = append(owned, clientAccessObject)
	}
	if s.settings.AuditRetention().Owner == owner {
		owned = append(owned, auditRetentionObject)
	}
	for _, token := range s.tokens.Tokens() {
		if token.Owner == owner {
			owned = append(owned, tokenObject(token))
		}
	}
	return owned
}

// The names stay out of these, because a change need not hold them. held adds them.

func zoneObject(z zones.Zone) audit.Object { return audit.Object{Kind: audit.Zone, ID: z.ID} }

func recordSetObject(set zones.RecordSet) audit.Object {
	return audit.Object{Kind: audit.RecordSet, ID: set.ID, ZoneID: set.ZoneID}
}

func upstreamObject(u settings.Upstream) audit.Object {
	return audit.Object{Kind: audit.Upstream, ID: u.ID}
}

func tokenObject(t tokens.Token) audit.Object { return audit.Object{Kind: audit.APIToken, ID: t.ID} }

var (
	clientAccessObject   = audit.Object{Kind: audit.ClientAccess, ID: settings.ClientAccessID}
	auditRetentionObject = audit.Object{Kind: audit.AuditRetention, ID: settings.AuditRetentionID}
)

// held needs a case for each kind of object, and must leave every secret out
// of the value.
func (s *replicatedState) held(object audit.Object) held {
	var value any
	var secret string
	var err error
	switch object.Kind {
	case audit.Zone:
		var zone zones.Zone
		zone, err = s.zones.Zone(object.ID)
		object.Name = zone.Name
		value = zoneValue{Zone: zone, Overlay: zone.Overlay}
	case audit.RecordSet:
		var set zones.RecordSet
		set, err = s.zones.RecordSet(object.ZoneID, object.ID)
		object.Name, object.Type = set.Name, set.Type
		value = set
	case audit.Upstream:
		var upstream settings.Upstream
		upstream, err = s.settings.Upstream(object.ID)
		object.Name = upstream.Name
		value = upstream
	case audit.ClientAccess:
		value = s.settings.ClientAccess()
	case audit.AuditRetention:
		value = s.settings.AuditRetention()
	case audit.APIToken:
		var token tokens.Token
		token, err = s.tokens.Token(object.ID)
		object.Name, secret = token.Name, token.Hash
		token.Hash = ""
		value = token
	}
	if err != nil {
		return held{object: object}
	}
	encoded, _ := json.Marshal(value)
	return held{object, encoded, secret}
}

// zoneValue leaves out the serial number, which every change to a record set
// raises without an entry for the zone. It always has the kind of zone, which
// the state leaves out for an authoritative one.
type zoneValue struct {
	zones.Zone
	Overlay bool      `json:"overlay"`
	Serial  *struct{} `json:"serial,omitempty"`
}
