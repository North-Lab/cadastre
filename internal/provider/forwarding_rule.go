package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/settings"
)

type forwardingRuleResource struct {
	namedResource[forwardingRuleModel, client.ForwardingRuleSettings, client.ForwardingRule, client.ForwardingRuleList]
}

func newForwardingRuleResource() resource.Resource {
	return &forwardingRuleResource{named[forwardingRuleModel](namedAPI[client.ForwardingRuleSettings, client.ForwardingRule, client.ForwardingRuleList]{
		kind:     "forwarding rule",
		create:   (*client.Client).CreateForwardingRule,
		replace:  (*client.Client).ReplaceForwardingRule,
		get:      (*client.Client).GetForwardingRule,
		delete:   (*client.Client).DeleteForwardingRule,
		takeOver: (*client.Client).TakeOverForwardingRule,
		list:     (*client.Client).ListForwardingRules,
		items:    func(l client.ForwardingRuleList) []client.ForwardingRule { return l.ForwardingRules },
		keys:     func(o client.ForwardingRule) (id, name string) { return o.Id, o.Domain },
		sameName: sameName,
	})}
}

type forwardingRuleModel struct {
	ID          types.String `tfsdk:"id"`
	Domain      types.String `tfsdk:"domain"`
	UpstreamIDs types.Set    `tfsdk:"upstream_ids"`
	Takeover    types.Bool   `tfsdk:"takeover"`
}

func (r *forwardingRuleResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "cadastre_forwarding_rule"
}

func (r *forwardingRuleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Sends a domain and everything below it to certain upstreams, and to no others.",
		Attributes: map[string]schema.Attribute{
			"id":     idAttribute("The rule's ID in Cadastre, which never changes."),
			"domain": schema.StringAttribute{Required: true, Description: "The domain, such as ts.net or 168.192.in-addr.arpa. A rule for a more specific domain wins."},
			"upstream_ids": schema.SetAttribute{
				Required:    true,
				ElementType: types.StringType,
				Description: "The IDs of the upstreams to ask, which are asked in the order of their names. A plain upstream is asked even while there are encrypted ones.",
			},
			"takeover": takeoverAttribute(),
		},
	}
}

// ValidateConfig checks the domain alone while the IDs are not known, as when
// the same apply creates the upstreams.
func (r *forwardingRuleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config forwardingRuleModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || config.Domain.IsUnknown() {
		return
	}
	if !req.Config.Raw.IsFullyKnown() {
		reportInvalid(&resp.Diagnostics, settings.CheckRuleDomain(config.Domain.ValueString()))
		return
	}
	wanted := config.settings(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	reportInvalid(&resp.Diagnostics, settings.ForwardingRule{Domain: wanted.Domain, UpstreamIDs: wanted.UpstreamIds}.Check())
}

func (m forwardingRuleModel) keys() modelKeys { return modelKeys{m.ID, m.Domain, m.Takeover} }

func (m forwardingRuleModel) settings(ctx context.Context, diags *diag.Diagnostics) client.ForwardingRuleSettings {
	wanted := client.ForwardingRuleSettings{Domain: m.Domain.ValueString()}
	diags.Append(m.UpstreamIDs.ElementsAs(ctx, &wanted.UpstreamIds, false)...)
	return wanted
}

func (m forwardingRuleModel) showing(ctx context.Context, r client.ForwardingRule, diags *diag.Diagnostics) forwardingRuleModel {
	return forwardingRuleModel{types.StringValue(r.Id), types.StringValue(r.Domain), newTexts(ctx, &r.UpstreamIds, diags), m.Takeover}
}
