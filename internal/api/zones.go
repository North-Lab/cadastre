package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/zones"
)

const zonesTag = "Zones"

type ZoneSettings struct {
	Name    string `json:"name" example:"home.example." doc:"The full name of the zone. The trailing dot is optional. It cannot be changed, except for its case."`
	Overlay bool   `json:"overlay" required:"false" nullable:"false" default:"false" doc:"Whether a name without a record set in the zone is asked upstream, so that the zone overrides part of a public domain. Otherwise the zone is authoritative, and such a name does not exist."`
	SOA     SOA    `json:"soa" required:"false" doc:"The settings of the zone's SOA record."`
}

// SOA has pointers because Huma would replace a 0 that was sent with the default.
type SOA struct {
	PrimaryServer string  `json:"primary_server" required:"false" nullable:"false" minLength:"1" example:"ns1.home.example." doc:"The full name of the zone's primary server. The default is the name of the zone."`
	Mailbox       string  `json:"mailbox" required:"false" nullable:"false" minLength:"1" default:"nobody.invalid." doc:"The address of the person in charge, written as a name: the first dot stands for the @, and a dot before it is written \\."`
	Refresh       *uint32 `json:"refresh" required:"false" nullable:"false" default:"3600" maximum:"2147483647" doc:"Seconds between checks by a secondary server."`
	Retry         *uint32 `json:"retry" required:"false" nullable:"false" default:"1200" maximum:"2147483647" doc:"Seconds before a secondary server repeats a failed check."`
	Expire        *uint32 `json:"expire" required:"false" nullable:"false" default:"604800" maximum:"2147483647" doc:"Seconds after which a secondary server that gets no answer stops serving the zone."`
	NegativeTTL   *uint32 `json:"negative_ttl" required:"false" nullable:"false" default:"300" maximum:"2147483647" doc:"Seconds for which clients may remember that a name or type does not exist, unless ttl is shorter."`
	TTL           *uint32 `json:"ttl" required:"false" nullable:"false" default:"3600" maximum:"2147483647" doc:"Seconds for which clients may remember the SOA record."`
}

type Zone struct {
	ID string `json:"id" doc:"Never changes."`
	ZoneSettings
	Owner  *Owner `json:"owner,omitempty" doc:"Who created the zone or took it over. Nobody else can change or delete it, but others can have record sets in it."`
	Serial uint32 `json:"serial" doc:"Increases with every change to the zone or its record sets."`
}

type ZoneList struct {
	Zones []Zone `json:"zones" nullable:"false"`
}

type RecordSetSettings struct {
	Name           string   `json:"name" example:"www.home.example." doc:"The full name, in the zone. The trailing dot is optional. A first label of * makes a wildcard. It cannot be changed, except for its case."`
	Type           string   `json:"type" example:"A" doc:"The name of a record type, such as A, SRV or HTTPS, in capitals. It cannot be changed. Types that only exist in messages, that signing makes or that Cadastre makes itself are refused."`
	TTL            uint32   `json:"ttl" maximum:"2147483647" doc:"Seconds for which clients may remember the values."`
	Values         []string `json:"values" minItems:"1" nullable:"false" example:"[\"192.0.2.1\"]" doc:"Each value in zone-file syntax, such as 10 mail.home.example. for MX. Names in it must be full, with the trailing dot. TXT strings must be in double quotes."`
	ReverseRecords bool     `json:"reverse_records" required:"false" default:"false" doc:"Whether Cadastre generates a PTR record for each address, as long as a zone for it exists. Only for A and AAAA, and not for a wildcard."`
}

type RecordSet struct {
	ID     string `json:"id" doc:"Never changes."`
	ZoneID string `json:"zone_id"`
	RecordSetSettings
	Owner            *Owner            `json:"owner,omitempty" doc:"Who created the record set or took it over. Nobody else can change or delete it. A generated one has none."`
	Generated        bool              `json:"generated,omitempty" doc:"Set for a PTR record set that Cadastre generates for record sets with reverse_records. It cannot be changed, deleted or taken over. Creating a record set in its place replaces it."`
	ReverseConflicts []ReverseConflict `json:"reverse_conflicts,omitempty" nullable:"false" doc:"The addresses that have a reverse zone, but no generated PTR record, because something else is in the way."`
}

type ReverseConflict struct {
	Address string `json:"address" doc:"As it is written in values."`
	Reason  string `json:"reason"`
}

type RecordSetList struct {
	RecordSets []RecordSet `json:"record_sets" nullable:"false"`
}

type ZonePath struct {
	ZoneID string `path:"zone_id"`
}

type RecordSetPath struct {
	ZoneID      string `path:"zone_id"`
	RecordSetID string `path:"record_set_id"`
}

func registerZones(api huma.API, node *cluster.Node) {
	const (
		zonesURL             = "/v1/zones"
		zoneURL              = zonesURL + "/{zone_id}"
		recordSetsURL        = zoneURL + "/record-sets"
		recordSetURL         = recordSetsURL + "/{record_set_id}"
		zoneTakeoverURL      = zoneURL + "/takeover"
		recordSetTakeoverURL = recordSetURL + "/takeover"
	)
	operation := func(id, method, path, summary string, statuses ...int) huma.Operation {
		return newOperation(id, method, path, summary, zonesTag, statuses...)
	}

	registerProtected(api, operation("list-zones", http.MethodGet, zonesURL, "Every zone"),
		func(context.Context, *struct{}) (*body[ZoneList], error) {
			store, err := node.Zones()
			if err != nil {
				return nil, toHTTP(err)
			}
			list := ZoneList{Zones: []Zone{}}
			for _, z := range store.Zones() {
				list.Zones = append(list.Zones, fromZone(z))
			}
			return &body[ZoneList]{list}, nil
		})

	registerProtected(api, creation[Zone](api, operation("create-zone", http.MethodPost, zonesURL, "Create a zone", http.StatusConflict)),
		func(ctx context.Context, in *body[ZoneSettings]) (*created[Zone], error) {
			id := cluster.NewID()
			zone, err := changeZone(ctx, node, zones.CreateZone, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[Zone]{creationStatus(id, zone.Body.ID), zone.Body}, nil
		})

	registerProtected(api, operation("get-zone", http.MethodGet, zoneURL, "One zone", http.StatusNotFound),
		func(_ context.Context, in *ZonePath) (*body[Zone], error) {
			store, err := node.Zones()
			if err != nil {
				return nil, toHTTP(err)
			}
			z, err := store.Zone(in.ZoneID)
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[Zone]{fromZone(z)}, nil
		})

	registerProtected(api, operation("replace-zone", http.MethodPut, zoneURL, "Replace a zone's settings", http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			ZonePath
			Body ZoneSettings
		}) (*body[Zone], error) {
			return changeZone(ctx, node, zones.ReplaceZone, in.ZoneID, in.Body)
		})

	registerProtected(api, operation("delete-zone", http.MethodDelete, zoneURL, "Delete a zone and its record sets", http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			ZonePath
			Force bool `query:"force" doc:"Also delete the record sets that belong to others. Without it, a zone that has any is not deleted."`
		}) (*struct{}, error) {
			_, err := node.ChangeZones(originOf(ctx), zones.Change{Operation: zones.DeleteZone, Zone: &zones.Zone{ID: in.ZoneID}, Force: in.Force})
			return nil, toHTTP(err)
		})

	registerProtected(api, described(operation("take-over-zone", http.MethodPost, zoneTakeoverURL, "Become a zone's owner", http.StatusNotFound), takeoverText+" The record sets in the zone keep their owners."),
		func(ctx context.Context, in *ZonePath) (*body[Zone], error) {
			applied, err := node.ChangeZones(originOf(ctx), zones.Change{Operation: zones.TakeOverZone, Zone: &zones.Zone{ID: in.ZoneID}})
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[Zone]{fromZone(*applied.Zone)}, nil
		})

	registerProtected(api, operation("list-record-sets", http.MethodGet, recordSetsURL, "Every record set in a zone", http.StatusNotFound),
		func(_ context.Context, in *ZonePath) (*body[RecordSetList], error) {
			store, err := node.Zones()
			if err != nil {
				return nil, toHTTP(err)
			}
			sets, err := store.RecordSets(in.ZoneID)
			if err != nil {
				return nil, toHTTP(err)
			}
			list := RecordSetList{RecordSets: []RecordSet{}}
			for _, set := range sets {
				list.RecordSets = append(list.RecordSets, fromRecordSet(set))
			}
			return &body[RecordSetList]{list}, nil
		})

	registerProtected(api, creation[RecordSet](api, operation("create-record-set", http.MethodPost, recordSetsURL, "Create a record set", http.StatusNotFound, http.StatusConflict)),
		func(ctx context.Context, in *struct {
			ZonePath
			Body RecordSetSettings
		}) (*created[RecordSet], error) {
			id := cluster.NewID()
			set, err := changeRecordSet(ctx, node, zones.CreateRecordSet, in.ZoneID, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[RecordSet]{creationStatus(id, set.Body.ID), set.Body}, nil
		})

	registerProtected(api, operation("get-record-set", http.MethodGet, recordSetURL, "One record set", http.StatusNotFound),
		func(_ context.Context, in *RecordSetPath) (*body[RecordSet], error) {
			store, err := node.Zones()
			if err != nil {
				return nil, toHTTP(err)
			}
			set, err := store.RecordSet(in.ZoneID, in.RecordSetID)
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[RecordSet]{fromRecordSet(set)}, nil
		})

	registerProtected(api, operation("replace-record-set", http.MethodPut, recordSetURL, "Replace a record set's TTL and values", http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			RecordSetPath
			Body RecordSetSettings
		}) (*body[RecordSet], error) {
			return changeRecordSet(ctx, node, zones.ReplaceRecordSet, in.ZoneID, in.RecordSetID, in.Body)
		})

	registerProtected(api, operation("delete-record-set", http.MethodDelete, recordSetURL, "Delete a record set", http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *RecordSetPath) (*struct{}, error) {
			_, err := node.ChangeZones(originOf(ctx), zones.Change{Operation: zones.DeleteRecordSet, RecordSet: &zones.RecordSet{ID: in.RecordSetID, ZoneID: in.ZoneID}})
			return nil, toHTTP(err)
		})

	registerProtected(api, described(operation("take-over-record-set", http.MethodPost, recordSetTakeoverURL, "Become a record set's owner", http.StatusNotFound, http.StatusConflict), takeoverText),
		func(ctx context.Context, in *RecordSetPath) (*body[RecordSet], error) {
			applied, err := node.ChangeZones(originOf(ctx), zones.Change{Operation: zones.TakeOverRecordSet, RecordSet: &zones.RecordSet{ID: in.RecordSetID, ZoneID: in.ZoneID}})
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[RecordSet]{fromRecordSet(*applied.RecordSet)}, nil
		})
}

type created[T any] struct {
	Status int
	Body   T
}

// creationStatus tells a new object, which has the ID chosen for it, from one
// that already existed.
func creationStatus(chosenID, id string) int {
	if id == chosenID {
		return http.StatusCreated
	}
	return http.StatusOK
}

func changeZone(ctx context.Context, node *cluster.Node, operation zones.Operation, id string, settings ZoneSettings) (*body[Zone], error) {
	if settings.SOA.PrimaryServer == "" {
		settings.SOA.PrimaryServer = settings.Name
	}
	applied, err := node.ChangeZones(originOf(ctx), zones.Change{Operation: operation, Zone: &zones.Zone{
		ID: id, Name: settings.Name, Overlay: settings.Overlay, SOA: settings.SOA.toZones(),
	}})
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[Zone]{fromZone(*applied.Zone)}, nil
}

func changeRecordSet(ctx context.Context, node *cluster.Node, operation zones.Operation, zoneID, id string, settings RecordSetSettings) (*body[RecordSet], error) {
	applied, err := node.ChangeZones(originOf(ctx), zones.Change{Operation: operation, RecordSet: &zones.RecordSet{
		ID: id, ZoneID: zoneID, Name: settings.Name, Type: settings.Type, TTL: settings.TTL, Values: settings.Values, ReverseRecords: settings.ReverseRecords,
	}})
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[RecordSet]{fromRecordSet(*applied.RecordSet)}, nil
}

func fromZone(z zones.Zone) Zone {
	return Zone{z.ID, ZoneSettings{z.Name, z.Overlay, fromSOA(z.SOA)}, fromOwner(z.Owner), z.Serial}
}

func fromRecordSet(set zones.ShownRecordSet) RecordSet {
	var conflicts []ReverseConflict
	for _, c := range set.ReverseConflicts {
		conflicts = append(conflicts, ReverseConflict(c))
	}
	return RecordSet{
		set.ID, set.ZoneID, RecordSetSettings{set.Name, set.Type, set.TTL, set.Values, set.ReverseRecords},
		fromOwner(set.Owner), set.Generated, conflicts,
	}
}

func (s SOA) toZones() zones.SOA {
	return zones.SOA{
		PrimaryServer: s.PrimaryServer, Mailbox: s.Mailbox,
		Refresh: *s.Refresh, Retry: *s.Retry, Expire: *s.Expire, NegativeTTL: *s.NegativeTTL, TTL: *s.TTL,
	}
}

func fromSOA(s zones.SOA) SOA {
	return SOA{
		PrimaryServer: s.PrimaryServer, Mailbox: s.Mailbox,
		Refresh: &s.Refresh, Retry: &s.Retry, Expire: &s.Expire, NegativeTTL: &s.NegativeTTL, TTL: &s.TTL,
	}
}
