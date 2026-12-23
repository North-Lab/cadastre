package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/filtering"
	"github.com/North-Lab/cadastre/internal/identity"
	"github.com/North-Lab/cadastre/internal/networks"
	"github.com/North-Lab/cadastre/internal/nodes"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/tokens"
	"github.com/North-Lab/cadastre/internal/updatekeys"
	"github.com/North-Lab/cadastre/internal/virtualips"
	"github.com/North-Lab/cadastre/internal/wire"
	"github.com/North-Lab/cadastre/internal/zones"
)

// login records that someone logged in, and changes nothing else.
type login struct{}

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
	if entry.Time.IsZero() {
		return s.applyChange(entry, term)
	}
	action, _, err := entry.kind()
	if err != nil {
		return nil, err
	}
	defer s.prune(entry.Time)
	record := func(e audit.Entry) {
		e.Time, e.Origin, e.Action = entry.Time, entry.Origin, action
		if recorded, added := s.audit.Record(e); added {
			s.events.add(index, recorded)
		}
	}
	if entry.Login != nil {
		record(audit.Entry{Object: audit.Object{Kind: audit.Kind(entry.Writer.Kind), Name: entry.Writer.Name}})
	}
	if entry.Update != nil {
		applied, err := s.applyUpdate(*entry.Update)
		if err != nil {
			return nil, err
		}
		entry.Writer = applied.writer
		return applied.outcome, s.recordUpdate(applied, record)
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
	change, err := s.applyChange(entry, term)
	if err != nil {
		var refused *owners.RefusedError
		if errors.As(err, &refused) {
			record(audit.Entry{Object: before[0].object, Refused: &refused.Refusal})
		}
		return change, err
	}
	for i, object := range touched {
		is, err := s.held(object)
		if err != nil {
			return nil, err
		}
		recordDifference(record, before[i], is)
	}
	return change, nil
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
		blocking, err := s.held(recordSetObject(zones.RecordSet{ID: notOwned.RecordSetID, ZoneID: notOwned.ZoneID}))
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

// touchedBy returns every object that the change can make different, in the
// same order on every node. The first is the one that the change names. A login
// touches none. Any other change without one is an error, or it would be applied
// without an entry. A DNS update says itself what it changed.
func (s *replicatedState) touchedBy(entry logEntry) ([]audit.Object, error) {
	switch {
	case entry.Zones != nil:
		return s.touchedInZones(*entry.Zones)
	case entry.Settings != nil:
		return touchedInSettings(*entry.Settings)
	case entry.Networks != nil:
		return touchedInNetworks(*entry.Networks)
	case entry.Filtering != nil:
		return touchedInFiltering(*entry.Filtering)
	case entry.Tokens != nil:
		return s.touchedWithTokens(*entry.Tokens)
	case entry.UpdateKeys != nil:
		return s.touchedWithUpdateKeys(*entry.UpdateKeys)
	case entry.Identity != nil:
		return s.touchedInIdentity(*entry.Identity, entry.Time)
	case entry.Nodes != nil:
		return s.touchedInNodes(*entry.Nodes)
	case entry.VirtualIPs != nil:
		return touchedInVirtualIPs(*entry.VirtualIPs)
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
			if !set.Generated {
				touched = append(touched, recordSetObject(set.RecordSet))
			}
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
	case settings.CreateSnapshotSchedule, settings.ReplaceSnapshotSchedule, settings.ResetSnapshotSchedule, settings.TakeOverSnapshotSchedule:
		return []audit.Object{snapshotScheduleObject}, nil
	case settings.CreateUpstream, settings.ReplaceUpstream, settings.DeleteUpstream, settings.TakeOverUpstream:
		if change.Upstream != nil {
			return []audit.Object{upstreamObject(*change.Upstream)}, nil
		}
	case settings.CreateForwardingRule, settings.ReplaceForwardingRule, settings.DeleteForwardingRule, settings.TakeOverForwardingRule:
		if change.ForwardingRule != nil {
			return []audit.Object{ruleObject(*change.ForwardingRule)}, nil
		}
	case settings.CreateStaleAnswers, settings.ReplaceStaleAnswers, settings.ResetStaleAnswers, settings.TakeOverStaleAnswers:
		return []audit.Object{staleAnswersObject}, nil
	case settings.CreateQueryLog, settings.ReplaceQueryLog, settings.ResetQueryLog, settings.TakeOverQueryLog:
		return []audit.Object{queryLogObject}, nil
	}
	return nil, noTouched(change.Operation)
}

func touchedInNetworks(change networks.Change) ([]audit.Object, error) {
	switch change.Operation {
	case networks.CreateNetwork, networks.ReplaceNetwork, networks.DeleteNetwork, networks.TakeOverNetwork:
		if change.Network != nil {
			return []audit.Object{networkObject(*change.Network)}, nil
		}
	case networks.CreateClientGroup, networks.ReplaceClientGroup, networks.DeleteClientGroup, networks.TakeOverClientGroup:
		if change.ClientGroup != nil {
			return []audit.Object{clientGroupObject(*change.ClientGroup)}, nil
		}
	}
	return nil, noTouched(change.Operation)
}

func touchedInVirtualIPs(change virtualips.Change) ([]audit.Object, error) {
	switch change.Operation {
	case virtualips.Create, virtualips.Replace, virtualips.Delete, virtualips.TakeOver:
		if change.VirtualIP != nil {
			return []audit.Object{virtualIPObject(*change.VirtualIP)}, nil
		}
	}
	return nil, noTouched(change.Operation)
}

func touchedInFiltering(change filtering.Change) ([]audit.Object, error) {
	switch change.Operation {
	case filtering.CreatePolicy, filtering.ReplacePolicy, filtering.DeletePolicy, filtering.TakeOverPolicy:
		if change.Policy != nil {
			return []audit.Object{policyObject(*change.Policy)}, nil
		}
	case filtering.CreateDefaultPolicy, filtering.ReplaceDefaultPolicy, filtering.ResetDefaultPolicy, filtering.TakeOverDefaultPolicy:
		return []audit.Object{defaultPolicyObject}, nil
	case filtering.CreateBlocklist, filtering.ReplaceBlocklist, filtering.DeleteBlocklist, filtering.TakeOverBlocklist:
		if change.Blocklist != nil {
			return []audit.Object{blocklistObject(*change.Blocklist)}, nil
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
	object := tokenObject(*change.Token)
	if change.Operation != tokens.ReplaceToken {
		return []audit.Object{object}, nil
	}
	existing, err := s.tokens.Token(change.Token.ID)
	return s.withOwned(object, existing.Identity(), change.Token.Identity(), err)
}

// withOwned returns the object that a replacement names. If that gives it another
// identity, what the old one owns comes along, which can include the object
// itself. The error is that of finding the object as it was.
func (s *replicatedState) withOwned(object audit.Object, from, to owners.Owner, err error) ([]audit.Object, error) {
	if err != nil || from == to {
		return []audit.Object{object}, unlessNotFound(err)
	}
	others := slices.DeleteFunc(s.ownedBy(from), func(o audit.Object) bool { return o == object })
	return append([]audit.Object{object}, others...), nil
}

// touchedWithUpdateKeys includes what a key owns when it gets another name. A new
// spelling of the same name changes no owner.
func (s *replicatedState) touchedWithUpdateKeys(change updatekeys.Change) ([]audit.Object, error) {
	switch change.Operation {
	case updatekeys.CreateKey, updatekeys.ReplaceKey, updatekeys.DeleteKey, updatekeys.TakeOverKey:
	default:
		return nil, noTouched(change.Operation)
	}
	if change.Key == nil {
		return nil, noTouched(change.Operation)
	}
	object := updateKeyObject(*change.Key)
	if change.Operation != updatekeys.ReplaceKey {
		return []audit.Object{object}, nil
	}
	existing, err := s.updateKeys.Key(change.Key.ID)
	return s.withOwned(object, existing.Identity(), change.Key.Identity(), err)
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

func (s *replicatedState) touchedInNodes(change nodes.Change) ([]audit.Object, error) {
	if err := change.Check(); err != nil {
		return nil, err
	}
	switch change.Operation {
	case nodes.CreateAuthority:
		return []audit.Object{clusterCAObject, nodeObject(*change.Node)}, nil
	case nodes.CreateJoinToken, nodes.DeleteJoinToken:
		return []audit.Object{joinTokenObject(*change.Token)}, nil
	case nodes.JoinNode:
		token, _ := s.nodes.TokenWithHash(change.Token.Hash)
		return []audit.Object{nodeObject(*change.Node), joinTokenObject(token)}, nil
	case nodes.RemoveNode, nodes.SayVersion:
		return []audit.Object{nodeObject(*change.Node)}, nil
	case nodes.StartFormat:
		return []audit.Object{formatObject}, nil
	default:
		return nil, noTouched(change.Operation)
	}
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
	ownedSettings := s.settings.OwnedBy(owner)
	for _, upstream := range ownedSettings.Upstreams {
		owned = append(owned, upstreamObject(upstream))
	}
	for _, rule := range ownedSettings.ForwardingRules {
		owned = append(owned, ruleObject(rule))
	}
	for _, id := range ownedSettings.Singletons {
		// Such a setting has its kind as its ID.
		owned = append(owned, audit.Object{Kind: audit.Kind(id), ID: id})
	}
	ownedNetworks, groups := s.networks.OwnedBy(owner)
	for _, network := range ownedNetworks {
		owned = append(owned, networkObject(network))
	}
	for _, group := range groups {
		owned = append(owned, clientGroupObject(group))
	}
	policies, lists, ownsDefault := s.filtering.OwnedBy(owner)
	for _, policy := range policies {
		owned = append(owned, policyObject(policy))
	}
	for _, list := range lists {
		owned = append(owned, blocklistObject(list))
	}
	if ownsDefault {
		owned = append(owned, defaultPolicyObject)
	}
	for _, token := range s.tokens.OwnedBy(owner) {
		owned = append(owned, tokenObject(token))
	}
	for _, key := range s.updateKeys.OwnedBy(owner) {
		owned = append(owned, updateKeyObject(key))
	}
	if s.identity.OwnedBy(owner) {
		owned = append(owned, identityProviderObject)
	}
	for _, virtualIP := range s.virtualIPs.OwnedBy(owner) {
		owned = append(owned, virtualIPObject(virtualIP))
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

func ruleObject(r settings.ForwardingRule) audit.Object {
	return audit.Object{Kind: audit.ForwardingRule, ID: r.ID}
}

func networkObject(n networks.Network) audit.Object {
	return audit.Object{Kind: audit.Network, ID: n.ID}
}

func clientGroupObject(g networks.ClientGroup) audit.Object {
	return audit.Object{Kind: audit.ClientGroup, ID: g.ID}
}

func virtualIPObject(v virtualips.VirtualIP) audit.Object {
	return audit.Object{Kind: audit.VirtualIP, ID: v.ID}
}

func policyObject(p filtering.Policy) audit.Object {
	return audit.Object{Kind: audit.FilteringPolicy, ID: p.ID}
}

func blocklistObject(b filtering.Blocklist) audit.Object {
	return audit.Object{Kind: audit.Blocklist, ID: b.ID}
}

func tokenObject(t tokens.Token) audit.Object { return audit.Object{Kind: audit.APIToken, ID: t.ID} }

func updateKeyObject(k updatekeys.Key) audit.Object {
	return audit.Object{Kind: audit.UpdateKey, ID: k.ID}
}

func nodeObject(n nodes.Node) audit.Object { return audit.Object{Kind: audit.Node, ID: n.ID} }

func joinTokenObject(t nodes.JoinToken) audit.Object {
	return audit.Object{Kind: audit.JoinToken, ID: t.ID}
}

func sessionObject(s identity.Session) audit.Object {
	return audit.Object{Kind: audit.Session, ID: s.ID}
}

var (
	formatObject           = audit.Object{Kind: audit.Format, ID: "format"}
	clusterCAObject        = audit.Object{Kind: audit.ClusterCA, ID: nodes.AuthorityID}
	identityProviderObject = audit.Object{Kind: audit.IdentityProvider, ID: identity.ProviderID}
	clientAccessObject     = audit.Object{Kind: audit.ClientAccess, ID: settings.ClientAccessID}
	staleAnswersObject     = audit.Object{Kind: audit.StaleAnswers, ID: settings.StaleAnswersID}
	auditRetentionObject   = audit.Object{Kind: audit.AuditRetention, ID: settings.AuditRetentionID}
	queryLogObject         = audit.Object{Kind: audit.QueryLog, ID: settings.QueryLogID}
	snapshotScheduleObject = audit.Object{Kind: audit.SnapshotSchedule, ID: settings.SnapshotScheduleID}
	defaultPolicyObject    = audit.Object{Kind: audit.DefaultFilteringPolicy, ID: filtering.DefaultPolicyID}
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
		set, err := s.zones.RecordSet(object.ZoneID, object.ID)
		if err != nil {
			return held{object: object}, unlessNotFound(err)
		}
		return heldRecordSet(&set.RecordSet)
	case audit.Upstream:
		var upstream settings.Upstream
		upstream, err = s.settings.Upstream(object.ID)
		object.Name = upstream.Name
		value = upstreamValue{upstream, upstream.Protocol, upstream.MixWithEncrypted, upstream.OnlyForRules}
	case audit.ForwardingRule:
		var rule settings.ForwardingRule
		rule, err = s.settings.ForwardingRule(object.ID)
		object.Name = rule.Domain
		value = rule
	case audit.ClientAccess:
		value = clientAccessValue{object.ID, s.settings.ClientAccess()}
	case audit.StaleAnswers:
		value = staleAnswersValue{object.ID, s.settings.StaleAnswers()}
	case audit.AuditRetention:
		value = auditRetentionValue{object.ID, s.settings.AuditRetention()}
	case audit.QueryLog:
		value = queryLogValue{object.ID, s.settings.QueryLog()}
	case audit.SnapshotSchedule:
		value = snapshotScheduleValue{object.ID, s.settings.SnapshotSchedule()}
	case audit.Network:
		var network networks.Network
		network, err = s.networks.Network(object.ID)
		object.Name = network.Name
		value = network
	case audit.ClientGroup:
		var group networks.ClientGroup
		group, err = s.networks.ClientGroup(object.ID)
		object.Name = group.Name
		value = clientGroupValue{group, append([]string{}, group.NetworkIDs...), append([]string{}, group.AddressRanges...)}
	case audit.FilteringPolicy:
		var policy filtering.Policy
		policy, err = s.filtering.Policy(object.ID)
		object.Name = policy.Name
		value = policyValue{policy, append([]string{}, policy.Block...), append([]string{}, policy.Allow...)}
	case audit.Blocklist:
		var list filtering.Blocklist
		list, err = s.filtering.Blocklist(object.ID)
		object.Name = list.Name
		value = list
	case audit.DefaultFilteringPolicy:
		fallback := s.filtering.DefaultPolicy()
		value = defaultPolicyValue{object.ID, fallback.PolicyID, fallback.Owner}
	case audit.APIToken:
		var token tokens.Token
		token, err = s.tokens.Token(object.ID)
		object.Name, secret = token.Name, token.Hash
		token.Hash = ""
		value = token
	case audit.UpdateKey:
		var key updatekeys.Key
		key, err = s.updateKeys.Key(object.ID)
		object.Name, secret = key.Name, key.SealedSecret
		key.SealedSecret = ""
		value = key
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
	case audit.Node:
		node, ok := s.nodes.Roster().Named(object.ID)
		if !ok {
			return held{object: object}, nil
		}
		object.Name = node.ID
		value = nodeValue{node.ID, node.JoinedAt, node.Reads.Version, node.Reads.Format}
	case audit.Format:
		value = formatValue{object.ID, s.nodes.Format()}
	case audit.JoinToken:
		token, ok := s.nodes.Token(object.ID)
		if !ok {
			return held{object: object}, nil
		}
		secret, token.Hash = token.Hash, ""
		value = token
	case audit.VirtualIP:
		var virtualIP virtualips.VirtualIP
		virtualIP, err = s.virtualIPs.VirtualIP(object.ID)
		object.Name = virtualIP.Name
		value = virtualIPValue{virtualIP, append([]string{}, virtualIP.NodeAddresses...), append([]string{}, virtualIP.PreferredNodes...)}
	case audit.ClusterCA:
		authority := s.nodes.Roster().Authority
		if authority.SealedKey == "" {
			return held{object: object}, nil
		}
		secret = authority.SealedKey
		value = authorityValue{object.ID, nodes.Fingerprint(authority.Certificate)}
	default:
		return held{}, fmt.Errorf("the audit history does not know the kind of object %q", object.Kind)
	}
	if err != nil {
		return held{object: object}, unlessNotFound(err)
	}
	encoded, err := json.Marshal(value)
	return held{object, encoded, secret}, err
}

// heldRecordSet takes nil for one that does not exist.
func heldRecordSet(set *zones.RecordSet) (held, error) {
	if set == nil {
		return held{}, nil
	}
	object := recordSetObject(*set)
	object.Name, object.Type = set.Name, set.Type
	encoded, err := json.Marshal(recordSetValue{*set, set.ReverseRecords})
	return held{object: object, value: encoded}, err
}

// zoneValue leaves out the serial number, which every change to a record set
// raises without an entry for the zone. It always has the kind of zone, which
// the state leaves out for an authoritative one.
type zoneValue struct {
	zones.Zone
	Overlay bool      `json:"overlay"`
	Serial  *struct{} `json:"serial,omitempty"`
}

// recordSetValue always has the wish for reverse records, which the state leaves out
// while it is off.
type recordSetValue struct {
	zones.RecordSet
	ReverseRecords bool `json:"reverse_records"`
}

// upstreamValue always has what the state leaves out for a plain upstream.
type upstreamValue struct {
	settings.Upstream
	Protocol         wire.Protocol `json:"protocol"`
	MixWithEncrypted bool          `json:"mix_with_encrypted"`
	OnlyForRules     bool          `json:"only_for_rules"`
}

type clientAccessValue struct {
	ID string `json:"id"`
	settings.ClientAccess
}

type staleAnswersValue struct {
	ID string `json:"id"`
	settings.StaleAnswers
}

// clientGroupValue always has both lists.
type clientGroupValue struct {
	networks.ClientGroup
	NetworkIDs    []string `json:"network_ids"`
	AddressRanges []string `json:"address_ranges"`
}

// policyValue always has both lists of domains. It leaves out the blocklists while
// there are none, so that only a change which an older node stops at can write
// them, and no node keeps another history (ADR 0016).
type policyValue struct {
	filtering.Policy
	Block []string `json:"block"`
	Allow []string `json:"allow"`
}

// virtualIPValue always has both lists.
type virtualIPValue struct {
	virtualips.VirtualIP
	NodeAddresses  []string `json:"node_addresses"`
	PreferredNodes []string `json:"preferred_nodes"`
}

type defaultPolicyValue struct {
	ID       string       `json:"id"`
	PolicyID string       `json:"filtering_policy_id,omitempty"`
	Owner    owners.Owner `json:"owner,omitzero"`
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

type queryLogValue struct {
	ID string `json:"id"`
	settings.QueryLog
}

type auditRetentionValue struct {
	ID string `json:"id"`
	settings.AuditRetention
}

type snapshotScheduleValue struct {
	ID string `json:"id"`
	settings.SnapshotSchedule
}

type nodeValue struct {
	ID       string    `json:"id"`
	JoinedAt time.Time `json:"joined_at"`
	Version  string    `json:"version,omitempty"`
	Reads    int       `json:"reads_format,omitempty"`
}

type formatValue struct {
	ID string `json:"id"`
	nodes.Format
}

type authorityValue struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}
