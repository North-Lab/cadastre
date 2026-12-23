package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/filtering"
)

const (
	networksTag     = "Networks"
	clientGroupsTag = "Client groups"
	filteringTag    = "Filtering policies"

	defaultFilteringPolicyID = "default-filtering-policy"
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

type FilteringPolicySettings struct {
	Name          string   `json:"name" minLength:"1" maxLength:"63" pattern:"^[A-Za-z0-9._-]+$" patternDescription:"letters, digits, dots, hyphens and underscores" example:"family" doc:"What people call the filtering policy. No other filtering policy has it."`
	Block         []string `json:"block" required:"false" nullable:"false" example:"[\"ads.example.com\"]" doc:"Domains to block. Each covers the domain and everything below it."`
	Allow         []string `json:"allow" required:"false" nullable:"false" example:"[\"good.ads.example.com\"]" doc:"Domains never to block. Each covers the domain and everything below it, and wins over every block entry."`
	BlockedAnswer string   `json:"blocked_answer" required:"false" nullable:"false" default:"zero-address" enum:"zero-address,nxdomain" doc:"What a blocked name answers: zero-address is 0.0.0.0 or ::, and no data for other types. With nxdomain the name does not exist."`
}

type FilteringPolicy struct {
	ID string `json:"id" doc:"Never changes."`
	FilteringPolicySettings
	Owner *Owner `json:"owner,omitempty" doc:"Who created the filtering policy or took it over. Nobody else can change or delete it."`
}

type FilteringPolicyList struct {
	FilteringPolicies []FilteringPolicy `json:"filtering_policies" nullable:"false"`
}

type FilteringPolicyPath struct {
	FilteringPolicyID string `path:"filtering_policy_id"`
}

type DefaultFilteringPolicySettings struct {
	FilteringPolicyID string `json:"filtering_policy_id" minLength:"1" doc:"The ID of the filtering policy for clients in no client group."`
}

type DefaultFilteringPolicy struct {
	ID                string `json:"id" enum:"default-filtering-policy" doc:"Always the same, because there is only one."`
	FilteringPolicyID string `json:"filtering_policy_id,omitempty" doc:"The ID of the filtering policy for clients in no client group. Absent while nothing is filtered for them."`
	Owner             *Owner `json:"owner,omitempty" doc:"Who set the default or took it over. Nobody else can change or reset it. While there is none, anyone can set it."`
}

func registerFiltering(api huma.API, node *cluster.Node) {
	registerNetworks(api, node)
	registerClientGroups(api, node)
	registerFilteringPolicies(api, node)
	registerDefaultFilteringPolicy(api, node)
}

// readFiltering answers with what a function reads.
func readFiltering[T any](node *cluster.Node, read func(filtering.Reader) (T, error)) (*body[T], error) {
	store, err := node.Filtering()
	if err != nil {
		return nil, toHTTP(err)
	}
	result, err := read(store)
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[T]{result}, nil
}

func changeFiltering[T any](ctx context.Context, node *cluster.Node, change filtering.Change, result func(filtering.Change) T) (*body[T], error) {
	applied, err := node.ChangeFiltering(writerOf(ctx), change)
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[T]{result(applied)}, nil
}

func deleteFiltering(ctx context.Context, node *cluster.Node, change filtering.Change) (*struct{}, error) {
	_, err := node.ChangeFiltering(writerOf(ctx), change)
	return nil, toHTTP(err)
}

func registerNetworks(api huma.API, node *cluster.Node) {
	const (
		networksURL        = "/v1/networks"
		networkURL         = networksURL + "/{network_id}"
		networkTakeoverURL = networkURL + "/takeover"
	)
	change := func(ctx context.Context, operation filtering.Operation, id string, wanted NetworkSettings) (*body[Network], error) {
		return changeFiltering(ctx, node, filtering.Change{Operation: operation, Network: &filtering.Network{
			ID: id, Name: wanted.Name, AddressRange: wanted.AddressRange,
		}}, func(c filtering.Change) Network { return fromNetwork(*c.Network) })
	}

	registerProtected(api, newOperation("list-networks", http.MethodGet, networksURL, "Every network", networksTag),
		func(context.Context, *struct{}) (*body[NetworkList], error) {
			return readFiltering(node, func(store filtering.Reader) (NetworkList, error) {
				return NetworkList{convert(store.Networks(), fromNetwork)}, nil
			})
		})

	registerProtected(api, creation[Network](api, newOperation("create-network", http.MethodPost, networksURL, "Create a network", networksTag, http.StatusConflict)),
		func(ctx context.Context, in *body[NetworkSettings]) (*created[Network], error) {
			id := newID()
			network, err := change(ctx, filtering.CreateNetwork, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[Network]{creationStatus(id, network.Body.ID), network.Body}, nil
		})

	registerProtected(api, newOperation("get-network", http.MethodGet, networkURL, "One network", networksTag, http.StatusNotFound),
		func(_ context.Context, in *NetworkPath) (*body[Network], error) {
			return readFiltering(node, func(store filtering.Reader) (Network, error) {
				network, err := store.Network(in.NetworkID)
				return fromNetwork(network), err
			})
		})

	registerProtected(api, newOperation("replace-network", http.MethodPut, networkURL, "Replace a network's settings", networksTag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			NetworkPath
			Body NetworkSettings
		}) (*body[Network], error) {
			return change(ctx, filtering.ReplaceNetwork, in.NetworkID, in.Body)
		})

	registerProtected(api, described(newOperation("delete-network", http.MethodDelete, networkURL, "Delete a network", networksTag, http.StatusNotFound, http.StatusConflict),
		"It is a conflict while a client group has the network."),
		func(ctx context.Context, in *NetworkPath) (*struct{}, error) {
			return deleteFiltering(ctx, node, filtering.Change{Operation: filtering.DeleteNetwork, Network: &filtering.Network{ID: in.NetworkID}})
		})

	registerProtected(api, described(newOperation("take-over-network", http.MethodPost, networkTakeoverURL, "Become a network's owner", networksTag, http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *NetworkPath) (*body[Network], error) {
			return change(ctx, filtering.TakeOverNetwork, in.NetworkID, NetworkSettings{})
		})
}

func registerClientGroups(api huma.API, node *cluster.Node) {
	const (
		groupsURL        = "/v1/client-groups"
		groupURL         = groupsURL + "/{client_group_id}"
		groupTakeoverURL = groupURL + "/takeover"
	)
	change := func(ctx context.Context, operation filtering.Operation, id string, wanted ClientGroupSettings) (*body[ClientGroup], error) {
		return changeFiltering(ctx, node, filtering.Change{Operation: operation, ClientGroup: &filtering.ClientGroup{
			ID: id, Name: wanted.Name, NetworkIDs: wanted.NetworkIDs, AddressRanges: wanted.AddressRanges, PolicyID: wanted.FilteringPolicyID,
		}}, func(c filtering.Change) ClientGroup { return fromClientGroup(*c.ClientGroup) })
	}

	registerProtected(api, newOperation("list-client-groups", http.MethodGet, groupsURL, "Every client group", clientGroupsTag),
		func(context.Context, *struct{}) (*body[ClientGroupList], error) {
			return readFiltering(node, func(store filtering.Reader) (ClientGroupList, error) {
				return ClientGroupList{convert(store.ClientGroups(), fromClientGroup)}, nil
			})
		})

	registerProtected(api, creation[ClientGroup](api, newOperation("create-client-group", http.MethodPost, groupsURL, "Create a client group", clientGroupsTag, http.StatusConflict)),
		func(ctx context.Context, in *body[ClientGroupSettings]) (*created[ClientGroup], error) {
			id := newID()
			group, err := change(ctx, filtering.CreateClientGroup, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[ClientGroup]{creationStatus(id, group.Body.ID), group.Body}, nil
		})

	registerProtected(api, newOperation("get-client-group", http.MethodGet, groupURL, "One client group", clientGroupsTag, http.StatusNotFound),
		func(_ context.Context, in *ClientGroupPath) (*body[ClientGroup], error) {
			return readFiltering(node, func(store filtering.Reader) (ClientGroup, error) {
				group, err := store.ClientGroup(in.ClientGroupID)
				return fromClientGroup(group), err
			})
		})

	registerProtected(api, newOperation("replace-client-group", http.MethodPut, groupURL, "Replace a client group's settings", clientGroupsTag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			ClientGroupPath
			Body ClientGroupSettings
		}) (*body[ClientGroup], error) {
			return change(ctx, filtering.ReplaceClientGroup, in.ClientGroupID, in.Body)
		})

	registerProtected(api, newOperation("delete-client-group", http.MethodDelete, groupURL, "Delete a client group", clientGroupsTag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *ClientGroupPath) (*struct{}, error) {
			return deleteFiltering(ctx, node, filtering.Change{Operation: filtering.DeleteClientGroup, ClientGroup: &filtering.ClientGroup{ID: in.ClientGroupID}})
		})

	registerProtected(api, described(newOperation("take-over-client-group", http.MethodPost, groupTakeoverURL, "Become a client group's owner", clientGroupsTag, http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *ClientGroupPath) (*body[ClientGroup], error) {
			return change(ctx, filtering.TakeOverClientGroup, in.ClientGroupID, ClientGroupSettings{})
		})
}

func registerFilteringPolicies(api huma.API, node *cluster.Node) {
	const (
		policiesURL       = "/v1/filtering-policies"
		policyURL         = policiesURL + "/{filtering_policy_id}"
		policyTakeoverURL = policyURL + "/takeover"
	)
	change := func(ctx context.Context, operation filtering.Operation, id string, wanted FilteringPolicySettings) (*body[FilteringPolicy], error) {
		return changeFiltering(ctx, node, filtering.Change{Operation: operation, Policy: &filtering.Policy{
			ID: id, Name: wanted.Name, Block: wanted.Block, Allow: wanted.Allow, BlockedAnswer: filtering.BlockedAnswer(wanted.BlockedAnswer),
		}}, func(c filtering.Change) FilteringPolicy { return fromFilteringPolicy(*c.Policy) })
	}

	registerProtected(api, newOperation("list-filtering-policies", http.MethodGet, policiesURL, "Every filtering policy", filteringTag),
		func(context.Context, *struct{}) (*body[FilteringPolicyList], error) {
			return readFiltering(node, func(store filtering.Reader) (FilteringPolicyList, error) {
				return FilteringPolicyList{convert(store.Policies(), fromFilteringPolicy)}, nil
			})
		})

	registerProtected(api, creation[FilteringPolicy](api, newOperation("create-filtering-policy", http.MethodPost, policiesURL, "Create a filtering policy", filteringTag, http.StatusConflict)),
		func(ctx context.Context, in *body[FilteringPolicySettings]) (*created[FilteringPolicy], error) {
			id := newID()
			policy, err := change(ctx, filtering.CreatePolicy, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[FilteringPolicy]{creationStatus(id, policy.Body.ID), policy.Body}, nil
		})

	registerProtected(api, newOperation("get-filtering-policy", http.MethodGet, policyURL, "One filtering policy", filteringTag, http.StatusNotFound),
		func(_ context.Context, in *FilteringPolicyPath) (*body[FilteringPolicy], error) {
			return readFiltering(node, func(store filtering.Reader) (FilteringPolicy, error) {
				policy, err := store.Policy(in.FilteringPolicyID)
				return fromFilteringPolicy(policy), err
			})
		})

	registerProtected(api, newOperation("replace-filtering-policy", http.MethodPut, policyURL, "Replace a filtering policy's settings", filteringTag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			FilteringPolicyPath
			Body FilteringPolicySettings
		}) (*body[FilteringPolicy], error) {
			return change(ctx, filtering.ReplacePolicy, in.FilteringPolicyID, in.Body)
		})

	registerProtected(api, described(newOperation("delete-filtering-policy", http.MethodDelete, policyURL, "Delete a filtering policy", filteringTag, http.StatusNotFound, http.StatusConflict),
		"It is a conflict while a client group has the policy, or while it is the default."),
		func(ctx context.Context, in *FilteringPolicyPath) (*struct{}, error) {
			return deleteFiltering(ctx, node, filtering.Change{Operation: filtering.DeletePolicy, Policy: &filtering.Policy{ID: in.FilteringPolicyID}})
		})

	registerProtected(api, described(newOperation("take-over-filtering-policy", http.MethodPost, policyTakeoverURL, "Become a filtering policy's owner", filteringTag, http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *FilteringPolicyPath) (*body[FilteringPolicy], error) {
			return change(ctx, filtering.TakeOverPolicy, in.FilteringPolicyID, FilteringPolicySettings{})
		})
}

func registerDefaultFilteringPolicy(api huma.API, node *cluster.Node) {
	const (
		defaultURL         = "/v1/default-filtering-policy"
		defaultTakeoverURL = defaultURL + "/takeover"
	)
	change := func(ctx context.Context, operation filtering.Operation, wanted DefaultFilteringPolicySettings) (*body[DefaultFilteringPolicy], error) {
		return changeFiltering(ctx, node, filtering.Change{Operation: operation, DefaultPolicy: &filtering.DefaultPolicy{PolicyID: wanted.FilteringPolicyID}},
			func(c filtering.Change) DefaultFilteringPolicy { return fromDefaultPolicy(*c.DefaultPolicy) })
	}

	registerProtected(api, newOperation("get-default-filtering-policy", http.MethodGet, defaultURL, "The filtering policy for clients in no client group", filteringTag),
		func(context.Context, *struct{}) (*body[DefaultFilteringPolicy], error) {
			return readFiltering(node, func(store filtering.Reader) (DefaultFilteringPolicy, error) {
				policy, _ := store.DefaultPolicy()
				return fromDefaultPolicy(policy), nil
			})
		})

	create := newOperation("create-default-filtering-policy", http.MethodPost, defaultURL, "Set the filtering policy for clients in no client group, unless it is already set", filteringTag, http.StatusConflict)
	create.DefaultStatus = http.StatusCreated
	create.Description = "It is a conflict if anything has set it already, even to the same policy."
	registerProtected(api, create,
		func(ctx context.Context, in *body[DefaultFilteringPolicySettings]) (*body[DefaultFilteringPolicy], error) {
			return change(ctx, filtering.CreateDefaultPolicy, in.Body)
		})

	registerProtected(api, newOperation("replace-default-filtering-policy", http.MethodPut, defaultURL, "Replace the filtering policy for clients in no client group", filteringTag, http.StatusConflict),
		func(ctx context.Context, in *body[DefaultFilteringPolicySettings]) (*body[DefaultFilteringPolicy], error) {
			return change(ctx, filtering.ReplaceDefaultPolicy, in.Body)
		})

	registerProtected(api, newOperation("reset-default-filtering-policy", http.MethodDelete, defaultURL, "Filter nothing for clients in no client group", filteringTag, http.StatusConflict),
		func(ctx context.Context, _ *struct{}) (*struct{}, error) {
			return deleteFiltering(ctx, node, filtering.Change{Operation: filtering.ResetDefaultPolicy})
		})

	registerProtected(api, described(newOperation("take-over-default-filtering-policy", http.MethodPost, defaultTakeoverURL, "Become the owner of the default filtering policy", filteringTag, http.StatusNotFound), takeoverText+" It is not found while there is no default."),
		func(ctx context.Context, _ *struct{}) (*body[DefaultFilteringPolicy], error) {
			return change(ctx, filtering.TakeOverDefaultPolicy, DefaultFilteringPolicySettings{})
		})
}

// convert never returns nil, which JSON would show as null.
func convert[From, To any](all []From, one func(From) To) []To {
	converted := make([]To, len(all))
	for i, from := range all {
		converted[i] = one(from)
	}
	return converted
}

func listed(texts []string) []string { return append([]string{}, texts...) }

func fromNetwork(n filtering.Network) Network {
	return Network{n.ID, NetworkSettings{n.Name, n.AddressRange}, fromOwner(n.Owner)}
}

func fromClientGroup(g filtering.ClientGroup) ClientGroup {
	return ClientGroup{g.ID, ClientGroupSettings{g.Name, listed(g.NetworkIDs), listed(g.AddressRanges), g.PolicyID}, fromOwner(g.Owner)}
}

func fromFilteringPolicy(p filtering.Policy) FilteringPolicy {
	return FilteringPolicy{p.ID, FilteringPolicySettings{p.Name, listed(p.Block), listed(p.Allow), string(p.BlockedAnswer)}, fromOwner(p.Owner)}
}

func fromDefaultPolicy(d filtering.DefaultPolicy) DefaultFilteringPolicy {
	return DefaultFilteringPolicy{defaultFilteringPolicyID, d.PolicyID, fromOwner(d.Owner)}
}
