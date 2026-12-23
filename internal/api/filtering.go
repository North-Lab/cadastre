package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/filtering"
)

const (
	filteringTag = "Filtering policies"

	defaultFilteringPolicyID = "default-filtering-policy"
)

type FilteringPolicySettings struct {
	Name          string   `json:"name" minLength:"1" maxLength:"63" pattern:"^[A-Za-z0-9._-]+$" patternDescription:"letters, digits, dots, hyphens and underscores" example:"family" doc:"What people call the filtering policy. No other filtering policy has it."`
	Block         []string `json:"block" required:"false" nullable:"false" example:"[\"ads.example.com\"]" doc:"Domains to block. Each covers the domain and everything below it."`
	Allow         []string `json:"allow" required:"false" nullable:"false" example:"[\"good.ads.example.com\"]" doc:"Domains never to block. Each covers the domain and everything below it, and wins over every block entry."`
	BlockedAnswer string   `json:"blocked_answer" required:"false" nullable:"false" default:"zero-address" enum:"zero-address,nxdomain" doc:"What a blocked name answers: zero-address is 0.0.0.0 or ::, and no data for other types. With nxdomain the name does not exist."`
	BlocklistIDs  []string `json:"blocklist_ids" required:"false" nullable:"false" doc:"The IDs of the blocklists whose domains to block. Each covers the domain and everything below it, and an allow entry wins over it."`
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

func registerFilteringPolicies(api huma.API, node *cluster.Node) {
	const (
		policiesURL       = "/v1/filtering-policies"
		policyURL         = policiesURL + "/{filtering_policy_id}"
		policyTakeoverURL = policyURL + "/takeover"
	)
	change := func(ctx context.Context, operation filtering.Operation, id string, wanted FilteringPolicySettings) (*body[FilteringPolicy], error) {
		return changeWith(ctx, node.ChangeFiltering, filtering.Change{Operation: operation, Policy: &filtering.Policy{
			ID: id, Name: wanted.Name, Block: wanted.Block, Allow: wanted.Allow, BlockedAnswer: filtering.BlockedAnswer(wanted.BlockedAnswer), BlocklistIDs: wanted.BlocklistIDs,
		}}, func(c filtering.Change) FilteringPolicy { return fromFilteringPolicy(*c.Policy) })
	}

	registerProtected(api, newOperation("list-filtering-policies", http.MethodGet, policiesURL, "Every filtering policy", filteringTag),
		func(context.Context, *struct{}) (*body[FilteringPolicyList], error) {
			return readFrom(node.Filtering, func(store filtering.Reader) (FilteringPolicyList, error) {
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
			return readFrom(node.Filtering, func(store filtering.Reader) (FilteringPolicy, error) {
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
			return deleteWith(ctx, node.ChangeFiltering, filtering.Change{Operation: filtering.DeletePolicy, Policy: &filtering.Policy{ID: in.FilteringPolicyID}})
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
		return changeWith(ctx, node.ChangeFiltering, filtering.Change{Operation: operation, DefaultPolicy: &filtering.DefaultPolicy{PolicyID: wanted.FilteringPolicyID}},
			func(c filtering.Change) DefaultFilteringPolicy { return fromDefaultPolicy(*c.DefaultPolicy) })
	}

	registerProtected(api, newOperation("get-default-filtering-policy", http.MethodGet, defaultURL, "The filtering policy for clients in no client group", filteringTag),
		func(context.Context, *struct{}) (*body[DefaultFilteringPolicy], error) {
			return readFrom(node.Filtering, func(store filtering.Reader) (DefaultFilteringPolicy, error) {
				return fromDefaultPolicy(store.DefaultPolicy()), nil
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
			return deleteWith(ctx, node.ChangeFiltering, filtering.Change{Operation: filtering.ResetDefaultPolicy})
		})

	registerProtected(api, described(newOperation("take-over-default-filtering-policy", http.MethodPost, defaultTakeoverURL, "Become the owner of the default filtering policy", filteringTag, http.StatusNotFound), takeoverText+" It is not found while there is no default."),
		func(ctx context.Context, _ *struct{}) (*body[DefaultFilteringPolicy], error) {
			return change(ctx, filtering.TakeOverDefaultPolicy, DefaultFilteringPolicySettings{})
		})
}

func fromFilteringPolicy(p filtering.Policy) FilteringPolicy {
	return FilteringPolicy{p.ID, FilteringPolicySettings{p.Name, listed(p.Block), listed(p.Allow), string(p.BlockedAnswer), listed(p.BlocklistIDs)}, fromOwner(p.Owner)}
}

func fromDefaultPolicy(d filtering.DefaultPolicy) DefaultFilteringPolicy {
	return DefaultFilteringPolicy{defaultFilteringPolicyID, d.PolicyID, fromOwner(d.Owner)}
}
