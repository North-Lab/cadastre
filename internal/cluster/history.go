package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/wire"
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

	touched, err := s.touchedBy(entry)
	if err != nil {
		return nil, err
	}
	before := make([]held, len(touched))
	for i, object := range touched {
		if before[i], err = s.held(object); err != nil {
			return nil, err
		}
	}
	change, err := s.applyChange(entry)
	if err != nil {
		var refused *owners.RefusedError
		if errors.As(err, &refused) {
			record(audit.Entry{Object: before[0].object, Refused: &refused.Refusal})
		}
		return change, err
	}
	for i, object := range touched {
		was := before[i]
		is, err := s.held(object)
		if err != nil {
			return nil, err
		}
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

func (e logEntry) action() string {
	switch {
	case e.Zones != nil:
		return string(e.Zones.Operation)
	case e.Settings != nil:
		return string(e.Settings.Operation)
	case e.Tokens != nil:
		return string(e.Tokens.Operation)
	case e.Identity != nil:
		return string(e.Identity.Operation)
	default:
		return loginAction
	}
}

// touchedBy returns every object that the change can make different, in the
// same order on every node. The first is the one that the change names. Only a
// login touches none: any other change without one is an error, or it would be
// applied without an entry.
func (s *replicatedState) touchedBy(entry logEntry) ([]audit.Object, error) {
	switch {
	case entry.Zones != nil:
		return s.touchedInZones(*entry.Zones)
	case entry.Settings != nil:
		return touchedInSettings(*entry.Settings)
	case entry.Tokens != nil:
		return s.touchedWithTokens(*entry.Tokens)
	case entry.Identity != nil:
		return s.touchedInIdentity(*entry.Identity, entry.Time)
	case entry.Login != nil:
		return nil, nil
	default:
		return nil, errUnknownChange
	}
}

func noTouched[O ~string](operation O) error {
	return fmt.Errorf("the audit history does not know what the change %q touches", operation)
}

func (s *replicatedState) touchedInZones(change zones.Change) ([]audit.Object, error) {
	switch change.Operation {
	case zones.CreateRecordSet, zones.ReplaceRecordSet, zones.DeleteRecordSet, zones.TakeOverRecordSet:
		if change.RecordSet != nil {
			return []audit.Object{recordSetObject(*change.RecordSet)}, nil
		}
	case zones.CreateZone, zones.ReplaceZone, zones.TakeOverZone:
		if change.Zone != nil {
			return []audit.Object{zoneObject(*change.Zone)}, nil
		}
	case zones.DeleteZone:
		if change.Zone == nil {
			break
		}
		touched := []audit.Object{zoneObject(*change.Zone)}
		sets, err := s.zones.RecordSets(change.Zone.ID)
		if err := unlessNotFound(err); err != nil {
			return nil, err
		}
		for _, set := range sets {
			touched = append(touched, recordSetObject(set))
		}
		return touched, nil
	}
	return nil, noTouched(change.Operation)
}

func touchedInSettings(change settings.Change) ([]audit.Object, error) {
	switch change.Operation {
	case settings.CreateClientAccess, settings.ReplaceClientAccess, settings.ResetClientAccess, settings.TakeOverClientAccess:
		return []audit.Object{clientAccessObject}, nil
	case settings.CreateAuditRetention, settings.ReplaceAuditRetention, settings.ResetAuditRetention, settings.TakeOverAuditRetention:
		return []audit.Object{auditRetentionObject}, nil
	case settings.CreateUpstream, settings.ReplaceUpstream, settings.DeleteUpstream, settings.TakeOverUpstream:
		if change.Upstream != nil {
			return []audit.Object{upstreamObject(*change.Upstream)}, nil
		}
	}
	return nil, noTouched(change.Operation)
}

// touchedWithTokens includes what a token owns when it gets another name.
func (s *replicatedState) touchedWithTokens(change tokens.Change) ([]audit.Object, error) {
	switch change.Operation {
	case tokens.CreateToken, tokens.ReplaceToken, tokens.DeleteToken, tokens.TakeOverToken:
	default:
		return nil, noTouched(change.Operation)
	}
	if change.Token == nil {
		return nil, noTouched(change.Operation)
	}
	touched := []audit.Object{tokenObject(*change.Token)}
	existing, err := s.tokens.Token(change.Token.ID)
	if err := unlessNotFound(err); err != nil {
		return nil, err
	}
	if err != nil || change.Operation != tokens.ReplaceToken || existing.Name == change.Token.Name {
		return touched, nil
	}
	return append(touched, slices.DeleteFunc(s.ownedBy(existing.Identity()), func(o audit.Object) bool { return o == touched[0] })...), nil
}

// touchedInIdentity includes the sessions that a change can end. One that has
// expired is only forgotten, and nobody ended it, so it is left out.
func (s *replicatedState) touchedInIdentity(change identity.Change, now time.Time) ([]audit.Object, error) {
	var touched []audit.Object
	var ends func(identity.Session) bool
	switch change.Operation {
	case identity.CreateProvider, identity.TakeOverProvider:
		return []audit.Object{identityProviderObject}, nil
	case identity.ReplaceProvider, identity.DeleteProvider:
		touched = []audit.Object{identityProviderObject}
		ends = func(identity.Session) bool { return true }
	case identity.CreateSession, identity.DeleteSession:
		if change.Session == nil {
			return nil, noTouched(change.Operation)
		}
		touched = []audit.Object{sessionObject(*change.Session)}
		// A new session can push out the oldest one of the same person.
		ends = func(session identity.Session) bool {
			return change.Operation == identity.CreateSession && session.Subject == change.Session.Subject && session.ID != change.Session.ID
		}
	default:
		return nil, noTouched(change.Operation)
	}
	for _, session := range s.identity.Sessions() {
		if ends(session) && now.Before(session.ExpiresAt) {
			touched = append(touched, sessionObject(session))
		}
	}
	return touched, nil
}

func (s *replicatedState) ownedBy(owner owners.Owner) []audit.Object {
	var owned []audit.Object
	ownedZones, sets := s.zones.OwnedBy(owner)
	for _, zone := range ownedZones {
		owned = append(owned, zoneObject(zone))
	}
	for _, set := range sets {
		owned = append(owned, recordSetObject(set))
	}
	upstreams, access, retention := s.settings.OwnedBy(owner)
	for _, upstream := range upstreams {
		owned = append(owned, upstreamObject(upstream))
	}
	if access {
		owned = append(owned, clientAccessObject)
	}
	if retention {
		owned = append(owned, auditRetentionObject)
	}
	for _, token := range s.tokens.OwnedBy(owner) {
		owned = append(owned, tokenObject(token))
	}
	if s.identity.OwnedBy(owner) {
		owned = append(owned, identityProviderObject)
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

func sessionObject(s identity.Session) audit.Object {
	return audit.Object{Kind: audit.Session, ID: s.ID}
}

var (
	identityProviderObject = audit.Object{Kind: audit.IdentityProvider, ID: identity.ProviderID}
	clientAccessObject     = audit.Object{Kind: audit.ClientAccess, ID: settings.ClientAccessID}
	auditRetentionObject   = audit.Object{Kind: audit.AuditRetention, ID: settings.AuditRetentionID}
)

// held needs a case for each kind of object. The value has the fields that the
// API shows, and every secret must stay out of it. Nodes with other fields keep
// other histories, so new ones need the care that ADR 0016 describes.
func (s *replicatedState) held(object audit.Object) (held, error) {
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
		value = upstreamValue{upstream, upstream.Protocol, upstream.MixWithEncrypted}
	case audit.ClientAccess:
		value = clientAccessValue{object.ID, s.settings.ClientAccess()}
	case audit.AuditRetention:
		value = auditRetentionValue{object.ID, s.settings.AuditRetention()}
	case audit.APIToken:
		var token tokens.Token
		token, err = s.tokens.Token(object.ID)
		object.Name, secret = token.Name, token.Hash
		token.Hash = ""
		value = token
	case audit.IdentityProvider:
		var provider identity.Provider
		provider, err = s.identity.Provider()
		value = providerValue{
			object.ID, provider, append([]string{}, provider.AdminGroups...), append([]string{}, provider.ReadOnlyGroups...),
		}
	case audit.Session:
		var session identity.Session
		session, err = s.identity.Session(object.ID)
		object.Name, secret = session.Identity().Name, session.Hash
		value = sessionValue{session.Subject, session.ExpiresAt}
	default:
		return held{}, fmt.Errorf("the audit history does not know the kind of object %q", object.Kind)
	}
	if err != nil {
		return held{object: object}, unlessNotFound(err)
	}
	encoded, err := json.Marshal(value)
	return held{object, encoded, secret}, err
}

// zoneValue leaves out the serial number, which every change to a record set
// raises without an entry for the zone. It always has the kind of zone, which
// the state leaves out for an authoritative one.
type zoneValue struct {
	zones.Zone
	Overlay bool      `json:"overlay"`
	Serial  *struct{} `json:"serial,omitempty"`
}

// upstreamValue always has what the state leaves out for a plain upstream.
type upstreamValue struct {
	settings.Upstream
	Protocol         wire.Protocol `json:"protocol"`
	MixWithEncrypted bool          `json:"mix_with_encrypted"`
}

type clientAccessValue struct {
	ID string `json:"id"`
	settings.ClientAccess
}

// providerValue always has both lists of groups.
type providerValue struct {
	ID string `json:"id"`
	identity.Provider
	AdminGroups    []string `json:"admin_groups"`
	ReadOnlyGroups []string `json:"read_only_groups"`
}

// sessionValue leaves out the person's groups, which the API shows to nobody, and
// the role, which the provider's settings can change without a change of the session.
type sessionValue struct {
	Subject   string    `json:"subject"`
	ExpiresAt time.Time `json:"expires_at"`
}

type auditRetentionValue struct {
	ID string `json:"id"`
	settings.AuditRetention
}
