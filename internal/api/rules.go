package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/settings"
)

type ForwardingRuleSettings struct {
	Domain      string   `json:"domain" minLength:"1" example:"ts.net" doc:"The rule covers this domain and everything below it, unless a rule for a more specific domain does. A reverse domain works too, such as 168.192.in-addr.arpa. No other rule has the same domain."`
	UpstreamIDs []string `json:"upstream_ids" minItems:"1" nullable:"false" doc:"The IDs of the upstreams to ask. No others are asked for these names, even when none of these answers. They are asked in the order of their names, and the order here has no meaning. A plain upstream is asked even while there are encrypted ones."`
}

type ForwardingRule struct {
	ID string `json:"id" doc:"Never changes."`
	ForwardingRuleSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who created the rule or took it over. Nobody else can change or delete it."`
}

type ForwardingRuleList struct {
	ForwardingRules []ForwardingRule `json:"forwarding_rules" nullable:"false"`
}

type ForwardingRulePath struct {
	ForwardingRuleID string `path:"forwarding_rule_id"`
}

func registerForwardingRules(api huma.API, node *cluster.Node) {
	const (
		tag         = "Forwarding rules"
		rulesURL    = "/v1/forwarding-rules"
		ruleURL     = rulesURL + "/{forwarding_rule_id}"
		takeoverURL = ruleURL + "/takeover"
	)

	registerProtected(api, newOperation("list-forwarding-rules", http.MethodGet, rulesURL, "Every forwarding rule, in the order of their domains", tag),
		func(context.Context, *struct{}) (*body[ForwardingRuleList], error) {
			store, err := node.Settings()
			if err != nil {
				return nil, toHTTP(err)
			}
			list := ForwardingRuleList{ForwardingRules: []ForwardingRule{}}
			for _, r := range store.ForwardingRules() {
				list.ForwardingRules = append(list.ForwardingRules, fromForwardingRule(r))
			}
			return &body[ForwardingRuleList]{list}, nil
		})

	registerProtected(api, creation[ForwardingRule](api, newOperation("create-forwarding-rule", http.MethodPost, rulesURL, "Create a forwarding rule", tag, http.StatusConflict)),
		func(ctx context.Context, in *body[ForwardingRuleSettings]) (*created[ForwardingRule], error) {
			id := newID()
			rule, err := changeForwardingRule(ctx, node, settings.CreateForwardingRule, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[ForwardingRule]{creationStatus(id, rule.Body.ID), rule.Body}, nil
		})

	registerProtected(api, newOperation("get-forwarding-rule", http.MethodGet, ruleURL, "One forwarding rule", tag, http.StatusNotFound),
		func(_ context.Context, in *ForwardingRulePath) (*body[ForwardingRule], error) {
			store, err := node.Settings()
			if err != nil {
				return nil, toHTTP(err)
			}
			r, err := store.ForwardingRule(in.ForwardingRuleID)
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[ForwardingRule]{fromForwardingRule(r)}, nil
		})

	registerProtected(api, newOperation("replace-forwarding-rule", http.MethodPut, ruleURL, "Replace a forwarding rule's settings", tag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			ForwardingRulePath
			Body ForwardingRuleSettings
		}) (*body[ForwardingRule], error) {
			return changeForwardingRule(ctx, node, settings.ReplaceForwardingRule, in.ForwardingRuleID, in.Body)
		})

	registerProtected(api, newOperation("delete-forwarding-rule", http.MethodDelete, ruleURL, "Delete a forwarding rule", tag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *ForwardingRulePath) (*struct{}, error) {
			_, err := node.ChangeSettings(writerOf(ctx), settings.Change{Operation: settings.DeleteForwardingRule, ForwardingRule: &settings.ForwardingRule{ID: in.ForwardingRuleID}})
			return nil, toHTTP(err)
		})

	registerProtected(api, described(newOperation("take-over-forwarding-rule", http.MethodPost, takeoverURL, "Become a forwarding rule's owner", tag, http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *ForwardingRulePath) (*body[ForwardingRule], error) {
			applied, err := node.ChangeSettings(writerOf(ctx), settings.Change{Operation: settings.TakeOverForwardingRule, ForwardingRule: &settings.ForwardingRule{ID: in.ForwardingRuleID}})
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[ForwardingRule]{fromForwardingRule(*applied.ForwardingRule)}, nil
		})
}

func changeForwardingRule(ctx context.Context, node *cluster.Node, operation settings.Operation, id string, wanted ForwardingRuleSettings) (*body[ForwardingRule], error) {
	applied, err := node.ChangeSettings(writerOf(ctx), settings.Change{
		Operation:      operation,
		ForwardingRule: &settings.ForwardingRule{ID: id, Domain: wanted.Domain, UpstreamIDs: wanted.UpstreamIDs},
	})
	if err != nil {
		return nil, toHTTP(err)
	}
	return &body[ForwardingRule]{fromForwardingRule(*applied.ForwardingRule)}, nil
}

func fromForwardingRule(r settings.ForwardingRule) ForwardingRule {
	return ForwardingRule{r.ID, ForwardingRuleSettings{r.Domain, r.UpstreamIDs}, fromOwner(r.Owner)}
}
