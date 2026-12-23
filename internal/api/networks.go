package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/networks"
)

const (
	networksTag     = "Networks"
	clientGroupsTag = "Client groups"
)

type NetworkSettings struct {
	Name         string `json:"name" minLength:"1" maxLength:"63" pattern:"^[A-Za-z0-9._-]+$" patternDescription:"letters, digits, dots, hyphens and underscores" example:"lan" doc:"What people call the network. No other network has it."`
	AddressRange string `json:"address_range" example:"192.168.1.0/24" doc:"The network's addresses, such as 192.0.2.0/24 or 2001:db8::/64."`
}

type Network struct {
	ID string `json:"id" doc:"Never changes."`
	NetworkSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who created the network or took it over. Nobody else can change or delete it."`
}

type NetworkList struct {
	Networks []Network `json:"networks" nullable:"false"`
}

type NetworkPath struct {
	NetworkID string `path:"network_id"`
}

type ClientGroupSettings struct {
	Name              string   `json:"name" minLength:"1" maxLength:"63" pattern:"^[A-Za-z0-9._-]+$" patternDescription:"letters, digits, dots, hyphens and underscores" example:"tv" doc:"What people call the client group. No other client group has it."`
	NetworkIDs        []string `json:"network_ids" required:"false" nullable:"false" doc:"The IDs of the networks whose clients are in the group."`
	AddressRanges     []string `json:"address_ranges" required:"false" nullable:"false" example:"[\"192.168.1.20/32\"]" doc:"More address ranges whose clients are in the group, such as 192.0.2.7/32 for one device. A client in several groups gets the one with the most specific range, so no two groups can have the same range."`
	FilteringPolicyID string   `json:"filtering_policy_id,omitempty" minLength:"1" doc:"The ID of the group's filtering policy. Without one, nothing is filtered for the group, whatever the default filtering policy is."`
}

type ClientGroup struct {
	ID string `json:"id" doc:"Never changes."`
	ClientGroupSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who created the client group or took it over. Nobody else can change or delete it."`
}

type ClientGroupList struct {
	ClientGroups []ClientGroup `json:"client_groups" nullable:"false"`
}

type ClientGroupPath struct {
	ClientGroupID string `path:"client_group_id"`
}

func registerNetworks(api huma.API, node *cluster.Node) {
	const (
		networksURL        = "/v1/networks"
		networkURL         = networksURL + "/{network_id}"
		networkTakeoverURL = networkURL + "/takeover"
	)
	change := func(ctx context.Context, operation networks.Operation, id string, wanted NetworkSettings) (*body[Network], error) {
		return changeWith(ctx, node.ChangeNetworks, networks.Change{Operation: operation, Network: &networks.Network{
			ID: id, Name: wanted.Name, AddressRange: wanted.AddressRange,
		}}, func(c networks.Change) Network { return fromNetwork(*c.Network) })
	}

	registerProtected(api, newOperation("list-networks", http.MethodGet, networksURL, "Every network", networksTag),
		func(context.Context, *struct{}) (*body[NetworkList], error) {
			return readFrom(node.Networks, func(store networks.Reader) (NetworkList, error) {
				return NetworkList{convert(store.Networks(), fromNetwork)}, nil
			})
		})

	registerProtected(api, creation[Network](api, newOperation("create-network", http.MethodPost, networksURL, "Create a network", networksTag, http.StatusConflict)),
		func(ctx context.Context, in *body[NetworkSettings]) (*created[Network], error) {
			id := cluster.NewID()
			network, err := change(ctx, networks.CreateNetwork, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[Network]{creationStatus(id, network.Body.ID), network.Body}, nil
		})

	registerProtected(api, newOperation("get-network", http.MethodGet, networkURL, "One network", networksTag, http.StatusNotFound),
		func(_ context.Context, in *NetworkPath) (*body[Network], error) {
			return readFrom(node.Networks, func(store networks.Reader) (Network, error) {
				network, err := store.Network(in.NetworkID)
				return fromNetwork(network), err
			})
		})

	registerProtected(api, newOperation("replace-network", http.MethodPut, networkURL, "Replace a network's settings", networksTag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			NetworkPath
			Body NetworkSettings
		}) (*body[Network], error) {
			return change(ctx, networks.ReplaceNetwork, in.NetworkID, in.Body)
		})

	registerProtected(api, described(newOperation("delete-network", http.MethodDelete, networkURL, "Delete a network", networksTag, http.StatusNotFound, http.StatusConflict),
		"It is a conflict while a client group has the network."),
		func(ctx context.Context, in *NetworkPath) (*struct{}, error) {
			return deleteWith(ctx, node.ChangeNetworks, networks.Change{Operation: networks.DeleteNetwork, Network: &networks.Network{ID: in.NetworkID}})
		})

	registerProtected(api, described(newOperation("take-over-network", http.MethodPost, networkTakeoverURL, "Become a network's owner", networksTag, http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *NetworkPath) (*body[Network], error) {
			return change(ctx, networks.TakeOverNetwork, in.NetworkID, NetworkSettings{})
		})
}

func registerClientGroups(api huma.API, node *cluster.Node) {
	const (
		groupsURL        = "/v1/client-groups"
		groupURL         = groupsURL + "/{client_group_id}"
		groupTakeoverURL = groupURL + "/takeover"
	)
	change := func(ctx context.Context, operation networks.Operation, id string, wanted ClientGroupSettings) (*body[ClientGroup], error) {
		return changeWith(ctx, node.ChangeNetworks, networks.Change{Operation: operation, ClientGroup: &networks.ClientGroup{
			ID: id, Name: wanted.Name, NetworkIDs: wanted.NetworkIDs, AddressRanges: wanted.AddressRanges, PolicyID: wanted.FilteringPolicyID,
		}}, func(c networks.Change) ClientGroup { return fromClientGroup(*c.ClientGroup) })
	}

	registerProtected(api, newOperation("list-client-groups", http.MethodGet, groupsURL, "Every client group", clientGroupsTag),
		func(context.Context, *struct{}) (*body[ClientGroupList], error) {
			return readFrom(node.Networks, func(store networks.Reader) (ClientGroupList, error) {
				return ClientGroupList{convert(store.ClientGroups(), fromClientGroup)}, nil
			})
		})

	registerProtected(api, creation[ClientGroup](api, newOperation("create-client-group", http.MethodPost, groupsURL, "Create a client group", clientGroupsTag, http.StatusConflict)),
		func(ctx context.Context, in *body[ClientGroupSettings]) (*created[ClientGroup], error) {
			id := cluster.NewID()
			group, err := change(ctx, networks.CreateClientGroup, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[ClientGroup]{creationStatus(id, group.Body.ID), group.Body}, nil
		})

	registerProtected(api, newOperation("get-client-group", http.MethodGet, groupURL, "One client group", clientGroupsTag, http.StatusNotFound),
		func(_ context.Context, in *ClientGroupPath) (*body[ClientGroup], error) {
			return readFrom(node.Networks, func(store networks.Reader) (ClientGroup, error) {
				group, err := store.ClientGroup(in.ClientGroupID)
				return fromClientGroup(group), err
			})
		})

	registerProtected(api, newOperation("replace-client-group", http.MethodPut, groupURL, "Replace a client group's settings", clientGroupsTag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			ClientGroupPath
			Body ClientGroupSettings
		}) (*body[ClientGroup], error) {
			return change(ctx, networks.ReplaceClientGroup, in.ClientGroupID, in.Body)
		})

	registerProtected(api, newOperation("delete-client-group", http.MethodDelete, groupURL, "Delete a client group", clientGroupsTag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *ClientGroupPath) (*struct{}, error) {
			return deleteWith(ctx, node.ChangeNetworks, networks.Change{Operation: networks.DeleteClientGroup, ClientGroup: &networks.ClientGroup{ID: in.ClientGroupID}})
		})

	registerProtected(api, described(newOperation("take-over-client-group", http.MethodPost, groupTakeoverURL, "Become a client group's owner", clientGroupsTag, http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *ClientGroupPath) (*body[ClientGroup], error) {
			return change(ctx, networks.TakeOverClientGroup, in.ClientGroupID, ClientGroupSettings{})
		})
}

func fromNetwork(n networks.Network) Network {
	return Network{n.ID, NetworkSettings{n.Name, n.AddressRange}, fromOwner(n.Owner)}
}

func fromClientGroup(g networks.ClientGroup) ClientGroup {
	return ClientGroup{g.ID, ClientGroupSettings{g.Name, listed(g.NetworkIDs), listed(g.AddressRanges), g.PolicyID}, fromOwner(g.Owner)}
}
