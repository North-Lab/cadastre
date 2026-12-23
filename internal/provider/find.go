package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/North-Lab/cadastre/internal/client"
)

// errNoZone is wrapped by the error for a name that no zone has.
var errNoZone = errors.New("there is no zone")

func findZone(ctx context.Context, api *client.Client, name string) (client.Zone, error) {
	list, err := call[client.ZoneList](api.ListZones(ctx))
	if err != nil {
		return client.Zone{}, err
	}
	return zoneNamed(list.Zones, name)
}

func findZoneByIDOrName(ctx context.Context, api *client.Client, text string) (client.Zone, error) {
	list, err := call[client.ZoneList](api.ListZones(ctx))
	if err != nil {
		return client.Zone{}, err
	}
	if i := slices.IndexFunc(list.Zones, func(z client.Zone) bool { return z.Id == text }); i >= 0 {
		return list.Zones[i], nil
	}
	return zoneNamed(list.Zones, text)
}

func zoneNamed(zones []client.Zone, name string) (client.Zone, error) {
	i := slices.IndexFunc(zones, func(z client.Zone) bool { return sameName(z.Name, name) })
	if i < 0 {
		return client.Zone{}, fmt.Errorf("%w with the name %q", errNoZone, name)
	}
	return zones[i], nil
}

func findRecordSet(ctx context.Context, api *client.Client, zoneID, name, recordType string) (client.RecordSet, error) {
	list, err := call[client.RecordSetList](api.ListRecordSets(ctx, zoneID))
	if err != nil {
		return client.RecordSet{}, err
	}
	i := slices.IndexFunc(list.RecordSets, func(s client.RecordSet) bool {
		return string(s.Type) == recordType && sameName(s.Name, name)
	})
	if i < 0 {
		return client.RecordSet{}, fmt.Errorf("the zone has no %s record set for %q", recordType, name)
	}
	return list.RecordSets[i], nil
}
