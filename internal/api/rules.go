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
	change := func(ctx context.Context, operation settings.Operation, id string, wanted ForwardingRuleSettings) (*body[ForwardingRule], error) {
		return changeWith(ctx, node.ChangeSettings, settings.Change{Operation: operation, ForwardingRule: &settings.ForwardingRule{
			ID: id, Domain: wanted.Domain, UpstreamIDs: wanted.UpstreamIDs,
		}}, func(c settings.Change) ForwardingRule { return fromForwardingRule(*c.ForwardingRule) })
	}

	registerProtected(api, newOperation("list-forwarding-rules", http.MethodGet, rulesURL, "Every forwarding rule, in the order of their domains", tag),
		func(context.Context, *struct{}) (*body[ForwardingRuleList], error) {
			return readFrom(node.Settings, func(store settings.Reader) (ForwardingRuleList, error) {
				return ForwardingRuleList{convert(store.ForwardingRules(), fromForwardingRule)}, nil
			})
		})

	registerProtected(api, creation[ForwardingRule](api, newOperation("create-forwarding-rule", http.MethodPost, rulesURL, "Create a forwarding rule", tag, http.StatusConflict)),
		func(ctx context.Context, in *body[ForwardingRuleSettings]) (*created[ForwardingRule], error) {
			id := cluster.NewID()
			rule, err := change(ctx, settings.CreateForwardingRule, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[ForwardingRule]{creationStatus(id, rule.Body.ID), rule.Body}, nil
		})

	registerProtected(api, newOperation("get-forwarding-rule", http.MethodGet, ruleURL, "One forwarding rule", tag, http.StatusNotFound),
		func(_ context.Context, in *ForwardingRulePath) (*body[ForwardingRule], error) {
			return readFrom(node.Settings, func(store settings.Reader) (ForwardingRule, error) {
				rule, err := store.ForwardingRule(in.ForwardingRuleID)
				return fromForwardingRule(rule), err
			})
		})

	registerProtected(api, newOperation("replace-forwarding-rule", http.MethodPut, ruleURL, "Replace a forwarding rule's settings", tag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			ForwardingRulePath
			Body ForwardingRuleSettings
		}) (*body[ForwardingRule], error) {
			return change(ctx, settings.ReplaceForwardingRule, in.ForwardingRuleID, in.Body)
		})

	registerProtected(api, newOperation("delete-forwarding-rule", http.MethodDelete, ruleURL, "Delete a forwarding rule", tag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *ForwardingRulePath) (*struct{}, error) {
			return deleteWith(ctx, node.ChangeSettings, settings.Change{Operation: settings.DeleteForwardingRule, ForwardingRule: &settings.ForwardingRule{ID: in.ForwardingRuleID}})
		})

	registerProtected(api, described(newOperation("take-over-forwarding-rule", http.MethodPost, takeoverURL, "Become a forwarding rule's owner", tag, http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *ForwardingRulePath) (*body[ForwardingRule], error) {
			return change(ctx, settings.TakeOverForwardingRule, in.ForwardingRuleID, ForwardingRuleSettings{})
		})
}

func fromForwardingRule(r settings.ForwardingRule) ForwardingRule {
	return ForwardingRule{r.ID, ForwardingRuleSettings{r.Domain, r.UpstreamIDs}, fromOwner(r.Owner)}
}
